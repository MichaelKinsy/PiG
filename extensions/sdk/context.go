package sdk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/extensions/sdk/internal/jsloop"
	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
	"github.com/MichaelKinsy/PiG/extensions/sdk/kit"
)

// ErrUnsupportedSubprocessUI is returned for UI methods whose upstream API
// requires passing live callbacks or component factories across the extension
// boundary. The subprocess SDK cannot serialize those closures today.
var ErrUnsupportedSubprocessUI = errors.New("unsupported in subprocess SDK")

// WorkingIndicatorOptions mirrors upstream's loose shape. The host treats this
// as an opaque JSON object.
type WorkingIndicatorOptions = map[string]any

// WidgetOptions is an opaque type mirroring upstream's ExtensionWidgetOptions.
type WidgetOptions = map[string]any

// TerminalInputResult is a raw-input handler's verdict on one chunk, mirroring
// upstream's `{ consume?: boolean; data?: string }`.
type TerminalInputResult struct {
	// Consume suppresses normal handling of the chunk, so the editor and
	// keybindings never see it.
	Consume bool
	// Data, when non-nil, replaces the chunk for later handlers and for normal
	// handling. An empty replacement drops the chunk.
	Data *string
}

// WidthChangeHandler receives the new terminal width after a resize.
//
// Header, footer, and widget lines are sent to the host as static strings, so
// unlike upstream's component factories they are not re-rendered when the
// terminal resizes. An extension that owns any of them re-pushes from here.
type WidthChangeHandler func(ctx Context, width int)

// TerminalInputHandler receives JavaScript UTF-16 chunks; lone surrogates use WTF-8 in Go strings.
// It mirrors upstream's TerminalInputHandler. Like upstream's
// synchronous listener, the input waits for the verdict, so a handler should
// return promptly.
type TerminalInputHandler func(data string) TerminalInputResult

// RemoteComponent is the serializable subprocess form of an upstream custom
// TUI component. The SDK renders it locally, sends only terminal lines to the
// host, and routes input back only while the host overlay owns focus.
type RemoteComponent interface {
	Render(width int) []string
	HandleInput(data string) (RemoteComponentResult, error)
}

// RemoteComponentResult closes a focused component when Done is true. Value
// must be JSON-serializable and becomes the result returned by [Context.Custom].
type RemoteComponentResult struct {
	Done  bool
	Value any
}

// RemoteComponentInvalidator is implemented by a component that changes without
// terminal input. The SDK installs a bounded render callback while the overlay
// is active and clears it before disposal. Implementations must replace the
// callback and treat nil as detach.
type RemoteComponentInvalidator interface {
	SetInvalidate(func())
}

// RemoteComponentDisposer is implemented by components that own resources.
// Dispose runs once when the overlay closes, the extension disconnects, or the
// host tears it down during reload.
type RemoteComponentDisposer interface {
	Dispose()
}

// RemoteOverlayOptions is the serializable subset of upstream overlay options.
type RemoteOverlayOptions struct {
	Title          string  `json:"title,omitempty"`
	WidthFraction  float64 `json:"widthFraction,omitempty"`
	HeightFraction float64 `json:"heightFraction,omitempty"`
	// Overlay opens the component as a floating viewport overlay instead of
	// replacing the inline editor slot. Mirrors upstream ui.custom() overlay.
	Overlay bool `json:"overlay,omitempty"`
	// OverlayOptions is upstream ui.custom()'s overlayOptions: the overlay's
	// position and size. Nil leaves them to the host's defaults.
	OverlayOptions *OverlayOptions `json:"overlayOptions,omitempty"`
	// Blocked is upstream ui.custom()'s blocked option: while an inline component (Overlay false) is visible, the terminal's program
	// status reports pi as blocked on it. An overlay reports it until it ends, also while hidden with SetHidden.
	Blocked *RemoteOverlayBlocked `json:"blocked,omitempty"`
	// OnHandle is upstream ui.custom()'s onHandle: it receives the mounted overlay's [OverlayHandle] (Overlay must be true). It stays in
	// this process.
	OnHandle OverlayHandleFunc `json:"-"`
}

// RemoteOverlayBlocked is upstream ui.custom()'s `blocked` option: Kind is "question", "permission" or "auth" and Message is the line the
// terminal shows.
type RemoteOverlayBlocked struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// OverlayOptions is the serializable subset of upstream pi-tui OverlayOptions:
// every field except the visible callback.
type OverlayOptions struct {
	// Width is the overlay width in cells or a percentage of the terminal.
	Width *OverlaySize `json:"width,omitempty"`
	// MinWidth is the minimum overlay width in cells.
	MinWidth int `json:"minWidth,omitempty"`
	// MaxHeight caps the overlay height in rows or a percentage of the
	// terminal.
	MaxHeight *OverlaySize `json:"maxHeight,omitempty"`
	// Anchor positions the overlay: "center", "top-left", "top-right",
	// "bottom-left", "bottom-right", "top-center", "bottom-center",
	// "left-center" or "right-center".
	Anchor string `json:"anchor,omitempty"`
	// OffsetX and OffsetY shift the overlay from its anchored position.
	OffsetX int `json:"offsetX,omitempty"`
	OffsetY int `json:"offsetY,omitempty"`
	// Row and Col position the overlay absolutely, in cells or a percentage.
	Row *OverlaySize `json:"row,omitempty"`
	Col *OverlaySize `json:"col,omitempty"`
	// Margin keeps the overlay away from the terminal edges.
	Margin *OverlayMargin `json:"margin,omitempty"`
	// NonCapturing leaves keyboard focus where it is.
	NonCapturing bool `json:"nonCapturing,omitempty"`
}

// OverlaySize is upstream SizeValue: a cell count or a percentage of the
// terminal ("50%"). Build one with [OverlayCells] or [OverlayPercent].
type OverlaySize struct {
	Value   float64
	Percent bool
}

// OverlayCells is a size of n cells.
func OverlayCells(n int) *OverlaySize { return &OverlaySize{Value: float64(n)} }

// OverlayPercent is a size of pct percent of the terminal.
func OverlayPercent(pct float64) *OverlaySize { return &OverlaySize{Value: pct, Percent: true} }

// MarshalJSON writes a number, or an "N%" string for a percentage.
func (v OverlaySize) MarshalJSON() ([]byte, error) {
	if v.Percent {
		return json.MarshalJS(strconv.FormatFloat(v.Value, 'f', -1, 64) + "%")
	}
	return json.MarshalJS(v.Value)
}

// OverlayMargin is upstream `OverlayMargin | number`: All sets every edge,
// otherwise each edge is set on its own.
type OverlayMargin struct {
	All                      *int
	Top, Right, Bottom, Left int
}

// MarshalJSON writes a number for All, else the per-edge object.
func (m OverlayMargin) MarshalJSON() ([]byte, error) {
	if m.All != nil {
		return json.MarshalJS(*m.All)
	}
	return json.MarshalJS(map[string]int{"top": m.Top, "right": m.Right, "bottom": m.Bottom, "left": m.Left})
}

// ThemeMeta mirrors upstream getAllThemes() return elements.
type ThemeMeta struct {
	Name string `json:"name"`
	Path string `json:"path,omitempty"`
}

// Theme is the SDK-side opaque type for a theme payload returned by GetTheme.
type Theme = any

func callResultError(result *callResultMsg, err error) error {
	if err != nil {
		return err
	}
	if result != nil && result.Error != nil {
		if result.Error.Code != "" {
			return fmt.Errorf("%s: %s", result.Error.Code, result.Error.Message)
		}
		return fmt.Errorf("%s", result.Error.Message)
	}
	return nil
}

// hostDecoded decodes a host call's reply with the SDK's JSON package, which keeps unmatched UTF-16 units. A host or transport failure is an error.
func hostDecoded[T any](c Context, method string, args any) (T, error) {
	var value T
	result, err := c.callHost(method, args)
	if err := callResultError(result, err); err != nil {
		return value, err
	}
	if result == nil {
		return value, errors.New("host returned no result")
	}
	if err := json.Unmarshal(result.Result, &value); err != nil {
		return value, fmt.Errorf("host reply to %s: %w", method, err)
	}
	return value, nil
}

// hostOptional returns one field of a host reply object, and whether it was present and not null.
func hostOptional[T any](c Context, method string, args any, field string) (T, bool, error) {
	var value T
	fields, err := hostDecoded[map[string]json.RawMessage](c, method, args)
	if err != nil {
		return value, false, err
	}
	raw, ok := fields[field]
	if !ok || string(raw) == "null" {
		return value, false, nil
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, false, fmt.Errorf("host reply to %s field %q: %w", method, field, err)
	}
	return value, true, nil
}

// hostRequired returns a field every reply of the method carries; its absence is a protocol error, not an empty value.
func hostRequired[T any](c Context, method string, args any, field string) (T, error) {
	value, present, err := hostOptional[T](c, method, args, field)
	if err == nil && !present {
		err = fmt.Errorf("host reply to %s has no %q", method, field)
	}
	return value, err
}

// hostOptionalString maps Pi's `string | undefined` getters: the wire carries an empty string for absent state.
func hostOptionalString(c Context, method, field string) (*string, error) {
	value, present, err := hostOptional[string](c, method, nil, field)
	if err != nil || !present || value == "" {
		return nil, err
	}
	return &value, nil
}

// Context provides the extension handler with access to host UI methods,
// session state, and message injection. It is passed to every tool, command,
// and event handler.
//
// Context has no method that continues a turn or appends a compaction at a turn's end. A turn_end or agent_before_settle handler does both with its result:
// "entries" (custom, custom_message, context_edit and compaction drafts) and "continue" (one more provider request, no new user message). An extension that owns
// compaction continues a turn after a provider overflow this way; see "Own compaction and continue after an overflow" in the extensions guide.
type Context struct {
	ext        *Extension
	toolCallID string // set for tool handlers
	// toolIndex and toolInput are set for tool handlers: the call's place in its batch and its argument text (ToolCallIndex, ToolInput). toolInput points at the request's Args, so a Context stays comparable, as it was before these fields.
	toolIndex *int
	toolInput *json.RawMessage
	requestID string
	parent    *requestParent
	ctx       context.Context
	// loading is the connection of a Context made for a listener of this extension that the Host dispatched while the factory runs (the factory pump, serveLoadingEnvelope): the extension has not registered yet, so the Context's host calls use the connection the factory opened.
	loading *conn
	start   *toolStart    // set for a tool_call request: its place in the order the handlers start
	place   *jsloop.Place // set for a tool_call, event or command request (startsInArrivalOrder): its place in the order the handlers start
	// systemPrompt is set for a before_agent_start request: the prompt its shared options render now (runner.ts:1430-1433).
	systemPrompt *SystemPrompt
	// replacement is set for a withSession context: the replacement Session's locally answered values.
	replacement *replacementState
	// req is the event request a handler is serving, for ObjectKeys.
	req *requestMsg
}

// RegisterTool registers a model-callable tool and waits for the host registry refresh. It shares Extension.RegisterTool's validation and panic behavior.
func (c Context) RegisterTool(definition ToolDefinition) {
	c.ext.RegisterTool(definition)
}

// Done observes active request cancellation. After normal completion, later reads observe the captured runtime lifetime instead of normal request cleanup.
func (c Context) Done() <-chan struct{} {
	if c.parent != nil {
		if owner, completed := c.parent.lifetime(); completed {
			if owner.Done() != nil {
				return owner.Done()
			}
			return c.parent.conn.done
		}
	}
	if c.ctx == nil {
		return nil
	}
	return c.ctx.Done()
}

// Err reports active request cancellation or invalidation of the captured runtime. Normal response publication does not invalidate a retained Context.
func (c Context) Err() error {
	if c.parent != nil {
		if owner, completed := c.parent.lifetime(); completed {
			select {
			case <-c.parent.conn.done:
				return errors.New("extension connection closed")
			default:
				return owner.Err()
			}
		}
	}
	if c.ctx == nil {
		return nil
	}
	return c.ctx.Err()
}

// cancelReason is the cause of a request the host cancelled: the reason its cancel frame carried.
type cancelReason string

func (r cancelReason) Error() string { return string(r) }

// CancellationReason returns the reason the host gave when it cancelled this request, or "" when the request was not cancelled or the host named none. The Python and Rust SDKs return the same string from cancellation_reason and Node aborts the request's signal with it.
func (c Context) CancellationReason() string {
	if c.ctx == nil {
		return ""
	}
	if reason, ok := errors.AsType[cancelReason](context.Cause(c.ctx)); ok {
		return string(reason)
	}
	return ""
}

func (c Context) callHost(method string, args any) (*callResultMsg, error) {
	return c.callHostAfterBegin(method, args, false, nil)
}

// callHostAfterBegin is callHost that runs sent once the call's frame is written and before it waits for the result, so a follow-up call of the caller is ordered after the call. A detached call is not tied to the handler's request: cancelling the request neither cancels it on the host nor ends the wait.
func (c Context) callHostAfterBegin(method string, args any, detached bool, sent func()) (*callResultMsg, error) {
	// An RPC UI effect is no suspension of the handler, as the Node runtime sends it.
	effect := rpcSynchronousUIEffects[method] && c.rpcMode()
	if !effect && method != "ui.select" && method != "ui.confirm" && method != "ui.input" && method != "ui.editor" && method != "ui.custom" {
		c.reportRequestState("blocked", "host_call")
	}
	var pending pendingCall
	var err error
	if detached {
		pending, err = c.hostConnection().beginCallFor("", method, args)
	} else {
		pending, err = c.beginHostCall(method, args)
	}
	if err != nil {
		return nil, err
	}
	if sent != nil {
		sent()
	}
	result, err := c.hostConnection().waitCall(pending)
	// The host pushes its state before the result of a call that changed it, and before any result when a host-side change has not reached this extension yet (Host.replyToCall). The main loop applies notifies after the read loop routed the result here, so wait for them: the caller's next replicated read is then never older than the result, or than the write the call made. The wait is a counter compare when no state precedes the result.
	if err == nil && result != nil && c.ext != nil && c.hostConnection() == c.ext.conn {
		c.ext.waitNotifications(result.notifySeq, nil)
	}
	if !effect {
		c.reportRequestState("progress", "")
	}
	return result, err
}

// rpcSynchronousUIEffects are the UI calls Pi's RPC mode applies at once, inside the handler's synchronous part (rpc-mode.ts
// createExtensionUIContext: notify, setStatus, setWidget, setTitle and setEditorText write their request; the rest do nothing).
// The host applies a handler's calls before it acts on a suspension the handler reports after them, so in RPC mode such a call
// reports none, as the Node runtime sends it: a suspension reported before the call lets the host go on, answering the call
// that started a nested handler or writing a command's response, while the effect is still on its way.
var rpcSynchronousUIEffects = map[string]bool{
	"ui.notify": true, "ui.setStatus": true, "ui.setWidget": true, "ui.setTitle": true, "ui.setEditorText": true, "ui.pasteToEditor": true,
	"ui.setWorkingMessage": true, "ui.setWorkingVisible": true, "ui.setWorkingIndicator": true, "ui.setHiddenThinkingLabel": true,
	"ui.setToolsExpanded": true, "ui.setFooter": true, "ui.setHeader": true,
}

// rpcMode reports whether the host runs RPC mode. Unlike Mode it does not check that the context is current: a call from a
// replaced context fails on its own terms.
func (c Context) rpcMode() bool {
	if c.replacement != nil && c.replacement.mode != "" {
		return c.replacement.mode == "rpc"
	}
	if c.ext == nil {
		return false
	}
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	return c.ext.mode == "rpc"
}

func (c Context) reportRequestState(state, reason string) {
	if c.parent != nil {
		c.parent.report(state, reason)
		return
	}
	if c.ext == nil || c.ext.conn == nil || c.requestID == "" {
		return
	}
	_ = c.ext.conn.requestState(c.requestID, state, reason)
}

// ── Notifications & Status ───────────────────────────────────────────────────

// Notify shows a notification to the user.
// Level is one of "info", "warning", "error".
func (c Context) Notify(message, level string) {
	_, _ = c.callHost("ui.notify", map[string]string{
		"message": message,
		"level":   level,
	})
}

// SetStatus sets a status text in the footer/status bar. An empty text is a text, as in Pi (RPC mode writes it); [Context.ClearStatus] removes the entry, as
// Pi's setStatus(key, undefined) does.
func (c Context) SetStatus(key, text string) {
	_, _ = c.callHost("ui.setStatus", map[string]string{
		"key":  key,
		"text": text,
	})
}

// ClearStatus removes the status entry for this key: Pi's setStatus(key, undefined).
func (c Context) ClearStatus(key string) {
	_, _ = c.callHost("ui.setStatus", map[string]string{"key": key})
}

// SetWorkingMessage sets the message shown during LLM streaming. An empty string is a message, shown as an empty label, as in Pi
// (`message ?? defaultWorkingMessage`); [Context.ClearWorkingMessage] restores the default label.
func (c Context) SetWorkingMessage(message string) {
	_, _ = c.callHost("ui.setWorkingMessage", map[string]string{
		"message": message,
	})
}

// ClearWorkingMessage restores the default working label: Pi's setWorkingMessage() with no argument.
func (c Context) ClearWorkingMessage() {
	_, _ = c.callHost("ui.setWorkingMessage", map[string]string{})
}

// SetWorkingVisible toggles whether the working indicator is shown.
func (c Context) SetWorkingVisible(visible bool) {
	_, _ = c.callHost("ui.setWorkingVisible", map[string]bool{
		"visible": visible,
	})
}

// SetWorkingIndicator configures the interactive working indicator.
func (c Context) SetWorkingIndicator(options WorkingIndicatorOptions) error {
	result, err := c.callHost("ui.setWorkingIndicator", options)
	return callResultError(result, err)
}

// SetHiddenThinkingLabel sets the label shown for hidden thinking blocks. An empty string is a label, shown as an empty one, as in Pi (`label ?? defaultHiddenThinkingLabel`);
// [Context.ClearHiddenThinkingLabel] restores the default label.
func (c Context) SetHiddenThinkingLabel(label string) error {
	result, err := c.callHost("ui.setHiddenThinkingLabel", map[string]string{
		"label": label,
	})
	return callResultError(result, err)
}

// ClearHiddenThinkingLabel restores the default hidden-thinking label: Pi's setHiddenThinkingLabel() with no argument.
func (c Context) ClearHiddenThinkingLabel() error {
	result, err := c.callHost("ui.setHiddenThinkingLabel", map[string]string{})
	return callResultError(result, err)
}

// OwnThinkingRuns declares (true) or withdraws (false) that this extension
// owns the thinking runs of assistant messages, so a hidden or zero-row
// thinking run leaves no blank spacer rows. The host ORs the flag across
// extensions; the last call of an extension wins.
// pig additive (D214)
func (c Context) OwnThinkingRuns(enabled bool) error {
	result, err := c.callHost("ownThinkingRuns", map[string]bool{
		"enabled": enabled,
	})
	return callResultError(result, err)
}

// SetTitle sets the terminal window/tab title.
func (c Context) SetTitle(title string) {
	_, _ = c.callHost("ui.setTitle", map[string]string{
		"title": title,
	})
}

// ── User Interaction (blocking) ──────────────────────────────────────────────

// Select shows a selector and returns the user's choice.
// Returns (nil, false, nil) if cancelled and a non-nil error when the host UI call fails.
//
// The result is the JSON value the user's client answered with, as Pi's select() resolves it: a string for every client that follows Pi's protocol, and in RPC mode
// whatever JSON the client sent (a number, `null`, a boolean, an object or an array). It is decoded as [encoding/json] decodes into an any: string, float64, bool, nil,
// map[string]any or []any. ok is false when Pi's result is undefined: cancelled, timed out, or an answer without a value; a `null` value is (nil, true).
func (c Context) Select(title string, options []string) (any, bool, error) {
	return c.selectDialog(map[string]any{"title": title, "options": options})
}

// DialogOptions mirrors the serializable part of upstream
// ExtensionUIDialogOptions. The dialog's AbortSignal is the request's
// cancellation.
type DialogOptions struct {
	// Timeout auto-dismisses the dialog after this many milliseconds, with a
	// live countdown. Pi's timeout is a JavaScript number, so fractional and
	// very large values are preserved. In interactive mode only a positive
	// value starts a countdown; in RPC mode any non-zero value arms Node's
	// timer, as Pi does. Zero is omitted.
	Timeout float64 `json:"timeout,omitempty"`
	// BlockedKind sets the kind of blocked program status (OSC 7501) the dialog reports
	// ("permission", "question", or "auth"). Empty uses the dialog's default.
	BlockedKind string `json:"blockedKind,omitempty"`
}

// SelectWithOptions is [Context.Select] with upstream's dialog options.
func (c Context) SelectWithOptions(title string, options []string, opts DialogOptions) (any, bool, error) {
	return c.selectDialog(map[string]any{"title": title, "options": options, "opts": opts})
}

// ConfirmWithOptions is [Context.Confirm] with upstream's dialog options.
func (c Context) ConfirmWithOptions(title, message string, opts DialogOptions) (any, error) {
	return c.confirmDialog(map[string]any{"title": title, "message": message, "opts": opts})
}

// InputWithOptions is [Context.Input] with upstream's dialog options.
func (c Context) InputWithOptions(title, placeholder string, opts DialogOptions) (any, bool, error) {
	return c.inputDialog(map[string]any{"title": title, "placeholder": placeholder, "opts": opts})
}

// InputWithoutPlaceholder is Pi's `input(title)`: the placeholder is undefined, not the empty string [Context.Input] sends, so an RPC client's request has no
// `placeholder` member (rpc-mode.ts input). A Go string cannot be undefined, hence the second spelling, as [Context.ClearStatus] is for [Context.SetStatus].
func (c Context) InputWithoutPlaceholder(title string) (any, bool, error) {
	return c.inputDialog(map[string]any{"title": title})
}

// InputWithoutPlaceholderWithOptions is [Context.InputWithoutPlaceholder] with upstream's dialog options: Pi's `input(title, undefined, opts)`.
func (c Context) InputWithoutPlaceholderWithOptions(title string, opts DialogOptions) (any, bool, error) {
	return c.inputDialog(map[string]any{"title": title, "opts": opts})
}

func (c Context) selectDialog(args map[string]any) (any, bool, error) {
	return c.valueDialog("ui.select", "selected", args)
}

// valueDialog calls a select, input or editor dialog and returns the member the host replies with as decoded JSON; ok is false for Pi's undefined result.
func (c Context) valueDialog(method, member string, args map[string]any) (any, bool, error) {
	c.reportRequestState("blocked", "user")
	result, err := c.callHost(method, args)
	if err := callResultError(result, err); err != nil {
		return nil, false, err
	}
	var resp map[string]json.RawMessage
	_ = json.Unmarshal(result.Result, &resp)
	if string(resp["ok"]) != "true" {
		return nil, false, nil
	}
	var value any
	_ = json.Unmarshal(resp[member], &value)
	return value, true, nil
}

// Confirm shows a yes/no confirmation dialog and surfaces host UI failures.
// The result is the JSON value the client answered with, as Pi's confirm() resolves it: a bool for every client that follows Pi's protocol, false when cancelled or
// unanswered, and in RPC mode whatever JSON the client sent in `confirmed` (`null` and non-booleans included), decoded as for [Context.Select].
func (c Context) Confirm(title, message string) (any, error) {
	return c.confirmDialog(map[string]any{"title": title, "message": message})
}

func (c Context) confirmDialog(args map[string]any) (any, error) {
	c.reportRequestState("blocked", "user")
	result, err := c.callHost("ui.confirm", args)
	if err := callResultError(result, err); err != nil {
		return false, err
	}
	var resp struct {
		Confirmed any `json:"confirmed"`
	}
	resp.Confirmed = false
	_ = json.Unmarshal(result.Result, &resp)
	return resp.Confirmed, nil
}

// Input shows a text input dialog. The placeholder is sent as given, the empty string included (Pi's `input(title, "")`, which RPC mode writes as
// `placeholder: ""`); [Context.InputWithoutPlaceholder] is Pi's `input(title)`.
// Returns (nil, false, nil) if cancelled and a non-nil error when the host UI call fails. The result is typed as for [Context.Select].
func (c Context) Input(title, placeholder string) (any, bool, error) {
	return c.inputDialog(map[string]any{"title": title, "placeholder": placeholder})
}

func (c Context) inputDialog(args map[string]any) (any, bool, error) {
	return c.valueDialog("ui.input", "text", args)
}

// Editor opens a multi-line editor. The prefill is sent as given, the empty string included (Pi's `editor(title, "")`, which RPC mode writes as
// `prefill: ""`); [Context.EditorWithoutPrefill] is Pi's `editor(title)`.
// Returns (nil, false, nil) if cancelled and a non-nil error when the host UI call fails. The result is typed as for [Context.Select].
func (c Context) Editor(title, prefill string) (any, bool, error) {
	return c.valueDialog("ui.editor", "text", map[string]any{"title": title, "prefill": prefill})
}

// EditorWithoutPrefill is Pi's `editor(title)`: the prefill is undefined, not the empty string [Context.Editor] sends, so an RPC client's request has no
// `prefill` member (rpc-mode.ts editor). A Go string cannot be undefined, hence the second spelling, as [Context.ClearStatus] is for [Context.SetStatus].
func (c Context) EditorWithoutPrefill(title string) (any, bool, error) {
	return c.valueDialog("ui.editor", "text", map[string]any{"title": title})
}

// ── Message Injection ────────────────────────────────────────────────────────

// SendMessageOptions configures how the message is delivered.
//
// TriggerTurn and DeliverAs are optional, as upstream's are: a nil TriggerTurn or empty
// DeliverAs is sent as unset, and the host applies upstream's default for the
// session's state (while a turn streams, an unset triggerTurn steers).
type SendMessageOptions struct {
	TriggerTurn *bool  // nil: host default; true starts or joins a turn; false never does
	DeliverAs   string // "steer", "followUp", or "nextTurn"; empty: host default
	// Details is upstream's message `details`: extension data kept with the message and not sent to the model. Nil leaves the member out;
	// json.RawMessage("null") writes it as null.
	Details any
}

// SendMessage injects a custom message into the conversation. With TriggerTurn the run it starts keeps [Context.IsIdle] busy until the handler yields ([Context.Yield], [Context.Sleep]) or returns; a handler that polls for that run with a raw time.Sleep stays busy.
func (c Context) SendMessage(customType, content string, display bool, opts SendMessageOptions) error {
	options := map[string]any{}
	if opts.TriggerTurn != nil {
		options["triggerTurn"] = *opts.TriggerTurn
	}
	if opts.DeliverAs != "" {
		options["deliverAs"] = opts.DeliverAs
	}
	message := map[string]any{"customType": customType, "content": content, "display": display}
	if !omittedMember(opts.Details) {
		message["details"] = opts.Details
	}
	result, err := c.callHost("sendMessage", map[string]any{"message": message, "options": options})
	if err != nil {
		return err
	}
	if err := callResultError(result, nil); err != nil {
		return err
	}
	return nil
}

// CustomMessage mirrors the message argument of upstream pi.sendMessage.
type CustomMessage struct {
	// CustomType identifies the message for renderers and filters.
	CustomType string
	// Content is a string or an array of text/image content blocks
	// (for example []map[string]any{{"type": "text", "text": "hi"}}).
	Content any
	// Display shows the message in the transcript.
	Display bool
	// Details is optional structured data for the message's renderer; nil
	// leaves it unset.
	Details any
}

// SendCustomMessage injects a custom message into the conversation, as
// upstream pi.sendMessage does, with block content and details. With
// TriggerTurn the run it starts keeps IsIdle busy until this handler yields
// ([Context.Yield], [Context.Sleep], a call Pi awaits, or its return): a handler
// that polls IsIdle for that run must use Sleep, not time.Sleep (D225).
func (c Context) SendCustomMessage(msg CustomMessage, opts SendMessageOptions) error {
	options := map[string]any{}
	if opts.TriggerTurn != nil {
		options["triggerTurn"] = *opts.TriggerTurn
	}
	if opts.DeliverAs != "" {
		options["deliverAs"] = opts.DeliverAs
	}
	message := map[string]any{
		"customType": msg.CustomType,
		"content":    msg.Content,
		"display":    msg.Display,
	}
	if msg.Details != nil {
		message["details"] = msg.Details
	}
	result, err := c.callHost("sendMessage", map[string]any{
		"message": message,
		"options": options,
	})
	if err != nil {
		return err
	}
	if err := callResultError(result, nil); err != nil {
		return err
	}
	return nil
}

// SendUserMessage injects a user message containing a string or text/image content blocks. deliverAs is "steer" or "followUp"; "" sends no deliverAs, as pi.sendUserMessage(content) does: an idle agent runs the message at once and a streaming agent refuses it with Pi's error ("Agent is already processing. Specify streamingBehavior ('steer' or 'followUp') to queue the message.", an extension error event send_user_message; the call itself returns), so pass "followUp" to queue it behind a run.
func (c Context) SendUserMessage(content any, deliverAs string) error {
	return c.SendUserMessageWith(content, SendUserMessageOptions{DeliverAs: deliverAs})
}

// SendUserMessageWith is pi.sendUserMessage with Pi's whole options object (types.ts:1792). ExpandPromptTemplates true dispatches an extension command and expands a skill command or prompt template in the text as typed input would; nil is Pi's default, false. On a withSession context the call runs on the replacement Session and returns after it.
func (c Context) SendUserMessageWith(content any, options SendUserMessageOptions) error {
	result, err := c.callHost("sendUserMessage", map[string]any{
		"content": content,
		"options": options,
	})
	if err != nil {
		return err
	}
	if err := callResultError(result, nil); err != nil {
		return err
	}
	return nil
}

// AppendEntry appends a custom entry to the session for persistence. A nil data leaves the entry without a data member, as Pi's appendEntry(customType)
// does; json.RawMessage("null") writes the member as null, as appendEntry(customType, null) does.
func (c Context) AppendEntry(customType string, data any) error {
	args := map[string]any{"customType": customType}
	if !omittedMember(data) {
		args["data"] = data
	}
	result, err := c.callHost("appendEntry", args)
	if err != nil {
		return err
	}
	// upstream: agent-session.ts:3406-3411 (appendEntry): the entry is in the session log when appendEntry returns. callHost waits for the state the host pushed before the result, so the caller's next session read sees the entry.
	return callResultError(result, nil)
}

// UsageRecord is the payload for Context.AppendUsage (upstream pi.appendUsage, Pi #12654).
type UsageRecord struct {
	Kind     string         `json:"kind"`
	Provider string         `json:"provider"`
	Model    string         `json:"model"`
	Usage    map[string]any `json:"usage"`
	Note     string         `json:"note,omitempty"`
}

// AppendUsage records model usage that the session's own messages do not carry (upstream pi.appendUsage, Pi #12654).
func (c Context) AppendUsage(record UsageRecord) error {
	result, err := c.callHost("appendUsage", record)
	if err != nil {
		return err
	}
	return callResultError(result, nil)
}

// ── Editor Access ────────────────────────────────────────────────────────────

// GetEditorText returns the current text in the input editor. A host or transport failure is returned rather than replaced by empty text.
func (c Context) GetEditorText() (string, error) {
	return hostRequired[string](c, "ui.getEditorText", nil, "text")
}

// SetEditorText sets the text in the input editor.
func (c Context) SetEditorText(text string) {
	_, _ = c.callHost("ui.setEditorText", map[string]string{"text": text})
}

// PasteToEditor pastes text into the editor.
func (c Context) PasteToEditor(text string) {
	_, _ = c.callHost("ui.pasteToEditor", map[string]string{"text": text})
}

// ── Session State ────────────────────────────────────────────────────────────

// GetSessionName returns the current session name. Pi's getSessionName is `string | undefined`: nil means the session has no name, and a host or transport failure is returned as an error. Like [Context.GetSessionID] it is replicated, and a [Context.SetSessionName] is visible to the next read.
func (c Context) GetSessionName() (*string, error) {
	if s, known, err := c.localSession(); known {
		return optionalString(s.name), err
	}
	return hostOptionalString(c, "getSessionName", "name")
}

// SetSessionName sets the session name.
func (c Context) SetSessionName(name string) error {
	result, err := c.callHost("setSessionName", map[string]string{"name": name})
	if err != nil {
		return err
	}
	if err := callResultError(result, nil); err != nil {
		return err
	}
	return nil
}

// SetLabel sets or clears an entry label. The label is written as given: an empty one clears the label and its entry holds `"label":""`, as Pi's
// setLabel(entryId, "") writes it. The host's failure is returned, as upstream's setLabel throws when the session cannot record the label.
func (c Context) SetLabel(entryID, label string) error {
	return c.SetLabelValue(entryID, label)
}

// SetLabelValue is SetLabel for every form Pi's setLabel(entryId, label?) takes. A nil label is the call without a label, whose entry has no label
// member; json.RawMessage("null") is a null label, written as null; a string is written as given. All but a string that is not empty clear the label.
func (c Context) SetLabelValue(entryID string, label any) error {
	args := map[string]any{"entryId": entryID}
	if label != nil {
		args["label"] = label
	}
	result, err := c.callHost("setLabel", args)
	if err != nil {
		return err
	}
	if result != nil && result.Error != nil {
		return errors.New(result.Error.Message)
	}
	return nil
}

// GetFlag returns the host's flag value, or its first registered default when no override is set. False and empty strings are values, not missing overrides. A nil value with a nil error is Pi's undefined; a host or transport failure is returned rather than replaced by the default.
func (c Context) GetFlag(name string) (any, error) {
	value, present, err := hostOptional[any](c, "getFlag", map[string]string{"name": name}, "value")
	if err != nil {
		return nil, err
	}
	if !present {
		c.ext.toolMu.RLock()
		defer c.ext.toolMu.RUnlock()
		return c.ext.flagDefaults[name], nil
	}
	return value, nil
}

// GetThinkingLevel returns the current thinking level.
func (c Context) GetThinkingLevel() (string, error) {
	return hostRequired[string](c, "getThinkingLevel", nil, "level")
}

// SetThinkingLevel sets the thinking level.
func (c Context) SetThinkingLevel(level string) {
	_, _ = c.callHost("setThinkingLevel", map[string]string{"level": level})
}

// SetModel is Pi's pi.setModel(model): it makes model, a Pi model object, the Session's model and reports whether it did. It reports false, and changes
// nothing, when the model's provider has no configured auth. The Session uses the object as given, with the members the caller left on it (its context
// window, limits, base URL, compat): a model taken from ModelRegistry and edited, or one built by hand for a provider the host knows. The model_select
// handlers have run when it returns. A Go map has no member order, so an edited or hand-built object reaches model_select with its members sorted.
//
// SetModelNamed takes a `provider/id` name instead.
func (c Context) SetModel(model map[string]any) (bool, error) {
	return c.setModel(model)
}

// SetModelNamed is SetModel for the model a `provider/id` name stands for: the registry's model of that name. An id no catalog lists names no model: the
// error is "Model not found: provider/id", as for Pi's RPC set_model, and nothing is set. A name with no slash is an openai model. It asks the host for the model object and then sets it, two calls: the
// object the first call returned is the one set, whatever the registry became in between, and an error of the first call is returned without setting.
func (c Context) SetModelNamed(spec string) (bool, error) {
	result, err := c.callHost("resolveModel", map[string]string{"spec": spec})
	if err := callResultError(result, err); err != nil {
		return false, err
	}
	if result == nil {
		return false, nil
	}
	var resolved struct {
		Model json.RawMessage `json:"model"`
		Error string          `json:"error,omitempty"`
	}
	_ = json.Unmarshal(result.Result, &resolved)
	if resolved.Error != "" {
		return false, fmt.Errorf("%s", resolved.Error)
	}
	return c.setModel(resolved.Model)
}

func (c Context) setModel(model any) (bool, error) {
	result, err := c.callHost("setModel", map[string]any{"model": model})
	// The host rejects a value that is not a chat model object; Pi's Promise rejects.
	if err := callResultError(result, err); err != nil {
		return false, err
	}
	if result == nil {
		return false, nil
	}
	var resp struct {
		Success bool   `json:"success"`
		Error   string `json:"error,omitempty"`
	}
	_ = json.Unmarshal(result.Result, &resp)
	if resp.Error != "" {
		return false, fmt.Errorf("%s", resp.Error)
	}
	return resp.Success, nil
}

// ── Tool State ───────────────────────────────────────────────────────────────

// SourceInfo mirrors upstream SourceInfo: where a tool, command, prompt
// template or skill came from.
type SourceInfo struct {
	Path    string `json:"path"`
	Source  string `json:"source"`
	Scope   string `json:"scope"`
	Origin  string `json:"origin"`
	BaseDir string `json:"baseDir,omitempty"`
	// ChangelogPath is the changelog file of the package that supplied the resource, when it has one (source-info.ts
	// SourceInfo.changelogPath). It is set for a resource a package contributed and empty otherwise.
	ChangelogPath string `json:"changelogPath,omitempty"`
}

// ToolInfo mirrors upstream ToolInfo, one entry of GetAllTools: a tool
// definition's name, description, parameter schema and prompt guidelines,
// and the SourceInfo of what registered it ("builtin" for built-in tools).
type ToolInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	// PromptGuidelines is nil when the definition has none.
	PromptGuidelines []string   `json:"promptGuidelines,omitempty"`
	SourceInfo       SourceInfo `json:"sourceInfo"`
	// Exposure, Namespace and Annotations are the tool definition's fields; Exposure is never empty in upstream.
	// upstream: types.ts:2063 (ToolInfo)
	Exposure    ToolExposure     `json:"exposure,omitempty"`
	Namespace   *ToolNamespace   `json:"namespace,omitempty"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
	// ReachesTools is the definition's reachesTools, nil for a tool that reaches no other tools. It runs the hook through the
	// host, wherever the tool is defined, so a tool_call handler can ask which tools a call may reach; a host failure panics
	// with its error, as the hook's throw.
	// upstream: types.ts:2122-2130 (ToolInfo picks reachesTools), agent-session.ts:1507 (getAllTools)
	ReachesTools ToolReachesToolsFunc `json:"-"`
	// Source is PiG's per-tool source attribution: "builtin", the
	// registering extension's name, or the source a tool declares with
	// ToolWithSource.
	//
	// Deprecated: use SourceInfo.
	Source string `json:"source,omitempty"`
}

// GetActiveTools returns the currently active tool names.
func (c Context) GetActiveTools() ([]string, error) {
	return hostRequired[[]string](c, "getActiveTools", nil, "tools")
}

// GetAllTools returns every tool in the session's registry, active or not:
// built-in tools, then extension tools. Mirrors upstream pi.getAllTools().
func (c Context) GetAllTools() ([]ToolInfo, error) {
	listed, err := hostRequired[[]struct {
		ToolInfo
		// ReachesTools is the host's mark for a tool whose definition has reachesTools: a function cannot cross the wire.
		ReachesTools bool `json:"reachesTools"`
	}](c, "getAllTools", nil, "tools")
	if err != nil {
		return nil, err
	}
	tools := make([]ToolInfo, len(listed))
	for i, entry := range listed {
		tools[i] = entry.ToolInfo
		if entry.ReachesTools {
			tools[i].ReachesTools = c.toolReachesTools(entry.Name)
		}
	}
	return tools, nil
}

// toolReachesTools is the ReachesTools of a tool GetAllTools lists: the host runs the hook of the tool it lists under the name.
//
// upstream: types.ts:621 (reachesTools)
func (c Context) toolReachesTools(name string) ToolReachesToolsFunc {
	return func(input map[string]any) ToolReach {
		if input == nil {
			input = map[string]any{}
		}
		answer, err := hostDecoded[json.RawMessage](c, "tool.reachesTools", map[string]any{"tool": name, "input": input})
		if err != nil {
			panic(err)
		}
		var all string
		if json.Unmarshal(answer, &all) == nil {
			return ToolReach{All: all == "all"}
		}
		var words []string
		if err := json.Unmarshal(answer, &words); err != nil {
			panic(fmt.Errorf("host reply to tool.reachesTools: %w", err))
		}
		return ToolReach{Words: words}
	}
}

// SetActiveTools sets the active tool list.
func (c Context) SetActiveTools(tools []string) {
	_, _ = c.callHost("setActiveTools", map[string]any{"tools": tools})
}

// RefreshTools reloads tool definitions from the host.
func (c Context) RefreshTools() {
	_, _ = c.callHost("refreshTools", nil)
}

// ── Commands ─────────────────────────────────────────────────────────────────

// CommandInfo mirrors upstream SlashCommandInfo, one entry of GetCommands.
type CommandInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Source is "extension", "prompt" or "skill".
	Source     string     `json:"source"`
	SourceInfo SourceInfo `json:"sourceInfo"`
}

// GetCommands returns the session's extension commands, prompt templates and
// skills. Mirrors upstream pi.getCommands().
func (c Context) GetCommands() ([]CommandInfo, error) {
	return hostRequired[[]CommandInfo](c, "getCommands", nil, "commands")
}

// ── Context Usage ────────────────────────────────────────────────────────────

// ContextUsage reports context-window utilization. Tokens and Percent are nil while usage is unknown after compaction.
type ContextUsage struct {
	Tokens        *int     `json:"tokens"`
	ContextWindow int      `json:"contextWindow"`
	Percent       *float64 `json:"percent"`
}

// GetContextUsage returns context-window usage. Pi's getContextUsage is `ContextUsage | undefined`: nil means no usable model context window is available, and a host or transport failure is returned as an error.
func (c Context) GetContextUsage() (*ContextUsage, error) {
	return hostDecoded[*ContextUsage](c, "getContextUsage", nil)
}

// ── System Prompt ────────────────────────────────────────────────────────────

// GetSystemPrompt returns the current system prompt text. In a before_agent_start handler it is the prompt the
// emission's shared options render now, including this handler's own edits (runner.ts:1430-1433), the same value as
// data["systemPrompt"].
func (c Context) GetSystemPrompt() (string, error) {
	if c.systemPrompt != nil {
		c.assertActive()
		return c.systemPrompt.Get()
	}
	return hostRequired[string](c, "getSystemPrompt", nil, "prompt")
}

// SystemPromptOptions holds the base inputs pi uses to build the system
// prompt. Same shape as before_agent_start event.systemPromptOptions.
// May include full context-file contents; treat as sensitive.
type SystemPromptOptions struct {
	CustomPrompt string `json:"customPrompt,omitempty"`
	// CustomPromptSet distinguishes an explicitly empty custom prompt from absence without changing CustomPrompt's string type.
	CustomPromptSet   bool     `json:"-"`
	ForceSystemPrompt *string  `json:"forceSystemPrompt,omitempty"`
	SelectedTools     []string `json:"selectedTools,omitempty"`
	// HiddenTools are the selected tools whose declarations requests leave out; the tool list and rules leave them out too.
	HiddenTools        []string                  `json:"hiddenTools,omitempty"`
	ToolSnippets       map[string]string         `json:"toolSnippets,omitempty"`
	ToolGuidelines     map[string][]string       `json:"toolGuidelines,omitempty"`
	PromptGuidelines   []string                  `json:"promptGuidelines,omitempty"`
	AppendSystemPrompt string                    `json:"appendSystemPrompt,omitempty"`
	Sections           *SystemPromptSections     `json:"sections,omitempty"`
	Cwd                string                    `json:"cwd"`
	ContextFiles       []SystemPromptContextFile `json:"contextFiles,omitempty"`
	Skills             []SystemPromptSkill       `json:"skills,omitempty"`
}

// SystemPromptContextFile is a pre-loaded context file (AGENTS.md, etc.).
type SystemPromptContextFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// SystemPromptSkill is skill metadata surfaced in the prompt.
type SystemPromptSkill struct {
	Name                   string     `json:"name"`
	Description            string     `json:"description"`
	FilePath               string     `json:"filePath"`
	BaseDir                string     `json:"baseDir"`
	SourceInfo             SourceInfo `json:"sourceInfo"`
	DisableModelInvocation bool       `json:"disableModelInvocation"`
}

// GetSystemPromptOptions returns the base inputs pi currently uses to
// build the system prompt (custom prompt, active tools, tool snippets and guidelines,
// prompt guidelines, appended text, cwd, context files, complete skill metadata). It
// reports current base inputs only, not per-turn before_agent_start
// changes. Available in command handlers.
func (c Context) GetSystemPromptOptions() (SystemPromptOptions, error) {
	return hostDecoded[SystemPromptOptions](c, "getSystemPromptOptions", nil)
}

// ── Model Info ───────────────────────────────────────────────────────────────

// ModelInfo contains structured metadata about the active model.
type ModelInfo struct {
	InputLimits         map[string]any `json:"inputLimits,omitempty"`
	ID                  string         `json:"id"`
	Name                string         `json:"name"`
	Provider            string         `json:"provider"`
	ContextWindow       int            `json:"contextWindow"`
	MaxOutputTokens     int            `json:"maxOutputTokens"`
	Reasoning           bool           `json:"reasoning"`
	InputCostPer1M      float64        `json:"inputCostPer1M"`
	OutputCostPer1M     float64        `json:"outputCostPer1M"`
	CacheReadCostPer1M  float64        `json:"cacheReadCostPer1M"`
	CacheWriteCostPer1M float64        `json:"cacheWriteCostPer1M"`
}

func (m *ModelInfo) UnmarshalJSON(data []byte) error {
	var raw struct {
		InputLimits         map[string]any  `json:"inputLimits"`
		ID                  string          `json:"id"`
		ModelID             string          `json:"modelId"`
		Name                string          `json:"name"`
		DisplayName         string          `json:"displayName"`
		Provider            json.RawMessage `json:"provider"`
		ContextWindow       int             `json:"contextWindow"`
		MaxOutputTokens     int             `json:"maxOutputTokens"`
		MaxTokens           int             `json:"maxTokens"`
		Reasoning           bool            `json:"reasoning"`
		InputCostPer1M      float64         `json:"inputCostPer1M"`
		OutputCostPer1M     float64         `json:"outputCostPer1M"`
		CacheReadCostPer1M  float64         `json:"cacheReadCostPer1M"`
		CacheWriteCostPer1M float64         `json:"cacheWriteCostPer1M"`
		Cost                *struct {
			Input      float64 `json:"input"`
			Output     float64 `json:"output"`
			CacheRead  float64 `json:"cacheRead"`
			CacheWrite float64 `json:"cacheWrite"`
		} `json:"cost"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.InputLimits = raw.InputLimits
	m.ID = raw.ID
	if m.ID == "" {
		m.ID = raw.ModelID
	}
	m.Name = raw.Name
	if m.Name == "" {
		m.Name = raw.DisplayName
	}
	m.Provider = decodeModelProvider(raw.Provider)
	m.ContextWindow = raw.ContextWindow
	m.MaxOutputTokens = raw.MaxOutputTokens
	if m.MaxOutputTokens == 0 {
		m.MaxOutputTokens = raw.MaxTokens
	}
	m.Reasoning = raw.Reasoning
	m.InputCostPer1M = raw.InputCostPer1M
	m.OutputCostPer1M = raw.OutputCostPer1M
	m.CacheReadCostPer1M = raw.CacheReadCostPer1M
	m.CacheWriteCostPer1M = raw.CacheWriteCostPer1M
	if raw.Cost != nil {
		if m.InputCostPer1M == 0 {
			m.InputCostPer1M = raw.Cost.Input
		}
		if m.OutputCostPer1M == 0 {
			m.OutputCostPer1M = raw.Cost.Output
		}
		if m.CacheReadCostPer1M == 0 {
			m.CacheReadCostPer1M = raw.Cost.CacheRead
		}
		if m.CacheWriteCostPer1M == 0 {
			m.CacheWriteCostPer1M = raw.Cost.CacheWrite
		}
	}
	return nil
}

func decodeModelProvider(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var provider string
	if err := json.Unmarshal(raw, &provider); err == nil {
		return provider
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.ID
	}
	return ""
}

// GetModelInfo returns structured metadata about the active model. Pi's model is `Model | undefined`: nil means no model is set, and a host or transport failure is returned as an error. The host's state snapshots replicate the model object, so the read costs no host round trip; a replacement context, or one made before the first snapshot, asks the host. A context of a replaced or reloaded runtime returns the stale message, as the host answered it.
func (c Context) GetModelInfo() (*ModelInfo, error) {
	if c.replacement == nil && c.ext != nil {
		if err := c.staleError(); err != nil {
			return nil, err
		}
		if info, known, err := c.ext.replicatedModelInfo(); known {
			return info, err
		}
	}
	info, err := hostDecoded[ModelInfo](c, "getModelInfo", nil)
	if err != nil || info.ID == "" {
		return nil, err
	}
	return &info, nil
}

// ── Session Branch ───────────────────────────────────────────────────────────

// BranchEntry represents a single entry in the session conversation history.
// The host sends entries in upstream's nested format:
//
//	{"type":"message","message":{"role":"assistant","content":[...],"usage":{...}}}
//
// UnmarshalJSON flattens the nested "message" object into the top-level struct
// so extension code can access entry.Role, entry.Usage, etc. directly.
type BranchEntry struct {
	ID               string         `json:"id,omitempty"`
	Type             string         `json:"type"`
	Role             string         `json:"role,omitempty"`
	Content          string         `json:"content,omitempty"`
	FirstKeptEntryID string         `json:"firstKeptEntryId,omitempty"`
	Thinking         string         `json:"thinking,omitempty"`
	Provider         string         `json:"provider,omitempty"`
	ModelID          string         `json:"model,omitempty"`
	ToolName         string         `json:"toolName,omitempty"`
	ToolCallID       string         `json:"toolCallId,omitempty"`
	IsError          bool           `json:"isError,omitempty"`
	Usage            *UsageInfo     `json:"usage,omitempty"`
	ToolCalls        []ToolCallInfo `json:"toolCalls,omitempty"`
}

// UnmarshalJSON handles the nested session entry format from the host.
// Entries arrive as {"type":"message","message":{...}} where the message
// object contains role, content, usage, etc. This method flattens the
// nested fields into the top-level BranchEntry.
func (b *BranchEntry) UnmarshalJSON(data []byte) error {
	// First pass: get the entry type and check for a nested "message" field.
	var raw struct {
		ID      string          `json:"id,omitempty"`
		Type    string          `json:"type"`
		Message json.RawMessage `json:"message,omitempty"`
		// Non-message entry fields (compaction, branch_summary, custom_message).
		Summary string `json:"summary,omitempty"`
		// Pi's custom_message content is `string | (TextContent | ImageContent)[]`.
		Content          json.RawMessage `json:"content,omitempty"`
		FirstKeptEntryID string          `json:"firstKeptEntryId,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	b.ID = raw.ID
	b.Type = raw.Type
	b.FirstKeptEntryID = raw.FirstKeptEntryID

	if len(raw.Message) > 0 && raw.Message[0] == '{' {
		// Nested message entry: flatten its fields into BranchEntry.
		var msg struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			Provider   string          `json:"provider,omitempty"`
			Model      string          `json:"model,omitempty"`
			ToolName   string          `json:"toolName,omitempty"`
			ToolCallID string          `json:"toolCallId,omitempty"`
			IsError    bool            `json:"isError,omitempty"`
			Usage      *UsageInfo      `json:"usage,omitempty"`
		}
		if err := json.Unmarshal(raw.Message, &msg); err != nil {
			return nil // graceful: leave fields empty on decode failure
		}
		b.Role = msg.Role
		b.Provider = msg.Provider
		b.ModelID = msg.Model
		b.ToolName = msg.ToolName
		b.ToolCallID = msg.ToolCallID
		b.IsError = msg.IsError
		b.Usage = msg.Usage

		// Content can be a string or an array of content blocks.
		if len(msg.Content) > 0 {
			switch msg.Content[0] {
			case '"':
				// Plain string content.
				_ = json.Unmarshal(msg.Content, &b.Content)
			case '[':
				// Array of content blocks: extract text, thinking, and tool calls.
				b.readContentBlocks(msg.Content)
			}
		}
	} else {
		// Non-message entries (compaction, branch_summary, custom_message).
		switch content := raw.Content; {
		case len(content) == 0 || string(content) == "null":
		case content[0] == '"':
			if err := json.Unmarshal(content, &b.Content); err != nil {
				return err
			}
		case content[0] == '[':
			b.readContentBlocks(content)
		default:
			return fmt.Errorf("sdk: session entry content is neither a string nor a block array: %s", content)
		}
		if b.Content == "" {
			b.Content = raw.Summary
		}
	}
	return nil
}

// readContentBlocks sets Content, Thinking and ToolCalls from a content block array. A block list that does not decode contributes nothing.
func (b *BranchEntry) readContentBlocks(raw json.RawMessage) {
	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text,omitempty"`
		Thinking  string          `json:"thinking,omitempty"`
		Name      string          `json:"name,omitempty"`
		ID        string          `json:"id,omitempty"`
		Arguments json.RawMessage `json:"arguments,omitempty"`
		Input     json.RawMessage `json:"input,omitempty"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var textParts []string
		for _, block := range blocks {
			switch block.Type {
			case "text":
				textParts = append(textParts, block.Text)
			case "thinking":
				b.Thinking += block.Thinking
			case "tool_use", "toolCall":
				args := toolCallArguments(block.Arguments)
				if args == "" {
					args = toolCallArguments(block.Input)
				}
				b.ToolCalls = append(b.ToolCalls, ToolCallInfo{
					Name: block.Name,
					ID:   block.ID,
					Args: args,
				})
			case "tool_result":
				// tool results in user messages; extract text
				textParts = append(textParts, block.Text)
			}
		}
		b.Content = strings.Join(textParts, "")
	}
}

// toolCallArguments is the arguments of a tool call block as the text a tool call carries: Pi's ToolCall.arguments is an object (JSON text of it), and a
// provider that streams them as a string keeps that string. An absent or null value is "".
func toolCallArguments(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return text
		}
	}
	return string(raw)
}

// UsageInfo contains token usage data for an assistant message.
type UsageInfo struct {
	Input       int `json:"input"`
	Output      int `json:"output"`
	CacheRead   int `json:"cacheRead"`
	CacheWrite  int `json:"cacheWrite"`
	TotalTokens int `json:"totalTokens"`
}

// ToolCallInfo describes a tool invocation in an assistant message.
type ToolCallInfo struct {
	Name string `json:"name"`
	ID   string `json:"id"`
	Args string `json:"args"`
}

// GetBranch returns the conversation branch as []BranchEntry.
// The slice and its entry values are copies.
// Nested fields are shared with the decoded mirror and must be treated as read-only.
// GetBranch returns nil without a session.
func (c Context) GetBranch() ([]BranchEntry, error) {
	if c.replacement != nil {
		raw, err := sessionValue[[]json.RawMessage](c.SessionManager(), "getBranch", map[string]any{"fromId": nil})
		if err != nil || len(raw) == 0 {
			return nil, err
		}
		branch := make([]BranchEntry, 0, len(raw))
		for _, entry := range raw {
			var decoded BranchEntry
			if json.Unmarshal(entry, &decoded) == nil {
				branch = append(branch, decoded)
			}
		}
		return branch, nil
	}
	if err := c.ext.ensureSessionLog(); err != nil {
		return nil, err
	}
	entries := c.ext.session.getBranchEntries()
	if len(entries) == 0 {
		return nil, nil
	}
	branch := make([]BranchEntry, len(entries))
	for i, entry := range entries {
		if entry != nil {
			branch[i] = *entry
		}
	}
	return branch, nil
}

// ── Session state ───────────────────────────────────────────────────────────

// GetEntries returns all session entries.
func (c Context) GetEntries() ([]json.RawMessage, error) {
	if c.replacement != nil {
		return sessionValue[[]json.RawMessage](c.SessionManager(), "getEntries", nil)
	}
	if err := c.ext.ensureSessionLog(); err != nil {
		return nil, err
	}
	return c.ext.session.getEntries(), nil
}

// GetSessionID returns the current session ID, including for in-memory sessions. The host's state snapshots replicate it, so the read costs no host round trip; a replacement context, or one made before the first snapshot, asks the host. A context of a replaced or reloaded runtime returns the stale message, as the host answered it.
func (c Context) GetSessionID() (string, error) {
	if s, known, err := c.localSession(); known {
		return s.id, err
	}
	return hostRequired[string](c, "getSessionID", nil, "sessionId")
}

// GetSessionFile returns the current session file path. Pi's getSessionFile is `string | undefined`: nil means an in-memory session. Like [Context.GetSessionID] it is replicated: the host pushes it when a Session is replaced.
func (c Context) GetSessionFile() (*string, error) {
	if s, known, err := c.localSession(); known {
		return optionalString(s.file), err
	}
	return hostOptionalString(c, "getSessionFile", "sessionFile")
}

// GetLeafID returns the current leaf entry ID. Pi's getLeafId is `string | null`: nil means an empty session.
func (c Context) GetLeafID() (*string, error) {
	return hostOptionalString(c, "getLeafID", "leafId")
}

// ── Provider ─────────────────────────────────────────────────────────────────

// GetModelAuth returns auth credentials for a specific provider+model. A host or transport failure is returned as an error.
func (c Context) GetModelAuth(providerID, modelID string) (json.RawMessage, error) {
	result, err := c.callHost("getModelAuth", map[string]string{
		"provider": providerID,
		"modelId":  modelID,
	})
	if err := callResultError(result, err); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("host returned no result")
	}
	return result.Result, nil
}

// modelStreamItem is one event of a ModelEventStream.
type modelStreamItem struct {
	event map[string]any
	// wire is event as it was when the author pushed it, with the error of encoding it; the SDK writes it to the host. It is nil for an event the SDK built or decoded itself.
	wire json.RawMessage
	err  error
}

// payload is the event as the host receives it.
func (q modelStreamItem) payload() any {
	if q.wire != nil {
		return q.wire
	}
	return q.event
}

// ModelEventStream is the SDK-side pull stream for host model operations.
type ModelEventStream struct {
	mu        sync.Mutex
	delivery  sync.Mutex
	queue     []modelStreamItem
	changed   chan struct{}
	done      chan struct{}
	terminal  bool
	result    map[string]any
	startOnce sync.Once
	started   chan error
	// resultWire is the result as it was when the author ended the stream, with the error of encoding it (see modelStreamItem.wire).
	resultWire json.RawMessage
	resultErr  error
	// A stream made by CreateAssistantMessageEventStream times its response as pi-ai's AssistantMessageEventStream does (see timeMessage); one the SDK makes for a host
	// operation does not, because the host already timed that response.
	timed       bool
	startedAt   int64
	startedMono time.Time
}

// timeMessage is AssistantMessageEventStream's #time (packages/ai/src/utils/event-stream.ts): the final message gets durationMs, the milliseconds since the stream was created
// on a monotonic clock, unless the message already has one or its timestamp predates the stream (a response that started elsewhere, such as a deferred result fetched
// later, stays untimed). The caller holds s.mu.
func (s *ModelEventStream) timeMessage(message map[string]any) {
	if !s.timed || s.terminal || message == nil {
		return
	}
	if _, present := message["durationMs"]; present {
		return
	}
	if timestamp, ok := jsNumberValue(message["timestamp"]); ok && timestamp < float64(s.startedAt) {
		return
	}
	message["durationMs"] = math.Max(0, math.Round(float64(time.Since(s.startedMono))/float64(time.Millisecond)))
}

// jsNumberValue reads a message timestamp that is a JSON number, whatever Go type the caller built it with.
func jsNumberValue(value any) (float64, bool) {
	switch value := value.(type) {
	case float64:
		return value, true
	case float32:
		return float64(value), true
	case int:
		return float64(value), true
	case int32:
		return float64(value), true
	case int64:
		return float64(value), true
	case uint64:
		return float64(value), true
	case json.Number:
		number, err := value.Float64()
		return number, err == nil
	}
	return 0, false
}

// End completes iteration and resolves the final provider result. The host receives the result as it is now.
func (s *ModelEventStream) End(result map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminal {
		return
	}
	s.timeMessage(result)
	s.terminal = true
	s.result = result
	s.resultWire, s.resultErr = snapshotMessage(result)
	close(s.done)
	close(s.changed)
	s.changed = make(chan struct{})
}

func newModelEventStream() *ModelEventStream {
	return &ModelEventStream{changed: make(chan struct{}), done: make(chan struct{}), started: make(chan error, 1)}
}

func (s *ModelEventStream) markStarted(err error) {
	s.startOnce.Do(func() { s.started <- err; close(s.started) })
}

// push queues an event the SDK built or decoded itself: nobody else holds its map, so it is queued as it is.
func (s *ModelEventStream) push(event map[string]any) { s.enqueue(event, false) }

// enqueue queues event in source order; a done or error event ends the stream. An event an author pushed is encoded here, on the author's goroutine, so the host receives it as it
// was at the push: the forwarder runs on another goroutine and must not read a map the author may still be changing. Events yields item.event, the author's own map.
func (s *ModelEventStream) enqueue(event map[string]any, pushedByAuthor bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminal {
		return
	}
	item := modelStreamItem{event: event}
	eventType, _ := event["type"].(string)
	var final map[string]any
	var finalKey string
	switch eventType {
	case "done":
		finalKey = "message"
	case "error":
		finalKey = "error"
	}
	if finalKey != "" {
		final, _ = event[finalKey].(map[string]any)
	}
	ends := eventType == "done" || eventType == "error"
	if ends {
		s.timeMessage(final)
	}
	var finalWire json.RawMessage
	if pushedByAuthor {
		// pig divergence (D615): the host receives the event as it was at the push, where Pi's consumer reads the shared message at its own turn.
		item.wire, finalWire, item.err = snapshotEvent(event, finalKey, final)
	}
	s.queue = append(s.queue, item)
	if ends {
		s.terminal = true
		s.result = final
		if pushedByAuthor {
			s.resultWire, s.resultErr = finalWire, item.err
		}
		close(s.done)
	}
	close(s.changed)
	s.changed = make(chan struct{})
}

// snapshotMessage encodes a message the author handed over, or returns nil for no message.
func snapshotMessage(message map[string]any) (json.RawMessage, error) {
	if message == nil {
		return nil, nil
	}
	return json.MarshalJS(message)
}

// snapshotEvent encodes an event the author pushed, and final, the message a terminal event carries under finalKey (nil for any other event). The message is encoded once: the event embeds
// those bytes, and the stream's result is the same bytes. The error is that of encoding either.
func snapshotEvent(event map[string]any, finalKey string, final map[string]any) (wire, finalWire json.RawMessage, err error) {
	if final == nil {
		wire, err = json.MarshalJS(event)
		return wire, nil, err
	}
	if finalWire, err = json.MarshalJS(final); err != nil {
		return nil, nil, err
	}
	shown := make(map[string]any, len(event))
	maps.Copy(shown, event)
	shown[finalKey] = finalWire
	wire, err = json.MarshalJS(shown)
	return wire, finalWire, err
}

// Events returns model events in host order until terminal or cancellation.
func (s *ModelEventStream) Events(ctx context.Context) <-chan map[string]any {
	out := make(chan map[string]any)
	go func() {
		defer close(out)
		s.drain(ctx, func(item modelStreamItem) bool {
			select {
			case out <- item.event:
				return true
			case <-ctx.Done():
				return false
			}
		})
	}()
	return out
}

// drain hands the queued events to emit in source order until the stream is terminal and empty or ctx is done. An event is consumed once emit returns true; when emit returns
// false drain stops and the event stays queued. ctx is read again after an event is taken: an author that saw the cancel pushed its later events after ctx was done, so none of
// them is handed to emit, also when the cancel arrived between the read at the top of the loop and the take.
func (s *ModelEventStream) drain(ctx context.Context, emit func(modelStreamItem) bool) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		s.delivery.Lock()
		s.mu.Lock()
		if len(s.queue) > 0 {
			item := s.queue[0]
			s.mu.Unlock()
			if ctx.Err() != nil || !emit(item) {
				s.delivery.Unlock()
				return
			}
			s.mu.Lock()
			s.queue[0] = modelStreamItem{}
			s.queue = s.queue[1:]
			if len(s.queue) == 0 {
				s.queue = nil
			}
			s.mu.Unlock()
			s.delivery.Unlock()
			continue
		}
		if s.terminal {
			s.mu.Unlock()
			s.delivery.Unlock()
			return
		}
		changed := s.changed
		s.mu.Unlock()
		s.delivery.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// Result waits for and returns the decoded terminal assistant message.
func (s *ModelEventStream) Result() map[string]any {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result
}

// resultPayload waits for the terminal message and returns what the host receives as the stream's result: the message as it was when the author ended the stream.
func (s *ModelEventStream) resultPayload() (any, error) {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resultErr != nil {
		return nil, s.resultErr
	}
	if s.resultWire != nil {
		return s.resultWire, nil
	}
	return s.result, nil
}

// forward writes the stream's events to the host through send in source order until the stream ends or ctx is done. It stops at the first event the author pushed that cannot be
// encoded, or the first error of send, and returns that error.
func (s *ModelEventStream) forward(ctx context.Context, send func(payload any) error) error {
	var failure error
	s.drain(ctx, func(item modelStreamItem) bool {
		if failure = item.err; failure == nil {
			failure = send(item.payload())
		}
		return failure == nil
	})
	return failure
}

func modelStreamErrorEvent(err error, model map[string]any) map[string]any {
	provider, _ := model["provider"].(string)
	if provider == "" {
		if value, ok := model["provider"].(map[string]any); ok {
			provider, _ = value["id"].(string)
		}
	}
	modelID, _ := model["modelId"].(string)
	if modelID == "" {
		modelID, _ = model["id"].(string)
	}
	api, _ := model["api"].(string)
	return map[string]any{
		"type": "error", "reason": "error",
		"error": map[string]any{
			"role": "assistant", "content": []any{}, "api": api,
			"provider": provider, "model": modelID,
			"usage": map[string]any{
				"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "totalTokens": 0,
				"cost": map[string]any{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "total": 0},
			},
			"stopReason": "error", "errorMessage": err.Error(), "timestamp": time.Now().UnixMilli(),
		},
	}
}

// ModelRegistry exposes Session model discovery, request authentication, and
// model operations through the host-owned runtime.
type ModelRegistry struct {
	context Context
	// runtime is the ModelRuntime this registry forwards to ([NewModelRegistry]); nil is the Session's registry.
	runtime *ModelRuntime
}

// ModelRegistry returns the current Session model registry facade.
func (c Context) ModelRegistry() ModelRegistry { return ModelRegistry{context: c} }

// Find resolves a model by exact provider and model ID through the host registry. It returns a nil map and a nil error when no model matches, as Pi's find returns undefined (model-registry.ts:72); a host or transport failure is the error, never a model that is absent.
func (r ModelRegistry) Find(providerID, modelID string) (map[string]any, error) {
	if r.runtime != nil {
		return r.runtime.GetModel(providerID, modelID)
	}
	return hostValue[map[string]any](r.context, "getModel", map[string]string{"provider": providerID, "modelId": modelID})
}

// GetApiKeyAndHeaders resolves request authentication through the host.
func (r ModelRegistry) GetApiKeyAndHeaders(model map[string]any) (map[string]any, error) {
	if r.runtime != nil {
		return r.runtime.requestAuth(model), nil
	}
	provider, _ := model["provider"].(string)
	if provider == "" {
		if value, ok := model["provider"].(map[string]any); ok {
			provider, _ = value["id"].(string)
		}
	}
	modelID, _ := model["modelId"].(string)
	if modelID == "" {
		modelID, _ = model["id"].(string)
	}
	result, err := r.context.callHost("getModelAuth", map[string]string{"provider": provider, "modelId": modelID})
	if err := callResultError(result, err); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}
	var auth map[string]any
	if err := json.Unmarshal(result.Result, &auth); err != nil {
		return nil, err
	}
	return auth, nil
}

func (r ModelRegistry) Stream(model, request, options map[string]any) *ModelEventStream {
	if r.runtime != nil {
		return r.runtime.Stream(model, request, options)
	}
	return r.stream(model, request, options, false)
}

func (r ModelRegistry) stream(model, request, options map[string]any, simple bool) *ModelEventStream {
	return r.streamOn(nil, model, request, options, simple)
}

// streamOn runs the stream on the session graph ModelRuntime object owner; nil is the Session's runtime.
func (r ModelRegistry) streamOn(owner *graphObject, model, request, options map[string]any, simple bool) *ModelEventStream {
	stream := newModelEventStream()
	streamID := fmt.Sprintf("model-stream-%d", r.context.ext.modelStreamSeq.Add(1))
	r.context.ext.modelStreamsMu.Lock()
	r.context.ext.modelStreams[streamID] = stream
	r.context.ext.modelStreamsMu.Unlock()
	merged := make(map[string]any, len(request)+len(options))
	maps.Copy(merged, request)
	callbacks := takeModelStreamCallbacks(options, model)
	for key, value := range options {
		if !modelStreamCallbackOption(key) {
			merged[key] = value
		}
	}
	if callbacks != nil {
		r.context.ext.modelStreamsMu.Lock()
		r.context.ext.modelStreamCallbacks[streamID] = callbacks
		r.context.ext.modelStreamsMu.Unlock()
	}
	go func() {
		// The host runs the stream on the runtime's object by handle: it stays reachable until the stream's call is answered.
		defer keepAlive(owner)
		call := map[string]any{"streamId": streamID, "model": model, "request": merged, "simple": simple}
		if owner != nil {
			call["runtime"] = owner.handle
		}
		if callbacks != nil {
			callbacks.flags(call)
		}
		result, err := r.context.callHost("modelStream", call)
		if err := callResultError(result, err); err != nil {
			stream.push(modelStreamErrorEvent(err, model))
		} else {
			// The host sends every model_stream_event before its call result, but
			// the main loop applies notifications after the read loop routes the
			// result here. Unregister only after those notifications are applied.
			ext := r.context.ext
			ext.waitNotifications(ext.conn.notifications.Load(), stream.done)
			stream.push(modelStreamErrorEvent(errors.New("model stream ended without a terminal event"), model))
		}
		r.context.ext.modelStreamsMu.Lock()
		delete(r.context.ext.modelStreams, streamID)
		delete(r.context.ext.modelStreamCallbacks, streamID)
		r.context.ext.modelStreamsMu.Unlock()
		if callbacks != nil {
			callbacks.closeFetches()
		}
	}()
	return stream
}

func (r ModelRegistry) StreamSimple(model, request, options map[string]any) *ModelEventStream {
	if r.runtime != nil {
		return r.runtime.StreamSimple(model, request, options)
	}
	return r.stream(model, request, options, true)
}

func (r ModelRegistry) Complete(model, request, options map[string]any) map[string]any {
	if r.runtime != nil {
		return r.runtime.Complete(model, request, options)
	}
	return r.Stream(model, request, options).Result()
}

// Complete performs an LLM completion using the host's provider infrastructure.
func (c Context) Complete(model, request, auth map[string]any) (json.RawMessage, error) {
	result, err := c.callHost("complete", map[string]any{
		"model":   model,
		"request": request,
		"auth":    auth,
	})
	if err != nil {
		return nil, err
	}
	if err := callResultError(result, nil); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}
	return result.Result, nil
}

// ── Shell ─────────────────────────────────────────────────────────────────────

// ExecResult contains the result of a shell command execution.
type ExecResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"code"`
	// Killed reports that the command was terminated by pi: its timeout, cancellation, or output over MaxBuffer.
	Killed bool `json:"killed"`
	// Truncated reports that the output exceeded MaxBuffer: Stdout and Stderr are incomplete and ExitCode is nonzero.
	Truncated bool `json:"truncated"`
}

// ExecOptions are the options of [Context.ExecWithOptions], upstream's ExecOptions.
type ExecOptions struct {
	// Timeout kills the command after this many milliseconds. Pi's timeout is
	// a JavaScript number, so fractional and very large values are preserved.
	// Only a positive value starts a timer; zero is omitted.
	Timeout float64 `json:"timeout,omitempty"`
	// Cwd is the command's working directory. Empty uses the session's.
	Cwd string `json:"cwd,omitempty"`
	// MaxBuffer is the byte limit of stdout and stderr together. Output past it terminates the command and the result has Truncated
	// and Killed set and a nonzero ExitCode; a character the limit cuts is dropped whole. nil is undefined: 256 MiB, capped by the
	// runtime string limit. Pi's maxBuffer is a JavaScript number that must be an integer from 0 to that limit: the host fails
	// the call for a fraction, a negative value or a value above it (and the call fails here for NaN or an infinity).
	MaxBuffer *float64 `json:"maxBuffer,omitempty"`
	// Signal is upstream's options.signal. When it is done the host terminates the command, as Pi does: the command alone
	// receives SIGTERM (the process is killed on Windows), no descendant is signalled, and the call returns the output
	// written so far with Killed set and ExitCode 143 (128 + SIGTERM), which is what a command that a signal ended reports. A Signal that is done
	// before the call starts the command and ends it at once. SIGKILL follows the SIGTERM five seconds later if the command has not
	// exited, as it does for a timeout or a MaxBuffer overflow.
	//
	// Without a Signal the command ends when the calling request is cancelled. A Signal replaces that cancellation, as
	// upstream's exec has no signal but the one the caller passes: cancelling the request then leaves the command running
	// and the call waits for its result.
	Signal context.Context `json:"-"`
}

// Exec runs a shell command through the host's bash executor.
func (c Context) Exec(command string, args []string) (*ExecResult, error) {
	return c.exec(map[string]any{"command": command, "args": args})
}

// ExecWithOptions is [Context.Exec] with upstream's exec options.
func (c Context) ExecWithOptions(command string, args []string, opts ExecOptions) (*ExecResult, error) {
	// Upstream rejects a maxBuffer that is not an integer before it spawns. NaN and the infinities cross the wire as null, which the host reads as
	// undefined, so the call fails here instead.
	if opts.MaxBuffer != nil && (math.IsNaN(*opts.MaxBuffer) || math.IsInf(*opts.MaxBuffer, 0)) {
		return nil, errors.New("maxBuffer must be an integer between 0 and the runtime string limit")
	}
	payload := map[string]any{"command": command, "args": args, "options": opts}
	if opts.Signal == nil {
		return c.exec(payload)
	}
	signal := opts.Signal
	execID := fmt.Sprintf("exec-%d", c.ext.executeSeq.Add(1))
	payload["execId"], payload["ownSignal"] = execID, true
	// The abort reaches the host through a second call, ordered after the exec call's frame: the host applies a cancel only
	// after the call it names started the command, so a signal that is done already still spawns the command and then ends
	// it, as core/exec.ts does. The call is detached from the request, which replaces its cancellation.
	stop := make(chan struct{})
	var watcher sync.WaitGroup
	result, err := c.callHostAfterBegin("exec", payload, true, func() {
		watcher.Go(func() {
			select {
			case <-signal.Done():
				cancelResult, cancelErr := c.ext.conn.call("exec.cancel", struct {
					ExecID string `json:"execId"`
				}{execID})
				if err := callResultError(cancelResult, cancelErr); err != nil {
					reportHostCallFailure("exec.cancel", err, nil)
				}
			case <-stop:
			}
		})
	})
	close(stop)
	watcher.Wait()
	return execResult(result, err)
}

func (c Context) exec(payload map[string]any) (*ExecResult, error) {
	result, err := c.callHost("exec", payload)
	return execResult(result, err)
}

func execResult(result *callResultMsg, err error) (*ExecResult, error) {
	if err != nil {
		return nil, err
	}
	if err := callResultError(result, nil); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}
	var exec ExecResult
	_ = json.Unmarshal(result.Result, &exec)
	return &exec, nil
}

// ── Theme ────────────────────────────────────────────────────────────────────

// GetAllThemes returns all available themes with their names and paths. A host or transport failure is returned rather than an empty list.
func (c Context) GetAllThemes() ([]ThemeMeta, error) {
	return hostRequired[[]ThemeMeta](c, "ui.getAllThemes", nil, "themes")
}

// GetTheme loads a theme by name without switching to it.
func (c Context) GetTheme(name string) (Theme, error) {
	result, err := c.callHost("ui.getTheme", map[string]string{"name": name})
	if err := callResultError(result, err); err != nil {
		return nil, err
	}
	var resp struct {
		Theme Theme `json:"theme"`
	}
	if result == nil {
		return nil, nil
	}
	if err := json.Unmarshal(result.Result, &resp); err != nil {
		return nil, err
	}
	return resp.Theme, nil
}

// SetTheme switches the current theme by name.
func (c Context) SetTheme(name string) (bool, string) {
	result, err := c.callHost("ui.setTheme", map[string]string{"theme": name})
	if err != nil || result == nil {
		return false, err.Error()
	}
	var resp struct {
		Success bool   `json:"success"`
		Error   string `json:"error,omitempty"`
	}
	_ = json.Unmarshal(result.Result, &resp)
	return resp.Success, resp.Error
}

// ── Widgets & advanced UI ───────────────────────────────────────────────────

// SetWidget sets or clears a widget. A []string is content the host lays out as
// Pi does for ctx.ui.setWidget(key, string[]): each entry becomes Text(line, 1,
// 0) at the host's width, the first ten entries are shown, and a muted
// "... (widget truncated)" row follows a longer list (interactive-mode.ts:2321-2336).
// A row wider than the pane wraps; it never reaches the renderer over-wide.
//
// A non-nil []string with no options goes out as a widget_push frame without a
// width, which the host applies in arrival order and never answers: Pi's
// setWidget returns void, so it may be called from an [Context.OnWidthChange]
// handler, and the error reports only a failure to send. In RPC mode, where
// the width never changes and Pi writes one request per call, in call order and
// before the handler's response, the list waits for the host like every other
// shape: an unanswered frame has no place in that order.
//
// A [kit.View] is the kit form of a widget component factory (D107): the host
// renders it at the widget's width every frame. Without options it goes out
// as a widget_push, and with options as a ui.setWidget call; neither carries
// lines. After the session was replaced or reloaded, every form returns the stale message as an error and sends nothing.
func (c Context) SetWidget(key string, content any, options ...WidgetOptions) error {
	if err := c.staleError(); err != nil {
		return err
	}
	if view, ok := content.(kit.View); ok {
		return c.setWidgetView(key, view, options)
	}
	c.ext.replaceViewSurface(widgetViewSurfaceID(key), nil)
	c.ext.replaceSurfaceID(widgetRendererID(key), nil)
	if lines, ok := content.([]string); ok && lines != nil && len(options) == 0 && !c.rpcMode() {
		return c.ext.conn.pushWidget(key, lines)
	}
	var opts WidgetOptions
	if len(options) > 0 {
		opts = options[0]
	}
	result, err := c.callHost("ui.setWidget", map[string]any{
		"key":     key,
		"content": content,
		"options": opts,
	})
	return callResultError(result, err)
}

// SetFooter replaces the default footer with pre-rendered lines when lines
// is a non-empty []string, or clears a previously set footer when lines is nil.
// Component factories (non-string values) cannot be serialized across the
// subprocess boundary; use [Context.SetFooterRenderer] for a footer laid out at
// the host's width.
//
// Pi renders a footer component at the current width every frame, so it never
// paints rows laid out for another width. The rows sent here carry the width
// the SDK holds when they are sent, and the host paints them only at that
// width: after a resize they stay hidden until the extension sends rows for the
// new width (see [Context.OnWidthChange]). Rows that were laid out for an
// earlier Context.Width than the one current at this call are tagged with the
// later width; a footer that must never be wrong renders through
// SetFooterRenderer. Setting rows replaces any footer renderer.
func (c Context) SetFooter(lines []string) error {
	return c.setSurface(footerMethod, lines)
}

// SetLogin replaces the shared header with a login rendered by the host.
// The host validates the definition and remains authoritative for rendering.
func (c Context) SetLogin(definition LoginDefinition) error {
	result, err := c.ext.conn.call("ui.setLogin", definition)
	return callResultError(result, err)
}

// RegisterSprite adds a sprite to /sprite, where the user can choose and save
// it. The host validates the definition; registering the same ID again replaces
// this extension's sprite, and the sprite leaves /sprite when the extension
// unloads.
func (c Context) RegisterSprite(definition SpriteDefinition) error {
	result, err := c.ext.conn.call("ui.registerSprite", definition)
	return callResultError(result, err)
}

// SetHeader replaces the default header with pre-rendered lines when lines
// is a non-empty []string, or clears a previously set header when lines is nil.
// Component factories (non-string values) cannot be serialized across the
// subprocess boundary; use [Context.SetHeaderRenderer] for a header laid out at
// the host's width. The rows carry the width the SDK holds when they are sent,
// as described at [Context.SetFooter].
func (c Context) SetHeader(lines []string) error {
	return c.setSurface(headerMethod, lines)
}

// Custom opens a focused remote component. Pass a [RemoteComponent], or a
// [ViewComponent] the host renders, as factory and [RemoteOverlayOptions] (or
// an equivalent JSON object) as options. Other factory values retain the
// explicit unsupported error because live host TUI component objects cannot
// cross a subprocess boundary. With no UI, Custom returns nil without invoking
// component callbacks. In RPC mode it also returns nil without invoking them,
// as Pi's rpc-mode.ts custom() resolves undefined; the host call keeps the
// dialog scope, as the Node runtime's does.
func (c Context) Custom(factory any, options any) (any, error) {
	if !c.HasUI() {
		return nil, nil
	}
	if c.Mode() == "rpc" {
		result, err := c.callHost("ui.custom", map[string]any{"key": fmt.Sprintf("custom-%d", c.ext.overlaySeq.Add(1))})
		return nil, callResultError(result, err)
	}
	c.reportRequestState("blocked", "user")
	var component overlayComponent
	switch factory := factory.(type) {
	case ViewComponent:
		component = factory
	case RemoteComponent:
		component = factory
	}
	if component == nil {
		result, err := c.callHost("ui.custom", map[string]any{})
		if err := callResultError(result, err); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: custom component must implement sdk.RemoteComponent or sdk.ViewComponent", ErrUnsupportedSubprocessUI)
	}
	return c.runRemoteComponent(component, options)
}

func (c Context) runRemoteComponent(component overlayComponent, options any) (_ any, returnErr error) {
	key := fmt.Sprintf("custom-%d", c.ext.overlaySeq.Add(1))
	overlay := newRemoteOverlay(component)
	overlay.frontend = c.ext.frontendAttached
	onHandle, options := overlayOnHandle(options)
	overlay.onHandle = onHandle
	overlay.ext = c.ext
	c.ext.overlaysMu.Lock()
	c.ext.overlays[key] = overlay
	c.ext.overlaysMu.Unlock()
	defer func() {
		stopped := overlay.stop()
		c.ext.overlaysMu.Lock()
		delete(c.ext.overlays, key)
		c.ext.overlaysMu.Unlock()
		if !stopped {
			if returnErr == nil {
				returnErr = errors.New("focused component did not stop before the cleanup deadline")
			}
			return
		}
		if disposer, ok := component.(RemoteComponentDisposer); ok {
			// Upstream resolves the custom call before cleanup and ignores a
			// disposer panic. Keep one bad component from killing its extension.
			func() {
				defer func() { _ = recover() }() // upstream: coding-agent/src/modes/interactive/interactive-mode.ts:showExtensionCustom

				disposer.Dispose()
			}()
		}
	}()

	args := map[string]any{"key": key}
	if options != nil {
		encoded, err := json.MarshalJS(options)
		if err != nil {
			return nil, fmt.Errorf("encode custom overlay options: %w", err)
		}
		if err := json.Unmarshal(encoded, &args); err != nil {
			return nil, fmt.Errorf("custom overlay options must be an object: %w", err)
		}
		args["key"] = key
	}
	overlay.renderWidth = remoteRenderWidth(args)
	// Pi sets hasHandle only for an overlay: a plain focused component has no handle to publish.
	if onHandle != nil && args["overlay"] == true {
		args["hasHandle"] = true
	} else {
		overlay.onHandle = nil
	}
	// Arm input and invalidation before the host sees the open call. A fused
	// transport can focus the overlay and return the first key while beginCallFor
	// is still sending the request.
	if err := overlay.start(c.hostConnection(), key, c.Width); err != nil {
		return nil, err
	}
	pending, err := c.beginHostCall("ui.custom", args)
	if err != nil {
		return nil, err
	}
	if err := overlay.render(c.hostConnection(), key, c.terminalWidth()); err != nil {
		_ = c.hostConnection().notify("ui.custom.close", map[string]any{"key": key})
		_, _ = c.hostConnection().waitCall(pending)
		return nil, err
	}
	result, err := c.hostConnection().waitCall(pending)
	c.reportRequestState("progress", "")
	if err := callResultError(result, err); err != nil {
		return nil, err
	}
	if result == nil || len(result.Result) == 0 || string(result.Result) == "null" {
		return nil, nil
	}
	var response struct {
		Result any  `json:"result"`
		Ok     bool `json:"ok"`
	}
	if err := json.Unmarshal(result.Result, &response); err != nil {
		return nil, err
	}
	if !response.Ok {
		return nil, nil
	}
	return response.Result, nil
}

// OnTerminalInput subscribes to raw terminal input, receiving every chunk
// before the editor does. The host is told to start forwarding only on the
// first subscription and to stop on the last, so an extension that never
// subscribes costs the input loop nothing.
//
// The returned unsubscribe is idempotent. With no UI, no subscription is retained.
func (c Context) OnTerminalInput(handler TerminalInputHandler) (func(), error) {
	if !c.HasUI() {
		return func() {}, nil
	}
	if handler == nil {
		return func() {}, fmt.Errorf("OnTerminalInput: handler must not be nil")
	}
	e := c.ext

	e.terminalInputMu.Lock()
	e.terminalInputNextID++
	id := e.terminalInputNextID
	e.terminalInputFuncs = append(e.terminalInputFuncs, terminalInputSub{id: id, handler: handler})
	first := len(e.terminalInputFuncs) == 1
	e.terminalInputMu.Unlock()

	unsubscribe := sync.OnceFunc(func() {
		e.terminalInputMu.Lock()
		e.terminalInputFuncs = slices.DeleteFunc(e.terminalInputFuncs, func(s terminalInputSub) bool {
			return s.id == id
		})
		last := len(e.terminalInputFuncs) == 0
		e.terminalInputMu.Unlock()
		if last {
			_, _ = e.conn.call("ui.offTerminalInput", map[string]any{})
		}
	})

	if !first {
		return unsubscribe, nil
	}
	result, err := e.conn.call("ui.onTerminalInput", map[string]any{})
	if err := callResultError(result, err); err != nil {
		unsubscribe()
		return func() {}, err
	}
	return unsubscribe, nil
}

// SetEditorComponent installs an editor in place of the host's, as Pi's ctx.ui.setEditorComponent does. The
// factory is an [EditorFactory]: it receives the host's default editor, which the component embeds as its
// `super`. A nil factory restores the host's editor. With no UI, or in RPC mode, it ignores the factory, as Pi does.
func (c Context) SetEditorComponent(factory EditorFactory) error {
	// upstream: modes/rpc/rpc-mode.ts setEditorComponent is a no-op, so the factory never runs there.
	if !c.HasUI() || c.Mode() == "rpc" {
		return nil
	}
	if factory != nil {
		return c.ext.installEditor(factory)
	}
	c.ext.editorMu.Lock()
	previous := c.ext.editor
	c.ext.editor = nil
	c.ext.editorMu.Unlock()
	if previous != nil {
		previous.close()
	}
	result, err := c.callHost("ui.setEditorComponent", map[string]any{"clear": true})
	return callResultError(result, err)
}

// GetEditorComponent returns the [EditorFactory] this extension installed with [Context.SetEditorComponent] while that editor is the host's, as Pi's
// ctx.ui.getEditorComponent returns the configured factory (interactive-mode.ts:2664). It is nil before an install, once this or another extension
// restored the host's editor, and with no UI or in RPC mode, where installing does nothing (rpc-mode.ts:281). Another extension's factory lives in
// that extension's process, so after another extension installs its editor the result is nil where Pi returns that factory. The result stays `any`
// so the method's signature does not change; a non-nil result is an EditorFactory.
func (c Context) GetEditorComponent() any {
	if factory := c.ext.installedEditorFactory(); factory != nil {
		return factory
	}
	return nil
}

// ── Tool expansion ───────────────────────────────────────────────────────────

// GetToolsExpanded returns whether tool outputs are expanded.
func (c Context) GetToolsExpanded() (bool, error) {
	return hostRequired[bool](c, "ui.getToolsExpanded", nil, "expanded")
}

// SetToolsExpanded sets whether tool outputs are expanded.
func (c Context) SetToolsExpanded(expanded bool) {
	_, _ = c.callHost("ui.setToolsExpanded", map[string]any{"expanded": expanded})
}

// ── Local state (cached from ready message) ──────────────────────────────────

// ConfigHome returns the pig config root directory: PIG_HOME, else XDG_CONFIG_HOME/pig, else ~/.pig. An empty variable falls through to the next choice, a leading ~ or ~/ expands to the home directory, and any other value stays literal. It returns an error, never a relative path, when the home directory is needed and cannot be found. It is the same policy as the host's internal/configroot and the Python, Rust and Node SDKs; test/extension-conformance runs one env matrix through all of them.
func (c Context) ConfigHome() (string, error) {
	home := func() (string, error) {
		dir, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate home directory: %w", err)
		}
		return dir, nil
	}
	expand := func(path string) (string, error) {
		rest, ok := strings.CutPrefix(path, "~/")
		if path != "~" && !ok {
			return path, nil
		}
		dir, err := home()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return dir, nil
		}
		return filepath.Join(dir, rest), nil
	}
	if v := os.Getenv("PIG_HOME"); v != "" {
		return expand(v)
	}
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		base, err := expand(v)
		if err != nil {
			return "", err
		}
		return filepath.Join(base, "pig"), nil
	}
	dir, err := home()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ".pig"), nil
}

// assertActive panics with the Host's stale message once the session was replaced or reloaded, as Pi's ExtensionContext getters throw it (runner.ts:571-600, assertActive). A replacement context belongs to the new session and is not stale. The handler dispatcher reports the panic as the handler's error.
func (c Context) assertActive() {
	if c.replacement != nil || c.ext == nil {
		return
	}
	if message := c.ext.stale.Load(); message != nil {
		panic(errors.New(*message))
	}
}

// Cwd returns the working directory (from the ready message). It panics with the stale message after the session was replaced or reloaded.
func (c Context) Cwd() string {
	c.assertActive()
	if c.replacement != nil {
		return c.replacement.cwd
	}
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	return c.ext.cwd
}

// Mode returns the run mode pi is operating in: "tui", "rpc", "json", or
// "print" (from the ready message). Guard terminal-only UI on "tui".
// Defaults to "print" when the host did not specify one.
func (c Context) Mode() string {
	c.assertActive()
	if c.replacement != nil && c.replacement.mode != "" {
		return c.replacement.mode
	}
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	if c.ext.mode == "" {
		return "print"
	}
	return c.ext.mode
}

// HasUI reports whether the host has bound a UI context. Print and JSON modes have no UI; interactive and RPC modes do.
func (c Context) HasUI() bool {
	c.assertActive()
	if c.replacement != nil {
		return c.replacement.hasUI
	}
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	return c.ext.hasUI
}

// Width returns the terminal width (from the ready message). It panics with the stale message after the session was replaced or reloaded.
func (c Context) Width() int {
	c.assertActive()
	return c.terminalWidth()
}

// terminalWidth is the width the host last reported, without the stale check: the SDK's own renders and pushes read it, and a push from a stale context fails with the host's error, never with a panic on a goroutine of the SDK.
func (c Context) terminalWidth() int {
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	return c.ext.width
}

// Height returns the current terminal height in rows. Updated by height_change
// notifications from the host. Returns 0 if the host has not reported a height.
// It panics with the stale message after the session was replaced or reloaded.
func (c Context) Height() int {
	c.assertActive()
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	return c.ext.height
}

// Model returns the active model's ID: Pi's ctx.model.id, the identity every SDK reports (Python ctx.model and Rust ctx.model() return the
// same ID). It is "" while the Session has no model. The host's state updates keep it current, and a model write (SetModel) is visible to the
// next read.
func (c Context) Model() string {
	c.assertActive()
	if c.replacement != nil {
		id, _ := c.replacementModel()
		return id
	}
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	return c.ext.model
}

// ModelProvider returns the active model's provider ID (e.g. "github-copilot",
// "anthropic"). Returns "" if unknown. Use with Model() to build a
// provider-qualified model string: provider + "/" + model.
func (c Context) ModelProvider() string {
	c.assertActive()
	if c.replacement != nil {
		_, provider := c.replacementModel()
		return provider
	}
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	return c.ext.modelProvider
}

// ModelQualified returns the provider-qualified model string
// ("provider/model"). If the provider is unknown, returns just the model name.
func (c Context) ModelQualified() string {
	c.assertActive()
	if c.replacement != nil {
		id, provider := c.replacementModel()
		if provider != "" {
			return provider + "/" + id
		}
		return id
	}
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	if c.ext.modelProvider != "" {
		return c.ext.modelProvider + "/" + c.ext.model
	}
	return c.ext.model
}

// SessionName returns the session's name, "" while it has none: the replicated value behind Pi's ctx.sessionManager.getSessionName(). The
// host's state updates keep it current, and SetSessionName is visible to the next read. A replacement Session's name comes from the host.
func (c Context) SessionName() string {
	c.assertActive()
	if c.replacement != nil {
		if name, err := c.GetSessionName(); err == nil {
			if name == nil {
				return ""
			}
			return *name
		}
		return c.replacement.sessionName
	}
	c.ext.mu.RLock()
	defer c.ext.mu.RUnlock()
	return c.ext.sessionName
}

// ToolCallID returns the current tool call ID (only valid inside tool handlers).
func (c Context) ToolCallID() string {
	return c.toolCallID
}

// OnUpdate streams a partial result of the running tool, as upstream's
// execute(toolCallId, params, signal, onUpdate) callback does. partial is a
// string or a ToolResult (or any value with its wire shape). The host shows
// updates in order, before the tool's final result.
func (c Context) OnUpdate(partial any) error {
	if err := c.staleError(); err != nil {
		return err
	}
	if c.toolCallID == "" || c.requestID == "" {
		return errors.New("OnUpdate is only available while a tool runs")
	}
	if text, ok := partial.(string); ok {
		partial = ToolResult{Content: text}
	}
	return c.ext.conn.notify("tool_update", map[string]any{"request_id": c.requestID, "result": partial})
}

// ═══════════════════════════════════════════════════════════════════════════════
// Agent control
// ═══════════════════════════════════════════════════════════════════════════════

// IsProjectTrusted reports whether the current project is trusted. Untrusted
// projects have project-scoped settings and hooks disabled. A host or transport failure is returned rather than assumed trusted.
func (c Context) IsProjectTrusted() (bool, error) {
	return hostRequired[bool](c, "isProjectTrusted", nil, "trusted")
}

// IsIdle returns whether the agent is currently idle (not streaming). A host or transport failure is returned rather than assumed idle. After a SendMessage with TriggerTurn the session reads busy until the handler yields: a handler that waits for the run it started (a poll `for !idle { sleep }`) must use [Context.Sleep] or [Context.Yield]; a raw time.Sleep keeps the hold until the handler returns.
func (c Context) IsIdle() (bool, error) {
	return hostRequired[bool](c, "isIdle", nil, "idle")
}

// Abort cancels the current agent operation. The run's signal is aborted when it returns: Signal reads the aborted run.
func (c Context) Abort() {
	result, _ := c.callHost("abort", nil)
	// upstream: agent.ts:340-342 aborts the active run's controller before abort() returns. The host sends the run_signal frame before the call result, and the main loop applies notifies after the read loop routed the result here, so wait for those notifies: the caller's next read of Signal sees the abort.
	if result != nil && c.ext != nil && c.hostConnection() == c.ext.conn {
		c.ext.waitNotifications(result.notifySeq, nil)
	}
}

// HasPendingMessages returns whether there are queued messages waiting.
func (c Context) HasPendingMessages() (bool, error) {
	return hostRequired[bool](c, "hasPendingMessages", nil, "pending")
}

// Shutdown triggers a graceful agent shutdown and exit.
func (c Context) Shutdown() {
	_, _ = c.callHost("shutdown", nil)
}

// Compact triggers compaction. Options are optional.
func (c Context) Compact(opts map[string]any) {
	_, _ = c.callHost("compact", opts)
}

// CompactOptions mirrors upstream CompactOptions.
type CompactOptions struct {
	// CustomInstructions steer the compaction summary.
	CustomInstructions string
	// OnComplete receives upstream's CompactionResult when compaction
	// finishes.
	OnComplete func(result map[string]any)
	// OnError receives the failure when compaction fails.
	OnError func(err error)
}

// CompactWithOptions starts compaction without waiting for it, as upstream
// ctx.compact does. With OnComplete or OnError set, it reports the outcome to
// them from another goroutine once compaction finishes; the call outlives the
// handler that started it.
func (c Context) CompactWithOptions(opts CompactOptions) {
	args := map[string]any{}
	if opts.CustomInstructions != "" {
		args["customInstructions"] = opts.CustomInstructions
	}
	if opts.OnComplete == nil && opts.OnError == nil {
		c.Compact(args)
		return
	}
	if c.ext == nil || c.ext.conn == nil {
		return
	}
	args["awaitCompletion"] = true
	conn := c.ext.conn
	go func() {
		// The callbacks run after their handler returned; a panicking one
		// must not take the extension down with it.
		defer func() {
			if recovered := recover(); recovered != nil {
				diagnosticf("extension: recovered from panic in compact callback: %v\n%s\n", recovered, debug.Stack())
			}
		}()
		result, err := conn.call("compact", args)
		if err := callResultError(result, err); err != nil {
			if opts.OnError != nil {
				opts.OnError(err)
			}
			return
		}
		var compaction map[string]any
		if result != nil && len(result.Result) > 0 {
			if err := json.Unmarshal(result.Result, &compaction); err != nil {
				if opts.OnError != nil {
					opts.OnError(fmt.Errorf("decode compaction result: %w", err))
				}
				return
			}
		}
		if opts.OnComplete != nil {
			opts.OnComplete(compaction)
		}
	}()
}

// ═══════════════════════════════════════════════════════════════════════════════
// Command-only session control
// ═══════════════════════════════════════════════════════════════════════════════

// CancelledResult mirrors upstream's `{ cancelled: boolean }` return type.
type CancelledResult struct {
	Cancelled bool `json:"cancelled"`
}

func decodeCancelledResult(result *callResultMsg) CancelledResult {
	if result == nil || len(result.Result) == 0 {
		return CancelledResult{}
	}
	var r CancelledResult
	_ = json.Unmarshal(result.Result, &r)
	return r
}

// WaitForIdle blocks until the agent finishes streaming. Command-only.
func (c Context) WaitForIdle() error {
	result, err := c.callHost("waitForIdle", nil)
	return callResultError(result, err)
}

// Yield is the point where a handler's code gives control back to the host, standing for Pi's first `await`. Pi's `sendMessage(..., {triggerTurn: true})` keeps IsIdle busy until the sending code yields; a goroutine cannot await, so a handler that waits for the run it started (a poll `for !idle { ctx.Sleep(...) }`) must call Yield or Sleep. A raw time.Sleep keeps the hold until the handler returns. A host or transport failure is returned.
func (c Context) Yield() error {
	result, err := c.callHost("yield", map[string]any{})
	return callResultError(result, err)
}

// Sleep yields (see [Context.Yield]) and then blocks for d. Use it instead of time.Sleep when polling IsIdle for a run the handler started with SendMessage. Like Pi's setTimeout it does not return early when the request is cancelled: select on Done() to stop earlier.
func (c Context) Sleep(d time.Duration) error {
	if err := c.Yield(); err != nil {
		return err
	}
	time.Sleep(d)
	return nil
}

// NewSession starts a new session. opts may hold "parentSession", a "setup" SetupFunc that seeds the new session through its SessionManager before it starts (types.ts:411), and a "withSession" WithSessionFunc.
func (c Context) NewSession(opts map[string]any) (CancelledResult, error) {
	args, setup, err := setupOption(opts)
	if err != nil {
		return CancelledResult{}, err
	}
	if setup == nil {
		return c.callReplacement("newSession", opts)
	}
	handle, entry := c.ext.setups.add(c.ext.name, setup)
	defer c.ext.setups.remove(handle)
	args = maps.Clone(args)
	if args == nil {
		args = map[string]any{}
	}
	args["setup"] = handle
	result, err := c.callReplacement("newSession", args)
	if err != nil {
		if failure := entry.failure(); failure != nil {
			return CancelledResult{}, failure
		}
	}
	return result, err
}

// Fork creates a new branch from an entry. opts may hold "position" and a "withSession" WithSessionFunc.
func (c Context) Fork(entryID string, opts map[string]any) (CancelledResult, error) {
	args := map[string]any{"entryId": entryID}
	maps.Copy(args, opts)
	return c.callReplacement("fork", args)
}

// NavigateTree moves to a different point in the session tree.
func (c Context) NavigateTree(targetID string, opts map[string]any) (CancelledResult, error) {
	args := map[string]any{"targetId": targetID}
	maps.Copy(args, opts)
	result, err := c.callHost("navigateTree", args)
	if err := callResultError(result, err); err != nil {
		return CancelledResult{}, err
	}
	return decodeCancelledResult(result), nil
}

// SwitchSession switches to a different session file. opts may hold a "withSession" WithSessionFunc.
func (c Context) SwitchSession(sessionPath string, opts map[string]any) (CancelledResult, error) {
	args := map[string]any{"sessionPath": sessionPath}
	maps.Copy(args, opts)
	return c.callReplacement("switchSession", args)
}

// Reload reloads extensions, skills, prompts, and themes.
func (c Context) Reload() error {
	result, err := c.callHost("reload", nil)
	// agent-session.ts:3660-3664: the reload invalidates this context before it returns, so its members throw the stale message after it. The host sends the invalidate notify before the call result, and the main loop applies notifies after the read loop routed the result here, so wait for those notifies.
	if result != nil && c.ext != nil && c.hostConnection() == c.ext.conn {
		c.ext.waitNotifications(result.notifySeq, nil)
	}
	return callResultError(result, err)
}

// OnWidthChange subscribes to terminal resizes, receiving the new width after
// Context.Width has been updated.
//
// Upstream Pi installs headers and footers as component factories whose
// render(width) runs every frame, so they follow a resize with no work from the
// extension. Rows sent with [Context.SetFooter] or [Context.SetHeader] are
// painted only at the width they carry, so after a resize they stay hidden until
// the extension sends rows for the new width; this is that trigger.
// [Context.SetFooterRenderer] and [Context.SetHeaderRenderer] follow a resize
// with no handler.
//
// Handlers run on their own goroutine, one at a time in the order the host
// sent the widths, never on the message loop or the goroutine that reads the
// host's replies, so a handler can make a blocking host call such as
// SetFooter. A slow handler delays the later deliveries, not the extension's
// other handlers. A handler that panics is recovered and does not stop the
// others. Context.Width in a handler is that width or a newer one. The
// returned unsubscribe is idempotent; a delivery already queued still reaches
// the handlers that were subscribed when the width arrived.
func (c Context) OnWidthChange(handler WidthChangeHandler) (func(), error) {
	if handler == nil {
		return func() {}, fmt.Errorf("OnWidthChange: handler must not be nil")
	}
	e := c.ext

	e.widthChangeMu.Lock()
	e.widthChangeNextID++
	id := e.widthChangeNextID
	e.widthChangeFuncs = append(e.widthChangeFuncs, widthChangeSub{id: id, handler: handler})
	e.widthChangeMu.Unlock()

	return sync.OnceFunc(func() {
		e.widthChangeMu.Lock()
		e.widthChangeFuncs = slices.DeleteFunc(e.widthChangeFuncs, func(s widthChangeSub) bool {
			return s.id == id
		})
		e.widthChangeMu.Unlock()
	}), nil
}
