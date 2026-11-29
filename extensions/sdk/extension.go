package sdk

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/extensions/sdk/internal/jsloop"
	"github.com/MichaelKinsy/PiG/extensions/sdk/internal/kitwire"
	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
	"github.com/MichaelKinsy/PiG/extensions/sdk/kit"
)

// Schema is a JSON Schema object for tool parameter definitions.
type Schema = map[string]any

// ToolPrepareArgumentsFunc transforms compatibility inputs before schema validation and execution.
type ToolPrepareArgumentsFunc func(params map[string]any) (map[string]any, error)

// ToolFunc is the handler for a tool execution.
// params is the decoded JSON params from the LLM.
// Return any serializable result, or an error.
type ToolFunc func(ctx Context, params map[string]any) (any, error)

// CommandFunc is the handler for a slash command.
type CommandFunc func(ctx Context, args string) error

// EventFunc is the handler for a lifecycle event.
// Return a result value to pass data back to the host (e.g.,
// BeforeAgentStartEventResult with SystemPrompt override).
// Most handlers return (nil, nil) to acknowledge without data.
type EventFunc func(ctx Context, data map[string]any) (any, error)

type ProjectTrustDecision string

const (
	ProjectTrustYes       ProjectTrustDecision = "yes"
	ProjectTrustNo        ProjectTrustDecision = "no"
	ProjectTrustUndecided ProjectTrustDecision = "undecided"
)

type ProjectTrustResult struct {
	Trusted  ProjectTrustDecision `json:"trusted"`
	Remember bool                 `json:"remember,omitempty"`
}

type ProjectTrustFunc func(ctx Context, data map[string]any) (ProjectTrustResult, error)

// ShortcutFunc is the handler for a keyboard shortcut.
type ShortcutFunc func(ctx Context) error

// FlagType is the supported CLI flag type.
type FlagType string

const (
	FlagBoolean FlagType = "boolean"
	FlagString  FlagType = "string"
)

// FlagOptions describes an extension CLI flag.
type FlagOptions struct {
	Description string
	Type        FlagType
	Default     any
}

// ProviderConfig registers or overrides a model provider.
type ProviderConfig map[string]any

// MessageRenderOptions is the renderer request options.
type MessageRenderOptions struct {
	Expanded bool `json:"expanded"`
	// OutputPad is the horizontal padding configured by the outputPad setting.
	OutputPad int `json:"outputPad"`
	// State is the message's renderer state, the Go form of the WeakMap keyed by the message object that a Pi renderer keeps per message: it starts
	// empty, is the same map on every call for one displayed message (the renderer's and its [Extension.MessageViewEvent] handler's), and is dropped
	// when the host stops showing the message. Calls for one message run one at a time. It is a fresh empty map for a call that is not for a
	// displayed message (HTML export). It never crosses the wire.
	State map[string]any `json:"-"`
}

// RendererFunc renders a custom message into terminal lines for the host.
type RendererFunc func(ctx Context, message map[string]any, options MessageRenderOptions, width int) ([]string, error)

// EntryRenderOptions is the entry-renderer request options.
type EntryRenderOptions struct {
	Expanded bool `json:"expanded"`
	// State is the entry's renderer state, as [MessageRenderOptions.State] is the message's.
	State map[string]any `json:"-"`
}

// EntryRendererFunc renders a custom session entry into terminal lines for the host.
type EntryRendererFunc func(ctx Context, entry map[string]any, options EntryRenderOptions, width int) ([]string, error)

// MarkdownTransformContext mirrors Pi's MarkdownTransformContext: the
// message being rendered ("user", "assistant", "assistant-thinking",
// "custom", "summary" or "changelog"), whether it is still streaming, and the width it is
// rendered at.
type MarkdownTransformContext struct {
	MessageType    string `json:"messageType"`
	IsStreaming    bool   `json:"isStreaming"`
	AvailableWidth int    `json:"availableWidth"`
	// MessageID is the persisted session-entry id, empty for a live message or live rendering.
	MessageID string `json:"messageId,omitempty"`
	// Timestamp is the persisted session-entry ISO timestamp, empty for a live message or live rendering.
	Timestamp string `json:"timestamp,omitempty"`
}

// MarkdownTransformerFunc rewrites Markdown for display only, as Pi's
// MarkdownTransformer does. A transformer that panics keeps its input.
type MarkdownTransformerFunc func(markdown string, context MarkdownTransformContext) string

// MarkdownTransformerOptions mirrors Pi's MarkdownTransformerOptions.
type MarkdownTransformerOptions struct {
	// MessageTypes lists the surfaces the transformer runs on, by the MarkdownTransformContext.MessageType they carry:
	// "user", "assistant", "assistant-thinking" (the transcript messages, the default), "custom" (custom messages without a
	// message renderer, and the content of expanded skill blocks), "summary" (expanded branch and compaction summaries)
	// and "changelog" (What's New, /changelog, Extension Updates and the Update Available note). Nil selects the default
	// types; a non-nil empty list runs the transformer nowhere.
	MessageTypes []string
}

// Factory constructs an extension instance for generated standalone or packed
// runners. Factory-style packages should expose a function such as:
//
//	func Extension() *sdk.Extension
//
// Generated runners call that factory, then run the returned extension over a
// host-provided subprocess socket.
type Factory func() *Extension

// Extension is the builder for a subprocess extension. Create with [New],
// register tools/commands/events, then call [Extension.Run].
type Extension struct {
	// eventReplicas holds the payloads of the event streams this connection received (event_stream.go); the loop alone reads it.
	eventReplicas map[string]*eventReplica

	// stale holds the Host's invalidate message; the first one wins (runner.ts:725-727).
	stale atomic.Pointer[string]

	name     string
	tools    []toolDef
	commands []cmdDef
	handlers []handlerDef

	eventMu     sync.Mutex
	eventNextID int
	// loading is the connection the factory's first pi.events call opened before Run (loadingConnection), guarded by eventMu. Run adopts that connection and clears this.
	loading *conn
	// pump answers the host's dispatches on loading until Run takes the connection over; running is set from then until Run ends. Both are guarded by eventMu.
	pump *factoryPump
	// shutdownInFactory is set when the factory's pump read the host's shutdown, which Run acts on once it has registered.
	shutdownInFactory atomic.Bool
	running           bool

	// run is the replicated signal of the run in progress (Context.Signal).
	run runSignal

	providerStreams    map[string]ProviderStreamSimpleFunc
	providerOperations map[string]providerOperations
	toolMu             sync.RWMutex
	toolConn           *conn
	// toolPublishMu orders the registerTool calls to the host with the table changes they publish (lock order: toolPublishMu, then toolMu). toolMu is released before the host call: the host asks the tool's hooks (tool_prepare_loadout, tool_reaches_tools) while it answers the call, and those read the tables under toolMu.
	toolPublishMu sync.Mutex
	// footer is the host's footer data (guarded by mu).
	footer              footerSnapshot
	toolFuncs           map[string]ToolFunc
	toolPrepareFuncs    map[string]ToolPrepareArgumentsFunc
	toolPrepareRawFuncs map[string]ToolPrepareArgumentsRawFunc
	toolPartialFuncs    map[string]ToolPartialArgsFunc
	toolBatches         toolBatchOrders
	// requestStarts keeps the handlers of the requests that run extension code (startsInArrivalOrder) starting in the order the requests arrive: the tool_call requests of a parallel batch (agent-loop.ts:619-647, 820-837) and the event and command requests of concurrent emits (runner.ts:1096-1125).
	requestStarts jsloop.Lane
	// startObserver is set by tests of this package before the extension serves, never while it runs. It is called with the method and id of each request that takes a place, after the earlier places were released and before this one is.
	startObserver func(method, id string)
	// children are the child agent sessions this extension created and has not disposed (child_session.go).
	children           childSessions
	commandFuncs       map[string]CommandFunc
	eventFuncs         map[int]EventFunc
	shortcutFuncs      map[string]ShortcutFunc
	rendererFuncs      map[string]RendererFunc
	entryRendererFuncs map[string]EntryRendererFunc
	// The kit forms of the message and entry renderers (D107); a customType
	// has a line form or a view form.
	messageViewRendererFuncs map[string]MessageViewRendererFunc
	entryViewRendererFuncs   map[string]EntryViewRendererFunc
	flagDefaults             map[string]any
	shortcuts                []shortcutDef
	flags                    []flagDef
	providers                []providerDef
	providerMu               sync.RWMutex
	autocomplete             autocompleteRegistry
	tuiAlt                   tuiAltRegistry
	nativeProviders          map[string]*Provider
	// bashOperations holds the BashOperations objects a user_bash reply named by handle until the host releases them.
	bashOperationsMu        sync.Mutex
	bashOperations          map[string]BashOperations
	bashOperationsSeq       int
	providerObjectCallbacks map[string]func(string, json.RawMessage) (any, error)
	providerUpdates         map[string]func() error
	providerObjectCache     map[string]*Provider
	renderers               []rendererDef
	entryRenderers          []rendererDef
	markdownTransform       MarkdownTransformerFunc
	markdownMessageTypes    []string
	ownsThinkingRuns        bool // guarded by toolMu

	// toolRenderMu guards toolRenderers and toolRenderCards: render requests
	// run on their own goroutines.
	toolRenderMu    sync.Mutex
	toolRenderers   map[string]ToolRenderers
	toolRenderCards map[string]*toolRenderCard
	// renderMu guards renderCards, the renderer state of the displayed messages and entries by the host's key. messageViewEventFuncs and
	// entryViewEventFuncs, the event handlers of their view renderers, are guarded by toolMu with the renderers.
	renderMu              sync.Mutex
	renderCards           map[string]*renderCard
	messageViewEventFuncs map[string]MessageViewEventFunc
	entryViewEventFuncs   map[string]EntryViewEventFunc
	// toolRendererResolvers are the pi.registerToolRenderer resolvers in registration order; resolvedToolRenderers
	// holds the renderers they returned, by the id the host draws them with. Both are guarded by toolRenderMu.
	toolRendererResolvers []ToolRendererResolver
	resolvedToolRenderers map[string]ToolRenderers

	// terminalInputMu guards terminalInputFuncs, which the host consults
	// synchronously while it holds the user's keystroke.
	terminalInputMu     sync.RWMutex
	terminalInputFuncs  []terminalInputSub
	terminalInputNextID uint64

	// widthChangeMu guards widthChangeFuncs, notified after e.width is updated
	// so a handler that reads Context.Width sees the new value.
	widthChangeMu     sync.RWMutex
	widthChangeFuncs  []widthChangeSub
	widthChangeNextID uint64

	// widthMu guards the width deliveries waiting for their worker goroutine. A width handler can block on a host call, so it never runs on the message loop or the read loop (see notifyWidthChange).
	widthMu         sync.Mutex
	widthDeliveries []widthDelivery
	widthRunning    bool
	widthStopped    bool

	// surfaceMu guards surfaces, the footer and header renderers keyed by the
	// host method that installs them, and viewSurfaces, the latest widget,
	// header and footer views (D107).
	surfaceMu    sync.Mutex
	surfaces     map[string]*surfaceRenderer
	viewSurfaces map[string]*viewSurface

	// oauthProviders holds the OAuth closures for providers registered with an
	// "oauth" capability, keyed by provider name for oauth_* dispatch.
	oauthProviders map[string]*OAuthProvider

	// conn is set during Run().
	conn *conn

	// session is the local session mirror, kept in sync by incremental
	// appends from the host. GetBranch() and GetEntries() read from it
	// instead of fetching the entire log over IPC.
	session sessionMirror

	// views is the D614 mount state: what the attached client draws and the intent handler. It carries its own lock, so it
	// stands before mu and the replicated fields mu guards; applyAbilities takes every state snapshot.
	views viewState
	// session info from host (set after ready message).
	mu          sync.RWMutex
	sessionName string
	cwd         string
	mode        string
	hasUI       bool
	// frontend is set while a D91 frontend session draws (D107): views
	// carry frontend-only annotations only then.
	frontend      bool
	width         int
	height        int
	model         string
	modelProvider string
	// identity is the replicated model object and session id behind GetModelInfo and GetSessionID (state_replica.go).
	identity    replicatedIdentity
	sessionFile string
	// uiTheme is the host's theme palette from the state snapshot and
	// theme_change notifies (upstream ctx.ui.theme).
	uiTheme UITheme
	// themeKnown reports that uiTheme holds a palette the host sent, so a later different palette is a change (themeFeed).
	themeKnown bool
	// toolsExpanded is the host's tool-expansion state from the state snapshot; expandedKnown reports that the host sent one (expandedFeed).
	toolsExpanded bool
	expandedKnown bool

	// sourceInfo is the provenance the host stamped on this extension (ExtensionSourceInfo); sourceInfoKnown reports that the host sent one. Guarded by mu.
	sourceInfo           SourceInfo
	sourceInfoKnown      bool
	childSessionDepth    int
	maxChildSessionDepth int

	// loadedMu guards loadedFuncs, the OnLoaded handlers waiting for Run.
	loadedMu    sync.Mutex
	loadedFuncs []func(Context)
	// loadedDone closes when the OnLoaded handlers returned; requests wait for it.
	loadedDone <-chan struct{}

	// themeFeed, expandedFeed and branchFeed deliver a change of the replicated theme, tool-expansion state and Git branch to the handlers of OnThemeChange, OnToolsExpandedChange and FooterData.OnBranchChange.
	themeFeed    stateFeed[UITheme]
	expandedFeed stateFeed[bool]
	branchFeed   stateFeed[struct{}]
	// viewAbilitiesFeed delivers a change of the replicated client abilities (D614) to the OnViewAbilities handlers.
	viewAbilitiesFeed stateFeed[*ViewAbilities]

	requestsMu sync.Mutex
	requests   map[string]requestCancel
	requestWG  sync.WaitGroup
	runCtx     context.Context
	runCancel  context.CancelFunc

	// withSessions holds the withSession callbacks of replacement calls in flight.
	withSessions withSessionRegistry
	// setups holds the setup callbacks of NewSession calls in flight.
	setups setupRegistry
	// graphCallbacks holds the functions passed in options of session graph objects (DefaultResourceLoader's overrides).
	graphCallbacks graphCallbackRegistry

	modelStreamSeq atomic.Uint64
	modelStreamsMu sync.RWMutex
	modelStreams   map[string]*ModelEventStream
	// modelStreamCallbacks holds the provider request callbacks of model streams in flight, by stream id (modelStreamsMu).
	modelStreamCallbacks map[string]*modelStreamCallbacks

	overlaySeq atomic.Uint64
	overlaysMu sync.RWMutex
	overlays   map[string]*remoteOverlay

	editorSeq atomic.Uint64
	editorMu  sync.Mutex
	editor    *editorSession

	// notifyMu guards notifyHandled and notifyChanged, which let a host-call
	// goroutine wait for notifications that preceded the call result.
	notifyMu      sync.Mutex
	notifyHandled uint64
	notifyChanged chan struct{}

	// eventBus holds the pi.events listeners.
	eventBus busRegistry

	// commandCompletions are the commands' getArgumentCompletions.
	commandCompletions map[string]ArgumentCompletionsFunc

	// The registrations of the upstream 0.99.1 API are guarded by toolMu like the tools: the queues hold what a factory registered before Run, and the maps hold the callbacks the host's requests reach.
	mcpServerDecls    []mcpServerDecl
	virtualModelDecls []virtualModelDecl
	// virtualModelUnregistrations are the unregistrations made before Run, in call order.
	virtualModelUnregistrations []virtualModelRef
	virtualModelRoutes          map[virtualModelKey]ModelRouteFunc
	toolLoadoutFuncs            map[string]ToolPrepareLoadoutFunc
	toolReachFuncs              map[string]ToolReachesToolsFunc

	// The host's replicated state of the upstream 0.99.1 API, as raw JSON so each read decodes a copy the caller owns. It is guarded by mu.
	settingsRaw   json.RawMessage
	mcpServersRaw json.RawMessage
	// mcpServersAt is the position of mcpServersRaw in the host's frame order: 2k for the state of the k-th notify frame, 2n+1 for the ready snapshot or the reply of a registration call read after n notify frames. A list from an earlier position never replaces it.
	mcpServersAt uint64

	// executeUpdates holds the OnUpdate callbacks of the executeTool calls in flight, by execute id.
	executeSeq     atomic.Uint64
	executeMu      sync.Mutex
	executeUpdates map[string]func(AgentToolResult)
}

const (
	remoteComponentStopTimeout  = time.Second
	extensionHandlerStopTimeout = 2 * time.Second
	remoteRenderInterval        = 16 * time.Millisecond
)

type remoteOverlay struct {
	mu        sync.Mutex
	component overlayComponent
	// renderWidth maps a terminal width to a lines component's render width; nil renders at the terminal width.
	renderWidth func(int) int
	lastLines   []string
	seq         uint64
	closed      bool
	lastRender  time.Time
	active      atomic.Bool
	invalidate  chan struct{}
	input       chan overlayMessage
	stopCh      chan struct{}
	stopped     chan struct{}
	stopOnce    sync.Once

	// lastCaptures is the capturesViewportInput the last frame carried; a change alone sends a frame.
	lastCaptures bool

	// frontend reports whether a frontend draws; nil reports none.
	frontend func() bool
	// lastView and lastWidth are a view component's last frame, without its
	// image bytes, and the width it went out for.
	lastView  []byte
	lastWidth int
	// viewRefs are the images the last view frame references. refsMu guards
	// it apart from mu, which a running handler holds.
	refsMu   sync.Mutex
	viewRefs []string
	// forceView makes the next view frame go out even when it equals the
	// last one, after the host evicted one of its images.
	forceView atomic.Bool
	// onHandle is ui.custom()'s onHandle option, called once when the host mounted the overlay; handleState is the host's last state of it
	// (guarded by stateMu, apart from mu, which a running handler holds).
	onHandle    OverlayHandleFunc
	ext         *Extension
	stateMu     sync.Mutex
	handleState overlayHandleState
}

// overlayComponent is a [RemoteComponent] or a [ViewComponent].
type overlayComponent interface {
	HandleInput(data string) (RemoteComponentResult, error)
}

// overlayMessage is one entry of an overlay's serial queue: terminal input,
// a ui.view.event when event is set, or a ui.custom.mouse event when mouse
// is set.
type overlayMessage struct {
	data  string
	event *kit.Event
	mouse *MouseEvent
	// opened is the host's ui.custom.opened: the overlay is mounted and this is its state.
	opened *overlayHandleState
	// focus is the host's ui.custom.focus: the component lost (false) or regained (true) TUI focus.
	focus *bool
	// invalidate is the host's ui.custom.invalidate: how many times its TUI was invalidated since the last one it sent.
	invalidate int
}

// RemoteComponentInvalidateHandler is the optional Invalidate method of a [Context.Custom] component: Pi's Component.invalidate().
// The host's TUI invalidates every mounted component after a theme change, a cell-size report or a change of image support (Pi's
// TUI.invalidate, tui.ts:951-954); the component drops what it kept from the state before, and is rendered again. A theme
// change is applied before Invalidate runs, so [Context.UITheme] already answers with the new theme. Invalidate runs on the
// component's own worker, in order with its input, never while Render or HandleInput runs. A component without the method is
// rendered again all the same.
type RemoteComponentInvalidateHandler interface {
	Invalidate()
}

func newRemoteOverlay(component overlayComponent) *remoteOverlay {
	return &remoteOverlay{component: component}
}

func (o *remoteOverlay) start(conn *conn, key string, width func() int) (err error) {
	o.invalidate = make(chan struct{}, 1)
	o.input = make(chan overlayMessage, 64)
	o.stopCh = make(chan struct{})
	o.active.Store(true)
	if invalidator, ok := o.component.(RemoteComponentInvalidator); ok {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("attach focused invalidation: %v", recovered)
				}
			}()
			invalidator.SetInvalidate(o.requestRender)
		}()
		if err != nil {
			o.active.Store(false)
			return err
		}
	}
	o.stopped = make(chan struct{})
	go func() {
		defer close(o.stopped)
		for o.active.Load() {
			select {
			case message := <-o.input:
				if !o.active.Load() {
					return
				}
				o.handleMessage(conn, key, message, width())
			case <-o.invalidate:
				if !o.active.Load() {
					return
				}
				if !o.waitRenderSlot() {
					return
				}
				if err := o.render(conn, key, width()); err != nil {
					o.closeWithError(conn, key, err)
				}
			case <-o.stopCh:
				return
			}
		}
	}()
	return nil
}

func (o *remoteOverlay) waitRenderSlot() bool {
	o.mu.Lock()
	delay := time.Until(o.lastRender.Add(remoteRenderInterval))
	o.mu.Unlock()
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-o.stopCh:
		return false
	}
}

func (o *remoteOverlay) requestRender() {
	if !o.active.Load() {
		return
	}
	select {
	case o.invalidate <- struct{}{}:
	default:
	}
}

// resendIfReferences renders a view component again, bypassing dedup, when
// its last frame references an evicted image.
func (o *remoteOverlay) resendIfReferences(evicted map[string]struct{}) {
	o.refsMu.Lock()
	hit := false
	for _, ref := range o.viewRefs {
		if _, ok := evicted[ref]; ok {
			hit = true
			break
		}
	}
	o.refsMu.Unlock()
	if hit {
		o.forceView.Store(true)
		o.requestRender()
	}
}

// enqueue queues input or a view event behind every message before it.
func (o *remoteOverlay) enqueue(conn *conn, key string, message overlayMessage) {
	if !o.active.Load() {
		return
	}
	select {
	case o.input <- message:
	default:
		o.closeWithError(conn, key, errors.New("focused input queue is full"))
	}
}

func (o *remoteOverlay) stop() bool {
	o.active.Store(false)
	if invalidator, ok := o.component.(RemoteComponentInvalidator); ok {
		func() {
			defer func() {
				if r := recover(); r != nil {
					reportRecoveredPanic("a component's SetInvalidate(nil)", r)
				}
			}()
			invalidator.SetInvalidate(nil)
		}()
	}
	if o.stopped == nil {
		return true
	}
	o.stopOnce.Do(func() { close(o.stopCh) })
	select {
	case <-o.stopped:
		return true
	case <-time.After(remoteComponentStopTimeout):
		return false
	}
}

func (o *remoteOverlay) closeWithError(conn *conn, key string, err error) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.closed = true
	o.active.Store(false)
	o.mu.Unlock()
	_ = conn.notify("ui.custom.close", map[string]any{"key": key, "error": err.Error()})
}

// handleMessage runs HandleInput for input, HandleViewEvent for a view
// event or HandleMouse for a mouse event, and closes or renders as the
// result says. A component without the handler ignores the message.
func (o *remoteOverlay) handleMessage(conn *conn, key string, message overlayMessage, width int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	what := "input"
	switch {
	case message.event != nil:
		what = "view event"
	case message.mouse != nil:
		what = "mouse"
	case message.invalidate > 0:
		what = "invalidate"
	}
	defer func() {
		if recovered := recover(); recovered != nil && !o.closed {
			o.closed = true
			_ = conn.notify("ui.custom.close", map[string]any{"key": key, "error": fmt.Sprintf("focused %s panicked: %v", what, recovered)})
		}
	}()
	if o.closed {
		return
	}
	if message.opened != nil {
		o.applyHandleState(*message.opened)
		if o.onHandle != nil {
			o.onHandle(&OverlayHandle{ext: o.ext, key: key, overlay: o})
		}
		return
	}
	if message.focus != nil {
		o.applyFocus(*message.focus)
		_ = o.renderLocked(conn, key, width)
		return
	}
	if message.invalidate > 0 {
		if handler, ok := o.component.(RemoteComponentInvalidateHandler); ok {
			for range message.invalidate {
				handler.Invalidate()
			}
		}
		_ = o.renderLocked(conn, key, width)
		return
	}
	var result RemoteComponentResult
	var err error
	switch {
	case message.event != nil:
		handler, ok := o.component.(ViewEventHandler)
		if !ok {
			return
		}
		result, err = handler.HandleViewEvent(*message.event)
	case message.mouse != nil:
		handler, ok := o.component.(MouseHandler)
		if !ok {
			return
		}
		result, err = handler.HandleMouse(*message.mouse)
	default:
		result, err = o.component.HandleInput(message.data)
	}
	if err != nil {
		o.closed = true
		_ = conn.notify("ui.custom.close", map[string]any{"key": key, "error": err.Error()})
		return
	}
	if result.Done {
		o.closed = true
		o.active.Store(false)
		if err := conn.notify("ui.custom.close", map[string]any{"key": key, "result": result.Value}); err != nil {
			_ = conn.notify("ui.custom.close", map[string]any{"key": key, "error": "encode focused result: " + err.Error()})
		}
		return
	}
	if message.mouse != nil && (message.mouse.Type == MouseMove || message.mouse.Type == MouseRelease) {
		// Pi's renderer draws again after press, click, drag and wheel only
		// (tui-alt-screen.ts applyMouseDispatchResult).
		return
	}
	_ = o.renderLocked(conn, key, width)
}

func (o *remoteOverlay) render(conn *conn, key string, width int) (err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("focused render panicked: %v", recovered)
		}
	}()
	return o.renderLocked(conn, key, width)
}

func (o *remoteOverlay) renderLocked(conn *conn, key string, width int) error {
	if o.closed {
		return nil
	}
	switch component := o.component.(type) {
	case ViewComponent:
		return o.renderViewLocked(conn, key, width, component)
	case RemoteComponent:
		renderWidth := width
		if o.renderWidth != nil {
			renderWidth = o.renderWidth(width)
		}
		lines := component.Render(renderWidth)
		o.lastRender = time.Now()
		captures := capturesViewportInput(component)
		if slices.Equal(lines, o.lastLines) && captures == o.lastCaptures {
			return nil
		}
		o.lastLines = append(o.lastLines[:0], lines...)
		o.lastCaptures = captures
		o.seq++
		return conn.notify("ui.custom.render", o.frameArgs(map[string]any{"key": key, "lines": lines, "width": width, "seq": o.seq}))
	}
	return nil
}

// renderViewLocked sends a view frame: the view with no lines key, under the
// lines frames' throttle and seq. A frame equal to the last one, without
// image bytes, at the same width is not sent unless it has images the
// connection has not sent or the host evicted one of its images.
func (o *remoteOverlay) renderViewLocked(conn *conn, key string, width int, component ViewComponent) error {
	view := component.View(width)
	o.lastRender = time.Now()
	encoded, err := kitwire.Encode(view, o.frontend != nil && o.frontend())
	if err != nil {
		return err
	}
	force := o.forceView.Swap(false)
	captures := capturesViewportInput(component)
	if !force && o.lastView != nil && width == o.lastWidth && captures == o.lastCaptures && bytes.Equal(encoded.View, o.lastView) && len(conn.images.unsent(encoded.Images)) == 0 {
		return nil
	}
	o.lastView = encoded.View
	o.lastCaptures = captures
	o.lastWidth = width
	refs := make([]string, len(encoded.Images))
	for i, image := range encoded.Images {
		refs[i] = image.Ref
	}
	o.refsMu.Lock()
	o.viewRefs = refs
	o.refsMu.Unlock()
	o.seq++
	return sendView(conn, encoded, func(view json.RawMessage) error {
		return conn.notify("ui.custom.render", o.frameArgs(map[string]any{"key": key, "width": width, "seq": o.seq, "view": view}))
	})
}

// frameArgs marks a frame of a component that takes the mouse, which the
// host then hands mouse events inside its bounds, and of one that captures
// the viewport's input (ViewportInputCapturer), as of when the frame is drawn.
func (o *remoteOverlay) frameArgs(args map[string]any) map[string]any {
	if _, ok := o.component.(MouseHandler); ok {
		args["mouse"] = true
	}
	if capturesViewportInput(o.component) {
		args["capturesViewportInput"] = true
	}
	return args
}

// New creates a new extension with the given name.
// The name must match the identity of the selected Package, Piglet, or exact path.
func New(name string) *Extension {
	return &Extension{
		name:                     name,
		themeFeed:                stateFeed[UITheme]{what: "theme"},
		expandedFeed:             stateFeed[bool]{what: "tools expanded"},
		branchFeed:               stateFeed[struct{}]{what: "footer branch"},
		viewAbilitiesFeed:        stateFeed[*ViewAbilities]{what: "view abilities"},
		toolFuncs:                make(map[string]ToolFunc),
		toolPrepareFuncs:         make(map[string]ToolPrepareArgumentsFunc),
		toolPrepareRawFuncs:      make(map[string]ToolPrepareArgumentsRawFunc),
		toolPartialFuncs:         make(map[string]ToolPartialArgsFunc),
		commandFuncs:             make(map[string]CommandFunc),
		commandCompletions:       make(map[string]ArgumentCompletionsFunc),
		eventFuncs:               make(map[int]EventFunc),
		shortcutFuncs:            make(map[string]ShortcutFunc),
		rendererFuncs:            make(map[string]RendererFunc),
		entryRendererFuncs:       make(map[string]EntryRendererFunc),
		messageViewRendererFuncs: make(map[string]MessageViewRendererFunc),
		entryViewRendererFuncs:   make(map[string]EntryViewRendererFunc),
		flagDefaults:             make(map[string]any),
		requests:                 make(map[string]requestCancel),
		modelStreams:             make(map[string]*ModelEventStream),
		modelStreamCallbacks:     make(map[string]*modelStreamCallbacks),
		overlays:                 make(map[string]*remoteOverlay),
		virtualModelRoutes:       make(map[virtualModelKey]ModelRouteFunc),
		toolLoadoutFuncs:         make(map[string]ToolPrepareLoadoutFunc),
		toolReachFuncs:           make(map[string]ToolReachesToolsFunc),
		executeUpdates:           make(map[string]func(AgentToolResult)),
	}
}

// Name returns the extension's registered name.
func (e *Extension) Name() string { return e.name }

// Tool registers a tool that the LLM can invoke. A nil schema panics before registration; an empty object is valid.
func (e *Extension) Tool(name, description string, schema Schema, handler ToolFunc) {
	e.registerTool(toolDef{Name: name, Description: description, Parameters: schema}, handler, nil, ToolRenderers{})
}

// validateToolSchema rejects invalid programmer input before a declaration can replace a valid tool.
// upstream: packages/coding-agent/src/core/extensions/loader.ts:registerTool
func (e *Extension) validateToolSchema(name string, schema Schema) {
	if schema == nil {
		panic(fmt.Errorf(`Tool "%s" registered by extension "%s" must define an object parameter schema.`, name, e.name))
	}
}

// ToolPromptSnippet sets the registered tool's optional system-prompt summary and refreshes a running Session.
func (e *Extension) ToolPromptSnippet(name, snippet string) {
	e.changeTools(func() []toolDef {
		var updated []toolDef
		for i := range e.tools {
			if e.tools[i].Name == name {
				e.tools[i].PromptSnippet = snippet
				updated = append(updated, e.tools[i])
			}
		}
		return updated
	})
}

// ToolWithPrepareArguments registers a tool with a local pre-validation argument transform. A nil schema panics before registration.
func (e *Extension) ToolWithPrepareArguments(name, description string, schema Schema, prepare ToolPrepareArgumentsFunc, handler ToolFunc) {
	e.registerTool(toolDef{Name: name, Description: description, Parameters: schema}, handler, prepare, ToolRenderers{})
}

// ToolWithGuidelines registers a tool with system prompt guidelines. A nil schema panics before registration.
// Guidelines are bullets injected into the system prompt's Guidelines section
// when this tool is active. Each guideline must name the tool it refers to -
// write "Use my_tool when..." not "Use this tool when...".
// Mirrors upstream pi's promptGuidelines on ToolDefinition.
func (e *Extension) ToolWithGuidelines(name, description string, schema Schema, guidelines []string, handler ToolFunc) {
	e.registerTool(toolDef{Name: name, Description: description, Parameters: schema, PromptGuidelines: guidelines}, handler, nil, ToolRenderers{})
}

// ToolWithSource registers a tool with an explicit source identifier. A nil schema panics before registration.
// Source overrides the default extension-name attribution Piglet tool
// scoping reads, allowing extensions that wrap external tool sources (e.g.
// MCP servers) to provide per-tool provenance. GetAllTools reports it in the
// deprecated ToolInfo.Source; ToolInfo.SourceInfo is the extension's.
// pig additive (D23): ToolWithSource adds per-tool source attribution.
// Example: ext.ToolWithSource("list_models", desc, schema, "mcp:mctl-platform", guidelines, handler)
func (e *Extension) ToolWithSource(name, description string, schema Schema, source string, guidelines []string, handler ToolFunc) {
	e.registerTool(toolDef{Name: name, Description: description, Parameters: schema, PromptGuidelines: guidelines, Source: source}, handler, nil, ToolRenderers{})
}

// ConstrainedSampling is a provider-side constrained sampling request for a tool.
// Type is "json_schema" or "grammar". For json_schema, Strict is "prefer" or
// "require". For grammar, Variants maps a grammar format ("openai_lark",
// "openai_regex") to its definition. Mirrors upstream ConstrainedSamplingConfig.
type ConstrainedSampling struct {
	Type     string            `json:"type"`
	Strict   string            `json:"strict,omitempty"`
	Variants map[string]string `json:"variants,omitempty"`
}

// ToolWithConstrainedSampling registers a tool that requests provider-side constrained sampling. A nil schema panics before registration.
// The host forwards the request to the provider, including grammar and strict-mode settings for OpenAI-compatible providers.
// Pass DisabledConstrainedSampling{} to send Pi's explicit false.
func (e *Extension) ToolWithConstrainedSampling(name, description string, schema Schema, sampling ToolConstrainedSampling, handler ToolFunc) {
	e.registerTool(toolDef{Name: name, Description: description, Parameters: schema, ConstrainedSampling: constrainedSamplingWire(sampling)}, handler, nil, ToolRenderers{})
}

// Command registers a slash command (e.g. /hello).
func (e *Extension) Command(name, description string, handler CommandFunc) {
	e.validateCommand(name, handler != nil)
	decl := cmdDef{Name: name, Description: description}
	e.declare(registerMsg{Commands: []cmdDef{decl}}, func() {
		e.commands = append(e.commands, decl)
		e.commandFuncs[name] = handler
	})
}

// ShortcutOptions configures an extension keyboard shortcut registered via [Extension.ShortcutWithOptions].
type ShortcutOptions struct {
	Description string
	// Action is an optional logical keybinding action ID (e.g. "tasks.toggle")
	// that Piglet defaults and user keybindings.json can rebind.
	Action string
	// Global lets the shortcut fire while non-text modals or D91 frontends hold focus.
	Global bool
}

// Shortcut registers a keyboard shortcut handler (e.g. "ctrl+shift+s").
func (e *Extension) Shortcut(key, description string, handler ShortcutFunc) {
	e.ShortcutWithOptions(key, ShortcutOptions{Description: description}, handler)
}

// ShortcutWithOptions registers a keyboard shortcut handler with optional Action and Global flags.
func (e *Extension) ShortcutWithOptions(key string, options ShortcutOptions, handler ShortcutFunc) {
	decl := shortcutDef{Key: key, Description: options.Description, Action: options.Action, Global: options.Global}
	e.declare(registerMsg{Shortcuts: []shortcutDef{decl}}, func() {
		e.shortcuts = append(e.shortcuts, decl)
		e.shortcutFuncs[key] = handler
	})
}

// Flag registers a CLI flag declaration for the extension.
func (e *Extension) Flag(name string, options FlagOptions) {
	def := flagDef{
		Name:        name,
		Description: options.Description,
		Type:        string(options.Type),
	}
	if options.Default != nil {
		data, _ := json.MarshalJS(options.Default)
		def.Default = data
	}
	e.declare(registerMsg{Flags: []flagDef{def}}, func() {
		e.flags = append(e.flags, def)
		if e.flagDefaults[name] == nil {
			e.flagDefaults[name] = options.Default
		}
	})
}

// RegisterProvider registers or overrides a model provider. When config carries
// an *OAuthProvider under the "oauth" key, its closures are stored for oauth_*
// dispatch and the wire config gets a serializable capability descriptor in
// their place. Before Run registers the extension the call is queued; after
// that it takes effect at once through the host, as Pi's pi.registerProvider
// does once the runner is bound (types.ts:1766-1803, runner.ts:517-523), and a
// registration the host refuses panics like Pi's throwing call.
func (e *Extension) RegisterProvider(name string, config ProviderConfig) {
	e.toolMu.Lock()
	conn := e.toolConn
	if conn != nil {
		e.toolMu.Unlock()
		if err := e.registerProviderNow(nil, conn, name, config); err != nil {
			panic(fmt.Errorf("registerProvider: %w", err))
		}
		return
	}
	defer e.toolMu.Unlock()
	e.providerMu.Lock()
	defer e.providerMu.Unlock()
	// The register payload carries a config JSON cannot encode as null.
	def, _ := e.takeProviderDef(name, config)
	e.providers = append(e.providers, def)
}

// takeProviderDef keeps the callbacks of a provider config in the extension and returns the declaration the host receives: the register payload's entry and the registerProvider call after the factory carry the same one. An invalid callback panics, and a config JSON cannot encode is an error with a nil Config; the caller restores the held callbacks in both cases when it needs them. The caller holds providerMu.
func (e *Extension) takeProviderDef(name string, config ProviderConfig) (providerDef, error) {
	config = maps.Clone(config)
	streaming := false
	if raw, exists := config["streamSimple"]; exists {
		handler, ok := raw.(ProviderStreamSimpleFunc)
		if !ok {
			panic("provider streamSimple has an invalid Go callback signature")
		}
		if e.providerStreams == nil {
			e.providerStreams = make(map[string]ProviderStreamSimpleFunc)
		}
		e.providerStreams[name] = handler
		delete(config, "streamSimple")
		streaming = true
	}
	// A re-registration replaces only the kinds it defines, as registerProvider merges defined values (model-runtime.ts registerProvider) and the host keeps the APIs it wired.
	ops, imageAPIs, classifierAPIs := takeProviderOperations(config)
	if len(imageAPIs)+len(classifierAPIs) > 0 || ops.refresh != nil {
		if e.providerOperations == nil {
			e.providerOperations = make(map[string]providerOperations)
		}
		kept := e.providerOperations[name]
		if len(imageAPIs) > 0 {
			kept.images = ops.images
		}
		if len(classifierAPIs) > 0 {
			kept.classifiers = ops.classifiers
		}
		if ops.refresh != nil {
			kept.refresh = ops.refresh
		}
		e.providerOperations[name] = kept
	}
	if raw, ok := config["oauth"]; ok {
		if provider, ok := raw.(*OAuthProvider); ok && provider != nil {
			e.registerOAuthProvider(name, provider)
			cfg := make(ProviderConfig, len(config))
			maps.Copy(cfg, config)
			cfg["oauth"] = oauthConfigFor(name, provider)
			config = cfg
		}
	}
	data, err := json.MarshalJS(config)
	return providerDef{Name: name, Config: data, StreamSimple: streaming, ImageAPIs: imageAPIs, ClassifierAPIs: classifierAPIs, RefreshModels: ops.refresh != nil}, err
}

// heldCallbacks are the callbacks an extension holds for one provider name.
type heldCallbacks struct {
	stream     ProviderStreamSimpleFunc
	operations providerOperations
	hasOps     bool
	oauth      *OAuthProvider
}

// heldProviderCallbacks returns what the extension holds for a provider. The caller holds providerMu.
func (e *Extension) heldProviderCallbacks(name string) heldCallbacks {
	kept := heldCallbacks{stream: e.providerStreams[name], oauth: e.oauthProviders[name]}
	kept.operations, kept.hasOps = e.providerOperations[name]
	return kept
}

// restoreHeldProviderCallbacks makes the extension hold exactly kept for a provider, deleting what kept lacks. The caller holds providerMu.
func (e *Extension) restoreHeldProviderCallbacks(name string, kept heldCallbacks) {
	if kept.stream != nil {
		e.providerStreams[name] = kept.stream
	} else {
		delete(e.providerStreams, name)
	}
	if kept.hasOps {
		e.providerOperations[name] = kept.operations
	} else {
		delete(e.providerOperations, name)
	}
	if kept.oauth != nil {
		e.oauthProviders[name] = kept.oauth
	} else {
		delete(e.oauthProviders, name)
	}
}

// UnregisterProvider removes a provider registration. Before Run registers the
// extension it drops the queued registration; after that the host removes the
// provider at once, as Pi's pi.unregisterProvider does (types.ts:1805-1819), and
// a removal the host refuses panics.
func (e *Extension) UnregisterProvider(name string) {
	e.toolMu.Lock()
	conn := e.toolConn
	e.toolMu.Unlock()
	if conn != nil {
		if err := e.unregisterProviderNow(nil, conn, name); err != nil {
			panic(fmt.Errorf("unregisterProvider: %w", err))
		}
		return
	}
	e.dropQueuedProvider(name)
}

// dropQueuedProvider removes a queued registration and the callbacks the extension holds for it.
func (e *Extension) dropQueuedProvider(name string) {
	e.providerMu.Lock()
	defer e.providerMu.Unlock()
	delete(e.providerStreams, name)
	delete(e.providerOperations, name)
	filtered := e.providers[:0]
	for _, provider := range e.providers {
		if provider.Name != name {
			filtered = append(filtered, provider)
		}
	}
	e.providers = filtered
}

// MessageRenderer registers a custom message renderer. It replaces a
// [Extension.MessageViewRenderer] for customType.
func (e *Extension) MessageRenderer(customType string, handler RendererFunc) {
	decl := rendererDef{CustomType: customType}
	e.declare(registerMsg{Renderers: []rendererDef{decl}}, func() {
		e.renderers = append(e.renderers, decl)
		delete(e.messageViewRendererFuncs, customType)
		e.rendererFuncs[customType] = handler
	})
}

// EntryRenderer registers a custom session-entry renderer. It replaces an
// [Extension.EntryViewRenderer] for customType.
func (e *Extension) EntryRenderer(customType string, handler EntryRendererFunc) {
	decl := rendererDef{CustomType: customType}
	e.declare(registerMsg{EntryRenderers: []rendererDef{decl}}, func() {
		e.entryRenderers = append(e.entryRenderers, decl)
		delete(e.entryViewRendererFuncs, customType)
		e.entryRendererFuncs[customType] = handler
	})
}

// declare applies a command, shortcut, flag or renderer registration and, once the extension is registered with the host, publishes it: Pi writes each into the extension's own Map and every runner getter reads it live (loader.ts), so a registration made after load must reach the host. It panics when the host refuses it, as registerTool does. A registration before Run waits in the register message.
func (e *Extension) declare(late registerMsg, apply func()) {
	e.toolMu.Lock()
	defer e.toolMu.Unlock()
	apply()
	if e.toolConn == nil {
		return
	}
	result, err := e.toolConn.call("registerDeclaration", late)
	if err != nil {
		panic(fmt.Errorf("registerDeclaration: %w", err))
	}
	if result != nil && result.Error != nil {
		panic(fmt.Errorf("registerDeclaration: %s", result.Error.Message))
	}
}

// MarkdownTransformer registers the extension's display-only Markdown
// transform (Pi's pi.registerMarkdownTransformer). The host applies it to
// user, assistant and thinking Markdown in the interactive transcript, after
// its own transformers, or to the surfaces options.MessageTypes lists; a
// later registration replaces an earlier one.
func (e *Extension) MarkdownTransformer(transformer MarkdownTransformerFunc, options ...MarkdownTransformerOptions) {
	e.markdownTransform = transformer
	e.markdownMessageTypes = nil
	if len(options) > 0 && options[0].MessageTypes != nil {
		e.markdownMessageTypes = slices.Clone(options[0].MessageTypes)
	}
}

// markdownMessageTypeList is the surface list the register frame carries: the types of the registration, or Pi's defaults. Nil without a transformer.
func (e *Extension) markdownMessageTypeList() *[]string {
	if e.markdownTransform == nil {
		return nil
	}
	types := e.markdownMessageTypes
	if types == nil {
		types = []string{"user", "assistant", "assistant-thinking"}
	}
	return &types
}

// OwnThinkingRuns declares that this extension owns the thinking runs of
// assistant messages (PiG-only), so a hidden or zero-row thinking run leaves
// no blank spacer rows. Before Run registers the extension the value is only
// recorded and the last call wins; the register payload carries it when true.
// Once the extension runs the call goes to the host at once.
// pig additive (D214)
func (e *Extension) OwnThinkingRuns(enabled bool) {
	e.toolMu.Lock()
	e.ownsThinkingRuns = enabled
	conn := e.toolConn
	e.toolMu.Unlock()
	if conn != nil {
		result, err := e.hostCallFor(nil, conn, "ownThinkingRuns", map[string]bool{"enabled": enabled})
		if err = callResultError(result, err); err != nil {
			panic(fmt.Errorf("ownThinkingRuns: %w", err))
		}
	}
}

// OnSessionStart registers a handler for the session_start event.
func (e *Extension) OnSessionStart(handler EventFunc) func() {
	return e.OnEvent("session_start", handler)
}

// OnSessionShutdown registers a handler for the session_shutdown event.
func (e *Extension) OnSessionShutdown(handler EventFunc) func() {
	return e.OnEvent("session_shutdown", handler)
}

// OnToolResult registers a handler for the tool_result event.
func (e *Extension) OnToolResult(handler EventFunc) func() {
	return e.OnEvent("tool_result", handler)
}

// OnProjectTrust registers the pre-runtime project_trust handler. Completion,
// cancellation, and errors are awaited by the host.
func (e *Extension) OnProjectTrust(handler ProjectTrustFunc) func() {
	return e.OnEvent("project_trust", func(ctx Context, data map[string]any) (any, error) {
		return handler(ctx, data)
	})
}

// OnEvent registers a handler and returns an idempotent unsubscribe function.
func (e *Extension) OnEvent(eventName string, handler EventFunc) func() {
	e.eventMu.Lock()
	e.eventNextID++
	handlerID := e.eventNextID
	e.handlers = append(e.handlers, handlerDef{Event: eventName, HandlerID: handlerID})
	e.eventFuncs[handlerID] = handler
	conn := e.conn
	e.eventMu.Unlock()

	if conn != nil {
		// Upstream's pi.on throws when the runtime refuses it; this API has no
		// error result, so report the refusal where the host shows extension
		// output instead of dropping it.
		if result, err := conn.call("event.subscribe", map[string]any{"event": eventName, "handlerId": handlerID}); err != nil || (result != nil && result.Error != nil) {
			reportHostCallFailure("event.subscribe", err, result)
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			e.eventMu.Lock()
			conn := e.conn
			if conn == nil {
				for i, declaration := range e.handlers {
					if declaration.HandlerID == handlerID {
						e.handlers = append(e.handlers[:i:i], e.handlers[i+1:]...)
						break
					}
				}
				delete(e.eventFuncs, handlerID)
			}
			e.eventMu.Unlock()
			if conn != nil {
				if result, err := conn.call("event.unsubscribe", map[string]any{"event": eventName, "handlerId": handlerID}); err != nil || (result != nil && result.Error != nil) {
					reportHostCallFailure("event.unsubscribe", err, result)
				}
			}
		})
	}
}

// Run connects to the host, registers, and processes messages until shutdown.
// This blocks until the host sends a shutdown message or the connection closes.
// The socket path comes from the PIG_EXT_SOCKET environment variable.
func (e *Extension) Run() error {
	sockPath := os.Getenv("PIG_EXT_SOCKET")
	if sockPath == "" {
		return fmt.Errorf("PIG_EXT_SOCKET not set: extension must be launched by pig")
	}
	return e.RunWithSocket(sockPath)
}

// RunWithSocket connects to the host at the given socket path. Use this for
// testing extensions without the PIG_EXT_SOCKET environment variable.
func (e *Extension) RunWithSocket(sockPath string) error {
	// The extension author or Pig host selects this local Unix socket; no network URL is resolved.
	if started := takeHelperConn(sockPath); started != nil {
		return e.runWithConn(started.nc, started, sockPath)
	}
	//nolint:gosec // G704 models arbitrary network input, not a required local IPC endpoint.
	nc, err := net.Dial("unix", sockPath)
	if err != nil {
		return fmt.Errorf("connect to host: %w", err)
	}
	return e.runWithConn(nc, nil, sockPath)
}

// RunWithConn serves the extension over an already-connected net.Conn, with no
// subprocess or socket. A fused Piglet Binary uses this to run the extension
// inside the host process over an in-memory pipe. The connection is closed when the serve
// loop ends. Mirrors RunWithSocket's handshake and main loop.
func (e *Extension) RunWithConn(nc net.Conn) error { return e.runWithConn(nc, nil, "") }

// runWithConn is RunWithConn over started, the connection a helper called before Run dialled and already reads, or over a new one when started is nil.
// sockPath is the socket nc was dialled on, empty for a connection that has none.
func (e *Extension) runWithConn(nc net.Conn, started *conn, sockPath string) error {
	defer func() { _ = nc.Close() }()

	e.stopFactoryPump()
	e.eventMu.Lock()
	// One Extension serves one connection at a time: its connection, run context, tool lock and event bus are the running serve's, so a second serve would corrupt the first and hang its host's load.
	if e.running {
		e.eventMu.Unlock()
		return errExtensionAlreadyServing
	}
	e.runCtx, e.runCancel = context.WithCancel(context.Background())
	defer e.runCancel()
	if started != nil {
		e.conn = started
	} else {
		e.conn = newConn(nc)
	}
	conn := e.conn
	e.loading = nil
	e.running = true
	e.eventMu.Unlock()
	if started == nil {
		conn.start()
	}
	adoptHelperConn(conn, sockPath, e)
	defer releaseHelperConn(conn)
	defer e.resetEventBus()
	// A node factory's pi.events.on runs before its runtime registers; a native listener subscribed before Run does the same.
	if err := e.registerPendingListeners(conn); err != nil {
		return err
	}

	e.toolMu.Lock()
	defer func() {
		if e.toolConn == nil {
			e.toolMu.Unlock()
		}
	}()
	// Send register message.
	if err := conn.send(envelope{
		Type: msgRegister,
		Register: &registerMsg{
			Name:                    e.name,
			Tools:                   e.tools,
			Commands:                e.commands,
			Shortcuts:               e.shortcuts,
			Handlers:                e.handlers,
			Flags:                   e.flags,
			Providers:               e.providers,
			Renderers:               e.renderers,
			EntryRenderers:          e.entryRenderers,
			MarkdownTransformer:     e.markdownTransform != nil,
			MarkdownMessageTypes:    e.markdownMessageTypeList(),
			OwnsThinkingRuns:        e.ownsThinkingRuns,
			ToolRenderers:           e.toolRendererCount(),
			McpServers:              e.mcpServerDecls,
			VirtualModels:           e.virtualModelDecls,
			UnregisterVirtualModels: e.virtualModelUnregistrations,
		},
	}); err != nil {
		return fmt.Errorf("send register: %w", err)
	}

	// A shutdown the factory's pump read ends the run now, after the register frame, as one read below does.
	if e.shutdownInFactory.Swap(false) {
		return e.stopRequests()
	}
	// Wait for ready. A listener the Host dispatches to while the extension loads is served here, as a node runtime serves it during its factory.
	var env envelope
	for {
		var ok bool
		env, ok = <-conn.incoming
		if !ok {
			return fmt.Errorf("connection closed before ready")
		}
		if env.Type == msgRequest && env.Request != nil && env.Request.Method == methodEventsDispatch {
			ctx, finish := e.armRequest(env.ID)
			// env is the loop's: the next receive overwrites it while the handler runs.
			dispatch := env
			e.requestWG.Go(func() {
				defer finish()
				e.handleArmedRequest(dispatch.ID, dispatch.Request, ctx)
			})
			continue
		}
		// A notify the Host sent before ready is applied and counted as one the loop reads is: the release of a listener a load-time dispatch unsubscribed, which follows its dispatch, or a state pushed to a connection that had not registered.
		if env.Type == msgNotify {
			e.applyQueuedNotify(env)
			continue
		}
		break
	}
	// A shutdown before ready ends the run as one after ready does: no error, because Pi's session shutdown never fails an extension (runner.ts emitSessionShutdownEvent) and the Node runtime returns. The register frame is already sent, and the listener dispatches read before the shutdown have been started and are answered by stopRequests.
	if env.Type == msgShutdown {
		return e.stopRequests()
	}
	if env.Type != msgReady || env.Ready == nil {
		return fmt.Errorf("expected ready message, got %s", env.Type)
	}
	e.mu.Lock()
	e.cwd = env.Ready.Cwd
	e.mode = env.Ready.Mode
	e.width = env.Ready.Width
	e.height = env.Ready.Height
	if env.Ready.SourceInfo != nil {
		e.sourceInfo, e.sourceInfoKnown = *env.Ready.SourceInfo, true
	}
	e.childSessionDepth = env.Ready.ChildSessionDepth
	e.maxChildSessionDepth = env.Ready.MaxChildSessionDepth
	e.mu.Unlock()

	// Process the initial State snapshot embedded in the Ready message.
	// This carries the same model map (including provider) that
	// state_update notifies deliver later, ensuring ModelProvider() and
	// ModelQualified() are populated before session_start fires.
	// Wrap in {"state": ...} to match the state_update notify format.
	if len(env.Ready.State) > 0 {
		wrapped := []byte(`{"state":`)
		wrapped = append(wrapped, env.Ready.State...)
		wrapped = append(wrapped, '}')
		// The snapshot is newer than every frame read before it, so it takes the position after the last of them.
		e.notifyMu.Lock()
		at := 2*e.notifyHandled + 1
		e.notifyMu.Unlock()
		e.handleNotifyAt(envelope{
			Notify: &notifyMsg{
				Method: "state_update",
				Args:   wrapped,
			},
		}, at)
	}

	e.toolConn = conn
	e.toolMu.Unlock()

	// The factory's emits and the OnLoaded handlers run before the loop serves a request.
	e.loadedDone = e.startLoaded()

	// Main message loop.
	return e.loop()
}

func (e *Extension) loop() error {
	for env := range e.conn.incoming {
		switch env.Type {
		case msgRequest:
			if env.Request != nil && env.Request.Stream != nil {
				e.applyEventStream(env.Request)
			}
			ctx, scope := e.armRequestScope(env.ID)
			if env.Request != nil && env.Request.SignalAborted {
				// The event's signal is aborted before its handler starts, as a signal-only cancel queued ahead of the request would leave it: the handler's first line sees the abort (runner.ts emit awaits a handler dispatched after the signal aborted), and its host calls run.
				scope.signal.fire(cancelReason(context.Canceled.Error()))
			}
			if env.Request != nil && env.Request.Method == "tool_call" {
				ctx.start = e.toolBatches.reserve(env.Request.Batch)
			}
			if startsInArrivalOrder(env.Request) {
				ctx.place = e.requestStarts.ReserveInto(&scope.place)
			}
			e.requestWG.Go(func() {
				defer scope.end()
				defer ctx.start.release()
				defer ctx.place.Pass()
				// A loop that was not started by Run (a test serving requests on its own connection) has no loaded gate.
				if e.loadedDone != nil && (env.Request == nil || env.Request.Method != methodEventsDispatch) {
					<-e.loadedDone
				}
				e.handleArmedRequest(env.ID, env.Request, ctx)
			})
		case msgCancel:
			e.cancelRequest(env)
		case msgNotify:
			e.applyQueuedNotify(env)
		case msgShutdown:
			return e.stopRequests()
		}
	}
	return e.stopRequests()
}

// startsInArrivalOrder reports whether a request runs extension code whose start Pi orders by call order: a tool_call, an event or a command. Pi runs the handlers of concurrent emits and of a `Promise.all` batch on one thread, so the one that was asked first starts first (runner.ts:1096-1125, agent-loop.ts:619-647). Other requests (renders, provider streams, completions) hold no place, so a long one never holds a handler back.
func startsInArrivalOrder(req *requestMsg) bool {
	if req == nil {
		return false
	}
	switch req.Method {
	case "tool_call", "event", "command":
		return true
	}
	return false
}

// passStart waits until the handler of every earlier request was invoked or its request ended without one, then lets startObserver see that this request's handler is next and hands the place on. The order it keeps is the order of invocation: what a handler runs first is up to the scheduler.
// pig divergence (D658): the place is handed on before the handler's first statement runs, so a descheduled thread can be overtaken; Pi runs a handler to its first await in invocation order.
func (e *Extension) passStart(id, method string, place *jsloop.Place) {
	place.Wait()
	if e.startObserver != nil {
		e.startObserver(method, id)
	}
	place.Release()
}

func (e *Extension) stopRequests() error {
	e.stopWidthDeliveries()
	e.themeFeed.stop()
	e.expandedFeed.stop()
	e.branchFeed.stop()
	e.viewAbilitiesFeed.stop()
	// The sessions end with the connection, as the host disposes them: no listener runs after it.
	e.children.closeAll()
	if e.runCancel != nil {
		e.runCancel()
	}
	e.cancelAllRequests()
	if e.conn != nil {
		e.conn.stopCalls()
	}
	done := make(chan struct{})
	go func() {
		e.requestWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		e.autocomplete.mu.Lock()
		e.autocomplete.factories = nil
		e.autocomplete.providers = nil
		e.autocomplete.invoked = nil
		e.autocomplete.mu.Unlock()
		return nil
	case <-time.After(extensionHandlerStopTimeout):
		return errors.New("extension handlers did not stop before the shutdown deadline")
	}
}

// requestScope is one request's lifetime: how to end it and, for a request that starts in arrival order, its place in requestStarts, held here so the place costs no allocation of its own.
type requestScope struct {
	e      *Extension
	id     string
	cancel context.CancelCauseFunc
	// signal is the request's signal (Context.Done and Err), which a signal-only cancel aborts without ending the request the host calls wait on. It is held here, and its context made when the handler first uses it, so a request that never asks for it costs no allocation for it.
	signal requestSignal
	place  jsloop.Place
}

// requestCancel is what a cancel frame of an active request reaches: the request, and the signal its handler holds.
type requestCancel struct {
	request context.CancelCauseFunc
	signal  *requestSignal
}

func (s *requestScope) end() {
	s.e.requestsMu.Lock()
	delete(s.e.requests, s.id)
	s.e.requestsMu.Unlock()
	s.cancel(nil)
}

func (e *Extension) armRequest(id string) (Context, func()) {
	ctx, scope := e.armRequestScope(id)
	return ctx, scope.end
}

// armRequestScope arms a request with two contexts: the request's, which the host calls of its handler wait on, and the signal's, a child of it, which is Context.Done and Err. An ordinary cancel ends the request and with it the signal; a signal-only cancel (a tool_call, and session_before_compact and session_before_tree, whose AbortSignal aborts while the handler goes on, as Pi's in-process host calls never fail with it) ends the signal alone. The signal's context is made when something first asks for it (requestSignal), so a tool_call round trip does not pay five allocations for one it never reads.
func (e *Extension) armRequestScope(id string) (Context, *requestScope) {
	requestRoot := e.runCtx
	if requestRoot == nil {
		requestRoot = context.Background()
	}
	reqCtx, cancel := context.WithCancelCause(requestRoot)
	scope := &requestScope{e: e, id: id, cancel: cancel}
	scope.signal.parent = reqCtx
	parent, queued := e.conn.armParentWithSignal(id, requestRoot, reqCtx, &scope.signal)
	// The cancel frames the read loop read before this arming (queuedCancel) are applied here, as if the loop had taken them first: the handler starts with its signal aborted and, after an ordinary cancel, its request ended.
	if queued.signal {
		scope.signal.fire(queued.signalCause)
	}
	if queued.request {
		cancel(queued.requestCause)
	}
	e.requestsMu.Lock()
	e.requests[id] = requestCancel{request: cancel, signal: &scope.signal}
	e.requestsMu.Unlock()
	return Context{ext: e, requestID: id, parent: parent, ctx: &scope.signal}, scope
}

func (e *Extension) handleRequest(id string, req *requestMsg) {
	ctx, finish := e.armRequest(id)
	defer finish()
	e.handleArmedRequest(id, req, ctx)
}

func (e *Extension) handleArmedRequest(id string, req *requestMsg, ctx Context) {
	_ = e.conn.requestState(id, "started", "")
	if req == nil {
		_ = e.conn.respond(id, nil, fmt.Errorf("nil request"))
		return
	}
	if ctx.parent != nil && (req.Method == "command" || req.Method == requestWithSession) {
		ctx.parent.markCommand()
	}

	// A handler runs on its own goroutine (see loop: `go handleRequest`). Without
	// this guard a single panicking handler would crash the whole extension
	// process, silently killing every capability it provides until the user
	// runs /reload. Recover, fail just this request, and keep serving. This
	// mirrors upstream's per-request error isolation (a thrown handler error in
	// the TS runtime rejects one call, it does not tear down the runtime).
	var boundaryData map[string]any
	// boundaryEdits are the messages a turn_end handler edited in place, each at its position (event_edits_reply.go); nil for the other boundary.
	var boundaryEdits func() []any
	// order is the member order of the objects of an event as the host sent them; the objects a handler hands back are written in it.
	var order *json.ObjectOrder
	var promptOptions map[string]any
	var toolCall *toolCallInput
	// editReply is the reply of a before_provider_request, before_provider_headers or message_end handler for the result it returned: the host cannot share the objects the handler edits in place, so the reply carries what the handler left of them (provider_hook.go, message_end_reply.go).
	var editReply func(result any) any
	// contextSnapshot is the list a context handler was handed, whose messages it may have edited before it failed: Pi keeps an edit of a message after a throw and loses a change to the list (runner.ts emitContext), so a failed handler's reply carries the snapshot as the handler left it.
	var contextSnapshot []any
	defer func() {
		if r := recover(); r != nil {
			name := req.Tool
			if name == "" {
				name = req.Event
			}
			diagnosticf("extension: recovered from panic in %s %q: %v\n%s\n", req.Method, name, r, debug.Stack())
			var result any
			if boundaryData != nil {
				var edits []any
				if boundaryEdits != nil {
					edits = boundaryEdits()
				}
				result = boundaryReply(boundaryData, nil, edits)
			}
			if toolCall != nil {
				reply := map[string]any{"_pigToolCallResult": nil}
				if edited, ok := toolCall.edit(); ok {
					reply["_pigToolCallInput"] = edited
				}
				if assigned, ok := toolCall.assigned(); ok {
					reply["_pigToolCallEventInput"] = assigned
				}
				result = reply
			}
			if promptOptions != nil {
				result = map[string]any{"_pigPromptSections": promptOptions["sections"], "_pigPromptSelectedTools": promptOptions["selectedTools"], "_pigPromptOptions": promptOptions, "_pigPromptResult": nil}
			}
			if editReply != nil {
				result = editReply(nil)
			}
			if contextSnapshot != nil {
				result = map[string]any{"messages": contextSnapshot, "_pigContextUnchanged": true}
			}
			_ = e.conn.respond(id, handedBack(req.Event, result, order), fmt.Errorf("handler panicked: %v", r))
		}
	}()

	switch req.Method {
	case "autocomplete.sync", "autocomplete.suggest":
		result, err := e.dispatchAutocomplete(ctx, req.Args)
		_ = e.conn.respond(id, result, err)
	case "provider_stream_simple":
		e.dispatchProviderStream(ctx, id, req)
	case "provider_operation":
		result, err := e.dispatchProviderOperation(ctx, req)
		_ = e.conn.respond(id, result, err)
	case requestUserBashExec:
		result, err := e.dispatchUserBashExec(ctx, id, req)
		_ = e.conn.respond(id, result, err)
	case "provider_call", "provider_stream", "provider_sync":
		result, err := e.dispatchProviderObject(ctx, req)
		_ = e.conn.respond(id, result, err)
	case "provider_object_callback", "provider_object_callback_sync":
		result, err := e.dispatchProviderObjectCallback(req)
		_ = e.conn.respond(id, result, err)
	case methodOAuthLogin, methodOAuthRefresh, methodOAuthGetAPIKey, methodOAuthModifyModels,
		methodOAuthCredentialStatus, methodOAuthStoreCredentials, methodOAuthDeleteCredentials:
		e.dispatchOAuth(id, req)

	case "tui.alt.cb":
		result, err := e.dispatchTuiAlt(ctx, req.Args)
		_ = e.conn.respond(id, result, err)

	case "terminal_input":
		e.dispatchTerminalInput(id, req)

	case "virtual_model_route":
		result, err := e.dispatchVirtualModelRoute(ctx, req.Args)
		_ = e.conn.respond(id, result, err)

	case requestExecuteToolUpdate:
		_ = e.conn.respond(id, nil, e.dispatchExecuteToolUpdate(req.Args))

	case requestBuiltinToolCallback:
		result, err := e.dispatchBuiltinToolCallback(req.Args)
		_ = e.conn.respond(id, result, err)

	case requestBuiltinToolExecData:
		_ = e.conn.respond(id, nil, e.dispatchBuiltinExecData(req.Args))

	case "tool_prepare_loadout":
		result, err := e.dispatchPrepareLoadout(req.Tool, req.Args)
		_ = e.conn.respond(id, result, err)

	case "tool_reaches_tools":
		result, err := e.dispatchReachesTools(req.Tool, req.Args)
		_ = e.conn.respond(id, result, err)

	case methodEventsDispatch:
		e.dispatchEventBus(ctx, id, req)

	case "tool_call":
		handler, ok := e.toolHandler(req)
		if !ok {
			_ = e.conn.respond(id, nil, fmt.Errorf("unknown tool: %s", req.Tool))
			return
		}
		ctx.toolCallID = req.ToolCallID
		ctx.toolIndex = req.ToolCallIndex
		ctx.toolInput = &req.Args
		var params map[string]any
		if len(req.Args) > 0 {
			if err := unmarshalFrameMember(req.Args, &params); err != nil {
				_ = e.conn.respond(id, nil, fmt.Errorf("decode tool arguments: %w", err))
				return
			}
		}
		// agent-loop.ts:619-647: the handlers of a batch start in source order.
		e.passStart(id, "tool_call", ctx.place)
		ctx.start.begin()
		result, err := handler(ctx, params)
		// A handler whose dialog was answered before another's responds after it, as Pi's continuations run in the order of the answers.
		ctx.start.respond(func() { _ = e.conn.respond(id, result, err) })

	case "tool_prepare_arguments":
		// agent-loop.ts:707-716: prepareToolCall runs the hook on the model's arguments and validates what it returns, so the host asks for it before tool_call.
		if prepareRaw := e.toolPrepareRaw(req); prepareRaw != nil {
			prepared, err := prepareRaw(req.Args)
			_ = e.conn.respond(id, prepared, err)
			return
		}
		prepare := e.toolPrepare(req)
		if prepare == nil {
			_ = e.conn.respond(id, nil, fmt.Errorf("tool %s has no prepareArguments", req.Tool))
			return
		}
		var params map[string]any
		var order *json.ObjectOrder
		if len(req.Args) > 0 {
			var err error
			params, order, err = unmarshalFrameObject(req.Args)
			if err != nil {
				_ = e.conn.respond(id, nil, fmt.Errorf("decode tool arguments: %w", err))
				return
			}
		}
		prepared, err := prepare(params)
		if err != nil {
			_ = e.conn.respond(id, nil, err)
			return
		}
		if order != nil && prepared != nil {
			_ = e.conn.respond(id, orderedReply{value: prepared, order: order}, nil)
			return
		}
		_ = e.conn.respond(id, prepared, nil)

	case requestWithSession:
		_ = e.conn.respond(id, nil, e.dispatchWithSession(ctx, req.Args))

	case requestSetup:
		_ = e.conn.respond(id, nil, e.dispatchSetup(ctx, req.Args))

	case requestGraphCallback:
		result, err := e.dispatchGraphCallback(req.Args)
		_ = e.conn.respond(id, result, err)

	case "command":
		e.toolMu.RLock()
		handler, ok := e.commandFuncs[req.Tool]
		e.toolMu.RUnlock()
		if !ok {
			_ = e.conn.respond(id, nil, fmt.Errorf("unknown command: %s", req.Tool))
			return
		}
		var args string
		if len(req.Args) > 0 {
			_ = unmarshalFrameMember(req.Args, &args)
		}
		// runner.ts:1096-1125: the handlers of concurrent requests start in arrival order.
		e.passStart(id, "command", ctx.place)
		err := handler(ctx, args)
		_ = e.conn.respond(id, nil, err)

	case "event":
		e.eventMu.Lock()
		handler, ok := e.eventFuncs[req.HandlerID]
		e.eventMu.Unlock()
		if !ok {
			_ = e.conn.respond(id, nil, fmt.Errorf("unknown event handler %d for %s", req.HandlerID, req.Event))
			return
		}
		var data, master map[string]any
		if req.Stream != nil {
			if req.streamErr != nil {
				_ = e.conn.respond(id, nil, req.streamErr)
				return
			}
			data = req.streamData
		} else if len(req.Args) > 0 {
			// pig divergence (D657): a handler gets its own copy of the event payload: the fused decode below clones a master for each handler, the other decode reads the request's own frame. Pi hands every handler of an emit the one event object.
			if e.conn.fused {
				// Fused extensions share one decode of a payload; each handler gets its own copy.
				var release func()
				data, master, order, release = fusedEventArgs.decodeWithMaster(req.Args)
				defer release()
			} else {
				data, order, _ = unmarshalFrameObject(req.Args)
			}
		}
		ctx.req, req.keyOrder = req, order
		if req.Event == "agent_before_settle" || req.Event == "turn_end" {
			boundaryData = data
		}
		if req.Event == "tool_call" {
			var source struct {
				Input json.RawMessage `json:"input"`
			}
			_ = unmarshalFrameMember(req.Args, &source)
			toolCall = newToolCallInput(data, source.Input)
		}
		// sentMember is the member of the event as the host sent it, decoded again: the handler may have edited its copy.
		sentMember := func(member string) any {
			if master == nil {
				if unmarshalFrameMember(req.Args, &master) != nil {
					return nil
				}
			}
			return master[member]
		}
		if req.Event == "turn_end" {
			objects, _ := captureEventObjects(req.Event, data)
			boundaryEdits = func() []any { return objects.edits(req.Event, req.Args) }
		}
		if req.Event == "before_provider_request" || req.Event == "before_provider_headers" {
			member := "payload"
			if req.Event == "before_provider_headers" {
				member = "headers"
			}
			object := data[member]
			editReply = func(result any) any {
				return providerHookReply(req.Event, object, result, func() any { return sentMember(member) })
			}
		}
		// The members of the event as the handler receives them, to find the ones it assigns, reassigns or deletes (event_members_reply.go).
		var members memberSnapshot
		var memberEdits []any
		trackMembers := memberEvent(req.Event)
		if trackMembers {
			members = snapshotMembers(data)
		}
		if req.Event == "message_start" || req.Event == "message_end" || req.Event == "agent_end" {
			objects, _ := captureEventObjects(req.Event, data)
			editReply = func(result any) any {
				return eventEditsReply(result, append(objects.edits(req.Event, req.Args), memberEdits...))
			}
		}
		if req.Event == "tool_result" {
			received := map[string]any{}
			for _, name := range toolResultMembers {
				if value, ok := data[name]; ok {
					received[name] = value
				}
			}
			editReply = func(result any) any { return toolResultReply(data, received, result, sentMember) }
		}
		if req.Event == "before_agent_start" {
			var err error
			promptOptions, err = preparePromptOptions(req.Args, data)
			if err == nil {
				ctx.systemPrompt, err = newSystemPrompt(ctx, promptOptions, data["systemPrompt"])
			}
			if err != nil {
				_ = e.conn.respond(id, nil, err)
				return
			}
			data["systemPrompt"] = ctx.systemPrompt
		}
		snapshot := snapshotContextMessages(req.Event, data)
		if req.Event == "context" {
			contextSnapshot = snapshot
		}
		// The member order of the objects of the event came with the decode, so no object has to be captured before the handler runs.
		// runner.ts:1096-1125: the handlers of concurrent emits start in arrival order.
		e.passStart(id, "event", ctx.place)
		result, err := handler(ctx, data)
		if trackMembers {
			if memberEdits = members.edits(data); memberEdits != nil && editReply == nil {
				editReply = func(result any) any { return eventEditsReply(result, memberEdits) }
			}
		}
		if req.Event == "user_bash" && err == nil {
			result, err = e.userBashEventResult(result)
		}
		if snapshot != nil && err == nil {
			result = contextEventResult(data, snapshot, result, func() []any {
				if master == nil {
					// The handler may have edited its copy: decode the payload again.
					if unmarshalFrameMember(req.Args, &master) != nil {
						return nil
					}
				}
				messages, _ := master["messages"].([]any)
				return messages
			})
		}
		if contextSnapshot != nil && err != nil {
			result = map[string]any{"messages": contextSnapshot, "_pigContextUnchanged": true}
		}
		if editReply != nil {
			result = editReply(result)
		}
		if req.Event == "before_agent_start" {
			result = map[string]any{"_pigPromptSections": promptOptions["sections"], "_pigPromptSelectedTools": promptOptions["selectedTools"], "_pigPromptOptions": promptOptions, "_pigPromptResult": result}
		}
		// Pi's handler edits event.input in place and the runner reads it back (runner.ts emitToolCall). The host cannot share the map, so the reply carries the input the handler left when it differs from the one it received, with the handler result and error.
		if req.Event == "tool_call" {
			reply := map[string]any{"_pigToolCallResult": result}
			if edited, ok := toolCall.edit(); ok {
				reply["_pigToolCallInput"] = edited
			}
			if assigned, ok := toolCall.assigned(); ok {
				reply["_pigToolCallEventInput"] = assigned
			}
			result = reply
		}
		// pig additive (D19): return boundary mutations separately from the handler result and error.
		if req.Event == "agent_before_settle" || req.Event == "turn_end" {
			if err != nil {
				result = nil
			}
			var edits []any
			if boundaryEdits != nil {
				edits = boundaryEdits()
			}
			result = boundaryReply(data, result, edits)
		}
		_ = e.conn.respond(id, handedBack(req.Event, result, order), err)
		// A Context a handler kept must not hold the event's payload: ObjectKeys reads byte order from here on.
		req.keyMu.Lock()
		req.keyOrder, req.Args = nil, nil
		req.keyMu.Unlock()

	case "ui.view.intent":
		result, err := e.handleViewIntent(ctx, req.Args)
		_ = e.conn.respond(id, result, err)

	case "shortcut":
		e.toolMu.RLock()
		handler, ok := e.shortcutFuncs[req.Tool]
		e.toolMu.RUnlock()
		if !ok {
			_ = e.conn.respond(id, nil, fmt.Errorf("unknown shortcut: %s", req.Tool))
			return
		}
		err := handler(ctx)
		_ = e.conn.respond(id, nil, err)

	case "render_message":
		e.toolMu.RLock()
		handler, ok := e.rendererFuncs[req.Tool]
		viewHandler, viewOK := e.messageViewRendererFuncs[req.Tool]
		e.toolMu.RUnlock()
		if !ok && !viewOK {
			_ = e.conn.respond(id, nil, fmt.Errorf("unknown renderer: %s", req.Tool))
			return
		}
		e.renderTranscript(id, req, "message", func(c *renderCard, subject map[string]any, options renderOptions, width int) (renderOutput, error) {
			messageOptions := MessageRenderOptions{Expanded: options.Expanded, OutputPad: options.OutputPad, State: c.state}
			if viewOK {
				view, err := viewHandler(ctx, subject, messageOptions, width)
				return renderOutput{view: &view}, err
			}
			lines, err := handler(ctx, subject, messageOptions, width)
			return renderOutput{lines: lines}, err
		}, func(c *renderCard, subject map[string]any, options renderOptions, event kit.Event) error {
			e.toolMu.RLock()
			handle := e.messageViewEventFuncs[req.Tool]
			e.toolMu.RUnlock()
			if handle == nil {
				return nil
			}
			return handle(ctx, subject, MessageRenderOptions{Expanded: options.Expanded, OutputPad: options.OutputPad, State: c.state}, event)
		})

	case "render_entry":
		e.toolMu.RLock()
		handler, ok := e.entryRendererFuncs[req.Tool]
		viewHandler, viewOK := e.entryViewRendererFuncs[req.Tool]
		e.toolMu.RUnlock()
		if !ok && !viewOK {
			_ = e.conn.respond(id, nil, fmt.Errorf("unknown entry renderer: %s", req.Tool))
			return
		}
		e.renderTranscript(id, req, "entry", func(c *renderCard, subject map[string]any, options renderOptions, width int) (renderOutput, error) {
			entryOptions := EntryRenderOptions{Expanded: options.Expanded, State: c.state}
			if viewOK {
				view, err := viewHandler(ctx, subject, entryOptions, width)
				return renderOutput{view: &view}, err
			}
			lines, err := handler(ctx, subject, entryOptions, width)
			return renderOutput{lines: lines}, err
		}, func(c *renderCard, subject map[string]any, options renderOptions, event kit.Event) error {
			e.toolMu.RLock()
			handle := e.entryViewEventFuncs[req.Tool]
			e.toolMu.RUnlock()
			if handle == nil {
				return nil
			}
			return handle(ctx, subject, EntryRenderOptions{Expanded: options.Expanded, State: c.state}, event)
		})

	case "markdown_transform":
		_ = e.conn.respond(id, e.transformMarkdown(req.Args), nil)

	case "model_stream_callback":
		result, err := e.modelStreamCallback(ctx.ctx, req.Args)
		_ = e.conn.respond(id, result, err)

	case "command_argument_completions":
		items, err := e.commandArgumentCompletions(req.Tool, req.Args)
		_ = e.conn.respond(id, items, err)

	case "render_tool":
		rendered, err := e.renderTool(ctx, req.Tool, req.Args)
		if rendered.view != nil {
			e.respondView(id, *rendered.view, err)
			return
		}
		_ = e.conn.respond(id, map[string]any{"lines": rendered.lines}, err)

	case "resolve_tool_renderers":
		resolved, err := e.resolveToolRenderers(req.Args)
		_ = e.conn.respond(id, resolved, err)

	default:
		_ = e.conn.respond(id, nil, fmt.Errorf("unknown request method: %s", req.Method))
	}
}

// transformMarkdown answers a markdown_transform request: the transformed
// Markdown, or nil to keep the input when there is no transformer or it
// panicked.
func (e *Extension) transformMarkdown(args json.RawMessage) (result any) {
	if e.markdownTransform == nil {
		return nil
	}
	var payload struct {
		Markdown string                   `json:"markdown"`
		Context  MarkdownTransformContext `json:"context"`
	}
	if err := json.Unmarshal(args, &payload); err != nil {
		return nil
	}
	defer func() {
		// upstream: coding-agent/src/modes/interactive/components/markdown-transform.ts:applyMarkdownTransformers
		if recover() != nil {
			result = nil
		}
	}()
	return e.markdownTransform(payload.Markdown, payload.Context)
}

// reportRecoveredPanic writes a panic that an isolation boundary recovered to
// the extension's log (diagnostic.go).
func reportRecoveredPanic(where string, recovered any) {
	diagnosticf("extension: recovered from panic in %s: %v\n%s\n", where, recovered, debug.Stack())
}

// reportHostCallFailure writes a failed host call the caller cannot return to
// the extension's log (diagnostic.go).
func reportHostCallFailure(method string, err error, result *callResultMsg) {
	if err == nil && result != nil && result.Error != nil {
		err = errors.New(result.Error.Message)
	}
	diagnosticf("pig: host call %s failed: %v\n", method, err)
}

// markNotifyHandled records that the main loop applied one queued notify frame.
func (e *Extension) markNotifyHandled() {
	e.notifyMu.Lock()
	e.notifyHandled++
	if e.notifyChanged != nil {
		close(e.notifyChanged)
		e.notifyChanged = nil
	}
	e.notifyMu.Unlock()
}

// waitNotifications blocks until the main loop has applied the first target
// queued notify frames, until stop closes, or until the connection closes.
func (e *Extension) waitNotifications(target uint64, stop <-chan struct{}) {
	for {
		e.notifyMu.Lock()
		if e.notifyHandled >= target {
			e.notifyMu.Unlock()
			return
		}
		if e.notifyChanged == nil {
			e.notifyChanged = make(chan struct{})
		}
		changed := e.notifyChanged
		e.notifyMu.Unlock()
		select {
		case <-changed:
		case <-stop:
			return
		case <-e.conn.done:
			return
		}
	}
}

// applyQueuedNotify applies one notify frame the read loop queued and counts it as handled. Every reader of the queue calls it for each notify it takes: the main loop, the wait for ready and the factory's pump. A host call's wait counts on both halves (waitNotifications): a frame that is taken and not counted is waited for for ever, and one that is counted and not applied lets the call return on a replica older than its result.
func (e *Extension) applyQueuedNotify(env envelope) {
	e.notifyMu.Lock()
	seq := e.notifyHandled + 1
	e.notifyMu.Unlock()
	e.handleNotifyAt(env, 2*seq)
	e.markNotifyHandled()
}

// handleNotify processes broadcast notifications from the host.
// Currently handles "state_update" to keep cached fields (model, thinking,
// etc.) in sync with the host.
func (e *Extension) handleNotify(env envelope) { e.handleNotifyAt(env, 0) }

// handleNotifyAt is handleNotify for a frame at position at of the host's frame order (mcpServersAt); 0 precedes every frame.
func (e *Extension) handleNotifyAt(env envelope, at uint64) {
	if env.Notify == nil {
		return
	}
	switch env.Notify.Method {
	case notifyChildSessionEvent:
		e.children.deliver(env.Notify.Args)
	case notifyRunSignal:
		e.run.apply(env.Notify.Args)
	case notifyInvalidate:
		var payload struct {
			Message string `json:"message"`
		}
		if unmarshalFrameMember(env.Notify.Args, &payload) == nil && payload.Message != "" {
			e.stale.CompareAndSwap(nil, &payload.Message)
		}
	case notifyEventsRelease:
		e.releaseEventListener(env.Notify.Args)
	case "tool_partial_args":
		var evt ToolPartialArgsEvent
		if err := unmarshalFrameMember(env.Notify.Args, &evt); err != nil {
			return
		}
		if fn := e.toolPartial(evt); fn != nil {
			_ = callbackError("a tool partial-args callback", func() error {
				fn(Context{ext: e}, evt)
				return nil
			})
		}
	case "tool_render_release":
		e.releaseToolRenderCard(env.Notify.Args)
	case notifyRenderRelease:
		e.releaseRenderCard(env.Notify.Args)
	case notifyBashOperationsRelease:
		var release struct {
			Handle string `json:"handle"`
		}
		if unmarshalFrameMember(env.Notify.Args, &release) == nil {
			e.bashOperationsMu.Lock()
			delete(e.bashOperations, release.Handle)
			e.bashOperationsMu.Unlock()
		}
	case "provider_superseded":
		// Another extension registered this provider after this one. Pi keeps one effective registration per provider and merges a later registration's defined values over it (model-runtime.ts:921-940), and this SDK's registration is a snapshot no other process merges, so the host's merged registration keeps calling this extension for every streamSimple, image, classifier and OAuth callback the later registration did not redefine. The extension therefore keeps them; unregisterProvider and teardown release them.
	case "provider_release":
		var release struct {
			Key string `json:"key"`
		}
		if unmarshalFrameMember(env.Notify.Args, &release) == nil {
			e.providerMu.Lock()
			delete(e.nativeProviders, release.Key)
			e.providerMu.Unlock()
		}
	case "autocomplete.release":
		var released struct {
			ID string `json:"id"`
		}
		if unmarshalFrameMember(env.Notify.Args, &released) == nil {
			e.autocomplete.mu.Lock()
			delete(e.autocomplete.providers, released.ID)
			e.autocomplete.mu.Unlock()
		}
	case "model_stream_event":
		var payload struct {
			StreamID string         `json:"streamId"`
			Event    map[string]any `json:"event"`
			Started  bool           `json:"started"`
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil {
			return
		}
		e.modelStreamsMu.RLock()
		stream := e.modelStreams[payload.StreamID]
		e.modelStreamsMu.RUnlock()
		if stream != nil {
			if payload.Started {
				stream.markStarted(nil)
			} else {
				stream.push(payload.Event)
			}
		}
	case "state_update":
		var payload struct {
			State struct {
				HasUI *bool `json:"hasUI"`
				// Frontend is omitted by the host while false, and every
				// state is a full snapshot, so an absent value clears it.
				Frontend bool            `json:"frontend"`
				Model    json.RawMessage `json:"model"`
				Session  json.RawMessage `json:"session"`
				Theme    json.RawMessage `json:"theme"`
				// Keybindings is the host's effective keybinding table and TerminalCapabilities its resolved
				// terminal capabilities; the SDK installs them as pi-tui's global state, as the Node runtime does.
				Keybindings          json.RawMessage `json:"keybindings"`
				TerminalCapabilities json.RawMessage `json:"terminalCapabilities"`
				// ToolsExpanded is always sent by the host; a state without it (a test host) changes nothing.
				ToolsExpanded *bool           `json:"toolsExpanded"`
				Settings      json.RawMessage `json:"settings"`
				McpServers    json.RawMessage `json:"mcpServers"`
				FooterData    *footerDataWire `json:"footerData"`
				// UIAbilities (D614) is absent while no client is attached; every state is a full snapshot, so absent clears it.
				UIAbilities json.RawMessage `json:"uiAbilities"`
			} `json:"state"`
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil {
			return
		}
		// Session replication: apply incremental entries before any handler
		// runs, so GetBranch()/GetEntries() are current and local.
		var sessionState struct {
			SessionID   string `json:"sessionId"`
			SessionName string `json:"sessionName"`
			SessionFile string `json:"sessionFile"`
		}
		if len(payload.State.Session) > 0 {
			_ = json.Unmarshal(payload.State.Session, &sessionState)
		}
		e.session.applySessionUpdate(payload.State.Session)

		e.mu.Lock()
		if payload.State.HasUI != nil {
			e.hasUI = *payload.State.HasUI
		}
		e.frontend = payload.State.Frontend
		if changed, abilities := e.views.applyAbilities(payload.State.UIAbilities); changed {
			e.viewAbilitiesFeed.publish(e, abilities)
		}
		if sessionState.SessionFile != "" {
			e.sessionFile = sessionState.SessionFile
		}
		// Every session snapshot carries the name; the empty string is the host's carrier for a session with no name, so it clears the replica.
		if len(payload.State.Session) > 0 {
			e.sessionName = sessionState.SessionName
			// The host omits the id only when it is empty, so a snapshot's Session always replaces the replicated id.
			e.identity = e.identity.withSession(sessionState.SessionID, sessionState.SessionName, sessionState.SessionFile)
		}
		if theme, ok := decodeUITheme(payload.State.Theme); ok {
			e.setUITheme(theme)
			setHostTheme(theme, payload.State.Theme)
		}
		if payload.State.ToolsExpanded != nil {
			e.setToolsExpanded(*payload.State.ToolsExpanded)
		}
		applyHostTuiState(payload.State.Keybindings, payload.State.TerminalCapabilities)
		e.applyReplicatedState(payload.State.Settings, payload.State.McpServers, at)
		footerChanged, branchChanged := e.applyFooterData(payload.State.FooterData)
		defer func() {
			e.mu.Unlock()
			if footerChanged {
				e.notifyFooterData(branchChanged)
			}
		}()
		// An absent model key leaves the replica, an explicit null clears it (the Session has no model), and an object replaces it.
		if len(payload.State.Model) > 0 {
			var changed bool
			if e.identity, changed = e.identity.withModel(payload.State.Model); changed {
				var model map[string]any
				if json.Unmarshal(payload.State.Model, &model) == nil {
					e.model, e.modelProvider = modelIdentity(model)
				}
			}
		}
	case "theme_change":
		// A palette sent as a JSON string is parsed, and one that is not an
		// object resets to an empty palette, as the Node runtime does.
		args := env.Notify.Args
		var encoded string
		if json.Unmarshal(args, &encoded) == nil {
			args = json.RawMessage(encoded)
		}
		theme, ok := decodeUITheme(args)
		if !ok {
			theme, _ = decodeUITheme(json.RawMessage(`{}`))
		}
		e.mu.Lock()
		e.setUITheme(theme)
		setHostTheme(theme, args)
		e.mu.Unlock()
	case "width_change":
		var payload struct {
			Width int `json:"width"`
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil {
			return
		}
		if payload.Width > 0 {
			e.mu.Lock()
			e.width = payload.Width
			e.mu.Unlock()
			e.notifyWidthChange(payload.Width)
			e.refreshSurfaces()
			e.refreshEditor()
			e.overlaysMu.RLock()
			overlays := make(map[string]*remoteOverlay, len(e.overlays))
			maps.Copy(overlays, e.overlays)
			e.overlaysMu.RUnlock()
			for _, overlay := range overlays {
				overlay.requestRender()
			}
		}
	case "height_change":
		var payload struct {
			Height int `json:"height"`
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil {
			return
		}
		if payload.Height > 0 {
			e.mu.Lock()
			e.height = payload.Height
			e.mu.Unlock()
		}
	case "ui.editor.input", "ui.editor.mouse", "ui.editor.setText", "ui.editor.insertText", "ui.editor.addToHistory", "ui.editor.configure", "ui.editor.invalidate", "ui.editor.closed":
		e.handleEditorNotify(env.Notify.Method, env.Notify.Args)
	case "ui.custom.opened":
		var payload struct {
			Key string `json:"key"`
			overlayHandleState
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil || payload.Key == "" {
			return
		}
		e.overlaysMu.RLock()
		overlay := e.overlays[payload.Key]
		e.overlaysMu.RUnlock()
		if overlay != nil {
			overlay.enqueue(e.conn, payload.Key, overlayMessage{opened: &payload.overlayHandleState})
		}
	case "ui.custom.focus":
		var payload struct {
			Key     string `json:"key"`
			Focused bool   `json:"focused"`
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil || payload.Key == "" {
			return
		}
		e.overlaysMu.RLock()
		overlay := e.overlays[payload.Key]
		e.overlaysMu.RUnlock()
		if overlay != nil {
			overlay.enqueue(e.conn, payload.Key, overlayMessage{focus: &payload.Focused})
		}
	case "ui.custom.invalidate":
		// The theme_change that precedes it on the connection is applied by now; the component's worker runs Invalidate and renders.
		var payload struct {
			Key   string `json:"key"`
			Count int    `json:"count"`
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil || payload.Key == "" || payload.Count < 1 {
			return
		}
		e.overlaysMu.RLock()
		overlay := e.overlays[payload.Key]
		e.overlaysMu.RUnlock()
		if overlay != nil {
			overlay.enqueue(e.conn, payload.Key, overlayMessage{invalidate: payload.Count})
		}
	case "ui.custom.input":
		var payload struct {
			Key   string              `json:"key"`
			Data  string              `json:"data"`
			State *overlayHandleState `json:"state"`
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil || payload.Key == "" {
			return
		}
		e.overlaysMu.RLock()
		overlay := e.overlays[payload.Key]
		e.overlaysMu.RUnlock()
		if overlay != nil {
			if payload.State != nil {
				overlay.applyHandleState(*payload.State)
			}
			overlay.enqueue(e.conn, payload.Key, overlayMessage{data: payload.Data})
		}
	case notifyUICustomMouse:
		var payload struct {
			Key   string     `json:"key"`
			Event MouseEvent `json:"event"`
		}
		if err := unmarshalFrameMember(env.Notify.Args, &payload); err != nil || payload.Key == "" {
			return
		}
		e.overlaysMu.RLock()
		overlay := e.overlays[payload.Key]
		e.overlaysMu.RUnlock()
		if overlay != nil {
			overlay.enqueue(e.conn, payload.Key, overlayMessage{mouse: &payload.Event})
		}
	case notifyUIViewEvent:
		e.viewEvent(env.Notify.Args)
	case notifyUIViewEvicted:
		e.viewImagesEvicted(env.Notify.Args)
	}
}

func (e *Extension) cancelRequest(env envelope) {
	id := env.ID
	if id == "" && env.Cancel != nil {
		id = env.Cancel.RequestID
	}
	if id == "" {
		return
	}
	e.requestsMu.Lock()
	cancel, armed := e.requests[id]
	e.requestsMu.Unlock()
	var cause error
	if env.Cancel != nil && env.Cancel.Reason != "" {
		cause = cancelReason(env.Cancel.Reason)
	}
	if env.Cancel != nil && env.Cancel.SignalOnly {
		// Only the request's signal ended: no host call is cancelled and the request is not marked cancelled, so the handler's calls, pending and later, are answered and its reply is delivered.
		if armed {
			cancel.signal.fire(cause)
		}
		return
	}
	if e.conn != nil {
		e.conn.cancelParentCalls(id)
	}
	if armed {
		cancel.request(cause)
	}
}

func (e *Extension) cancelAllRequests() {
	e.requestsMu.Lock()
	cancels := make([]context.CancelCauseFunc, 0, len(e.requests))
	for _, cancel := range e.requests {
		cancels = append(cancels, cancel.request)
	}
	e.requests = make(map[string]requestCancel)
	e.requestsMu.Unlock()
	for _, cancel := range cancels {
		cancel(nil)
	}
}

// ── Typed parameter helpers ──────────────────────────────────────────────────

// Param extracts a typed parameter from the params map.
// Returns the zero value if the key is missing or the wrong type.
func Param[T any](params map[string]any, key string) T {
	v, ok := params[key]
	if !ok {
		var zero T
		return zero
	}
	typed, ok := v.(T)
	if !ok {
		var zero T
		return zero
	}
	return typed
}

// ToolError is a structured error return from a tool handler.
// When returned from a ToolFunc, the host displays it as a tool error
// with the content visible to the LLM.
type ToolError struct {
	Content string // Error message visible to the LLM
}

func (e *ToolError) Error() string { return e.Content }

// NewToolError creates a structured tool error.
func NewToolError(content string) *ToolError {
	return &ToolError{Content: content}
}

// ToolResult is a structured result from a tool handler with optional
// preview and details. When returned from a ToolFunc:
//   - Content is sent to the LLM as the tool result
//   - Preview (if non-empty) is shown in the TUI when collapsed;
//     Ctrl+O expands to show full Content. Without Preview, the TUI
//     shows a generic tail-of-output preview.
//   - Details is optional structured data for per-tool renderers
//
// For simple string results, returning the string directly from
// ToolFunc is equivalent to ToolResult{Content: s}.
//
// Images follow Content as upstream image blocks, and Terminate mirrors
// upstream's terminate: the agent stops after the current tool batch when every
// result in it sets Terminate.
//
// IsError is upstream's isError: the model sees Content as an error result, like a thrown error, and Details and StructuredContent are kept.
//
// Usage is upstream AgentToolResult.usage: the tool execution's own model
// usage, in upstream's Usage JSON shape (input, output, cacheRead, cacheWrite,
// totalTokens, cost). Nil leaves it unset.
type ToolResult struct {
	Content string
	Images  []ImageContent
	// pig additive (D160): the collapsed-view preview of a tool result.
	Preview string
	Details any
	// StructuredContent is upstream AgentToolResult.structuredContent: the machine-readable result matching the tool's OutputSchema, for programmatic callers. It is not sent to the model. Nil leaves it unset.
	StructuredContent any
	IsError           bool
	Usage             any
	Terminate         bool
}

// ImageContent is an image block in a tool result, mirroring upstream's
// ImageContent.
type ImageContent struct {
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

// MarshalJSON writes the image block with its type, as upstream's ImageContent carries it.
func (c ImageContent) MarshalJSON() ([]byte, error) {
	return json.MarshalJS(struct {
		Type     string `json:"type"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
	}{"image", c.Data, c.MimeType})
}

// MarshalJSON writes the wire tool result. Content stays a string unless the
// result carries images, which need upstream's block array.
func (r ToolResult) MarshalJSON() ([]byte, error) {
	type block struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		Data     string `json:"data,omitempty"`
		MimeType string `json:"mimeType,omitempty"`
	}
	var content any = r.Content
	if len(r.Images) > 0 {
		blocks := make([]block, 0, len(r.Images)+1)
		if r.Content != "" {
			blocks = append(blocks, block{Type: "text", Text: r.Content})
		}
		for _, image := range r.Images {
			blocks = append(blocks, block{Type: "image", Data: image.Data, MimeType: image.MimeType})
		}
		content = blocks
	}
	return json.MarshalJS(struct {
		Content           any    `json:"content"`
		Preview           string `json:"preview,omitempty"`
		Details           any    `json:"details,omitempty"`
		StructuredContent any    `json:"structured_content,omitempty"`
		IsError           bool   `json:"is_error,omitempty"`
		Usage             any    `json:"usage,omitempty"`
		Terminate         bool   `json:"terminate,omitempty"`
	}{content, r.Preview, r.Details, r.StructuredContent, r.IsError, r.Usage, r.Terminate})
}

// widthChangeSub pairs a width handler with the token used to remove it.
type widthChangeSub struct {
	id      uint64
	handler WidthChangeHandler
}

// terminalInputSub pairs a raw-input handler with the token used to remove it.
type terminalInputSub struct {
	id      uint64
	handler TerminalInputHandler
}

// dispatchTerminalInput answers the host's consume question for one input
// chunk. The host is blocked on this reply and upstream's handler is
// synchronous, so handlers run inline and a panicking handler degrades to
// not-consumed rather than capturing the user's keystroke.
func (e *Extension) dispatchTerminalInput(id string, req *requestMsg) {
	var args struct {
		Data string `json:"data"`
	}
	if len(req.Args) > 0 {
		_ = unmarshalFrameMember(req.Args, &args)
	}

	e.terminalInputMu.RLock()
	subs := slices.Clone(e.terminalInputFuncs)
	e.terminalInputMu.RUnlock()

	current := args.Data
	for _, sub := range subs {
		result := runTerminalInputHandler(sub.handler, current)
		if result.Consume {
			_ = e.conn.respond(id, map[string]any{"consume": true}, nil)
			return
		}
		if result.Data != nil {
			current = *result.Data
		}
	}
	verdict := map[string]any{"consume": false}
	if current != args.Data {
		verdict["data"] = current
	}
	_ = e.conn.respond(id, verdict, nil)
}

// runTerminalInputHandler isolates one handler so a panic cannot swallow the
// keystroke or take down the extension; a panic is reported on stderr, which
// the host captures in the extension's log, and yields no verdict.
func runTerminalInputHandler(handler TerminalInputHandler, data string) (result TerminalInputResult) {
	defer func() {
		if r := recover(); r != nil {
			reportRecoveredPanic("a terminal input handler", r)
			result = TerminalInputResult{}
		}
	}()
	return handler(data)
}

func readSessionEntries(path string) []json.RawMessage {
	if path == "" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	var entries []json.RawMessage
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 128*1024*1024)
	for scanner.Scan() {
		raw := bytes.Clone(scanner.Bytes())
		if !json.Valid(raw) {
			return nil
		}
		if len(entries) == 0 {
			var identity struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(raw, &identity) != nil {
				return nil
			}
			if identity.Type == "session" {
				continue
			}
		}
		entries = append(entries, raw)
	}
	if scanner.Err() != nil {
		return nil
	}
	return entries
}

// ensureSessionLog enrolls this extension in session-log replication the first
// time it reads the log, and blocks until the backlog is installed so the
// readers above it stay synchronous.
//
// Extensions start unsubscribed because the host would otherwise replicate the
// whole session into every loaded extension, including the majority that only
// ever ask for a session id or act on events. On a large session that is the
// difference between a few megabytes and hundreds per extension.
func (e *Extension) ensureSessionLog() error {
	e.session.subMu.Lock()
	defer e.session.subMu.Unlock()
	if e.session.subscribed.Load() {
		return e.session.subErr
	}
	// Mark subscribed before the call, not after. The host starts sending the
	// log the moment it registers the subscription, and those pushes must be
	// applied rather than dropped. It also stands regardless of outcome: a host
	// that cannot serve the log will not serve a retry either, and retrying on
	// every read would turn a local read back into an IPC call per event. The
	// failure is kept and returned by every read instead of an empty mirror.
	e.session.subscribed.Store(true)
	if e.conn == nil {
		return nil
	}
	e.session.subErr = e.subscribeSessionLog()
	return e.session.subErr
}

func (e *Extension) subscribeSessionLog() error {
	type sessionPage struct {
		Entries    []json.RawMessage `json:"entries"`
		EntryCount int               `json:"entryCount"`
		HasMore    bool              `json:"hasMore"`
		LeafID     string            `json:"leafId"`
	}
	fetch := func(cursor int, complete bool) (sessionPage, error) {
		var page sessionPage
		result, err := e.conn.call("watchSessionLog", map[string]any{"cursor": cursor, "complete": complete})
		if err := callResultError(result, err); err != nil {
			return page, fmt.Errorf("watchSessionLog: %w", err)
		}
		if result == nil {
			return page, errors.New("watchSessionLog: host returned no result")
		}
		if err := json.Unmarshal(result.Result, &page); err != nil {
			return page, fmt.Errorf("watchSessionLog: %w", err)
		}
		return page, nil
	}

	e.mu.RLock()
	entries := readSessionEntries(e.sessionFile)
	e.mu.RUnlock()
	cursor := len(entries)
	leafID := ""
	for {
		requestedCursor := cursor
		page, err := fetch(cursor, false)
		if err != nil {
			return err
		}
		if page.EntryCount-len(page.Entries) != requestedCursor {
			entries = nil
		}
		entries = append(entries, page.Entries...)
		cursor = page.EntryCount
		leafID = page.LeafID
		if !page.HasMore {
			break
		}
	}
	e.session.seed(entries, cursor, leafID)

	for {
		requestedCursor := cursor
		page, err := fetch(cursor, true)
		if err != nil {
			return err
		}
		if page.EntryCount-len(page.Entries) != requestedCursor {
			entries = nil
		}
		entries = append(entries, page.Entries...)
		cursor = page.EntryCount
		leafID = page.LeafID
		e.session.seed(entries, cursor, leafID)
		if !page.HasMore && len(page.Entries) == 0 {
			return nil
		}
	}
}

// setUITheme replaces the replicated theme and delivers it to the OnThemeChange handlers when it differs from the one before; the caller holds e.mu.
func (e *Extension) setUITheme(theme UITheme) {
	changed := e.themeKnown && !reflect.DeepEqual(e.uiTheme, theme)
	e.uiTheme = theme
	e.themeKnown = true
	if changed {
		e.themeFeed.publish(e, theme)
	}
}

// setToolsExpanded replaces the replicated tool-expansion state and delivers it to the OnToolsExpandedChange handlers when it differs from the one before; the caller holds e.mu.
func (e *Extension) setToolsExpanded(expanded bool) {
	changed := e.expandedKnown && e.toolsExpanded != expanded
	e.toolsExpanded = expanded
	e.expandedKnown = true
	if changed {
		e.expandedFeed.publish(e, expanded)
	}
}

// widthDelivery is one width and the handlers subscribed when it arrived.
type widthDelivery struct {
	width int
	subs  []widthChangeSub
}

// notifyWidthChange queues width handlers to run after e.width is updated, so a handler that calls Context.Width observes that width or a newer one. A handler may block on a host call, whose reply the read loop routes and whose notifies the message loop applies, so handlers run on their own goroutine: one at a time, in the order the host sent the widths. An unsubscribe after this call changes only the next delivery.
func (e *Extension) notifyWidthChange(width int) {
	e.widthChangeMu.RLock()
	subs := slices.Clone(e.widthChangeFuncs)
	e.widthChangeMu.RUnlock()
	if len(subs) == 0 {
		return
	}
	e.widthMu.Lock()
	defer e.widthMu.Unlock()
	if e.widthStopped {
		return
	}
	e.widthDeliveries = append(e.widthDeliveries, widthDelivery{width: width, subs: subs})
	if e.widthRunning {
		return
	}
	e.widthRunning = true
	e.requestWG.Go(e.runWidthDeliveries)
}

// runWidthDeliveries delivers queued widths until none is left.
func (e *Extension) runWidthDeliveries() {
	ctx := Context{ext: e}
	for {
		e.widthMu.Lock()
		if len(e.widthDeliveries) == 0 || e.widthStopped {
			e.widthDeliveries = nil
			e.widthRunning = false
			e.widthMu.Unlock()
			return
		}
		delivery := e.widthDeliveries[0]
		e.widthDeliveries = e.widthDeliveries[1:]
		e.widthMu.Unlock()
		for _, sub := range delivery.subs {
			e.callWidthHandler(ctx, sub.handler, delivery.width)
		}
	}
}

// callWidthHandler isolates one handler's panic, as a handler panic fails one request and not the process.
func (e *Extension) callWidthHandler(ctx Context, handler WidthChangeHandler, width int) {
	defer func() {
		if r := recover(); r != nil {
			diagnosticf("extension: recovered from panic in a width change handler: %v\n%s\n", r, debug.Stack())
		}
	}()
	handler(ctx, width)
}

// stopWidthDeliveries drops the queued widths; the running handler finishes, and stopRequests waits for it.
func (e *Extension) stopWidthDeliveries() {
	e.widthMu.Lock()
	e.widthStopped = true
	e.widthDeliveries = nil
	e.widthMu.Unlock()
}

// toolCallInput is the input a tool_call handler received. The tool runs with that object (agent-loop.ts prepareToolCall passes the same args to beforeToolCall and execute), so an edit counts only when the handler changed its members; assigning another value to event["input"] changes nothing the tool receives, and is the input the next handlers read (runner.ts emitToolCall hands them the one event). source is the input as the host wrote it, which gives the member order an edit keeps.
type toolCallInput struct {
	event  map[string]any
	input  any
	source json.RawMessage
	before []byte
}

func newToolCallInput(event map[string]any, source json.RawMessage) *toolCallInput {
	input := event["input"]
	before, _ := json.MarshalJS(input)
	return &toolCallInput{event: event, input: input, source: source, before: before}
}

// assigned returns the value the handler assigned to event["input"], when it is another object than the one the event carried.
func (t *toolCallInput) assigned() (any, bool) {
	now := t.event["input"]
	nowMap, nowOK := now.(map[string]any)
	wasMap, wasOK := t.input.(map[string]any)
	if nowOK && wasOK {
		return now, reflect.ValueOf(nowMap).Pointer() != reflect.ValueOf(wasMap).Pointer()
	}
	return now, now != nil || t.input != nil
}

// edit returns the input as JSON when the handler left its members different from the ones it received. A retained member keeps the place it had, as an assignment to a JavaScript object leaves it.
func (t *toolCallInput) edit() (any, bool) {
	after, err := json.MarshalJS(t.input)
	if err != nil || bytes.Equal(after, t.before) {
		return nil, false
	}
	ordered, err := marshalInSourceOrder(t.input, t.source)
	if err != nil {
		return t.input, true
	}
	return json.RawMessage(ordered), true
}
