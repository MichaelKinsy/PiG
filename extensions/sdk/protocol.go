package sdk

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
)

// MaxFrameSize is the maximum allowed message size (128 MB). Bounds a single
// length-prefixed frame to guard against unbounded allocation while allowing
// large host responses such as getBranch on a long session (the full branch
// history can run to tens of MB). Must match the host and other-language SDK
// MaxFrameSize constants.
const MaxFrameSize = 128 * 1024 * 1024

// Message types (must match host's protocol.go).
const (
	msgRegister     = "register"
	msgReady        = "ready"
	msgRequest      = "request"
	msgResponse     = "response"
	msgNotify       = "notify"
	msgCancel       = "cancel"
	msgCall         = "call"
	msgCallResult   = "call_result"
	msgWidgetPush   = "widget_push"
	msgShutdown     = "shutdown"
	msgPing         = "ping"
	msgPong         = "pong"
	msgRequestState = "request_state"
)

// envelope is the top-level wire message.
type envelope struct {
	Type         string           `json:"type"`
	ID           string           `json:"id,omitempty"`
	Register     *registerMsg     `json:"register,omitempty"`
	Ready        *readyMsg        `json:"ready,omitempty"`
	Request      *requestMsg      `json:"request,omitempty"`
	Response     *responseMsg     `json:"response,omitempty"`
	Notify       *notifyMsg       `json:"notify,omitempty"`
	Cancel       *cancelMsg       `json:"cancel,omitempty"`
	Call         *callMsg         `json:"call,omitempty"`
	CallResult   *callResultMsg   `json:"call_result,omitempty"`
	WidgetPush   *widgetPushMsg   `json:"widget_push,omitempty"`
	Shutdown     *shutdownMsg     `json:"shutdown,omitempty"`
	Ping         *pingMsg         `json:"ping,omitempty"`
	Pong         *pongMsg         `json:"pong,omitempty"`
	RequestState *requestStateMsg `json:"request_state,omitempty"`
}

type registerMsg struct {
	Name           string        `json:"name"`
	Tools          []toolDef     `json:"tools,omitempty"`
	Commands       []cmdDef      `json:"commands,omitempty"`
	Shortcuts      []shortcutDef `json:"shortcuts,omitempty"`
	Handlers       []handlerDef  `json:"handlers,omitempty"`
	Flags          []flagDef     `json:"flags,omitempty"`
	Providers      []providerDef `json:"providers,omitempty"`
	Renderers      []rendererDef `json:"message_renderers,omitempty"`
	EntryRenderers []rendererDef `json:"entry_renderers,omitempty"`
	// MarkdownTransformer reports a registered Markdown transformer; the host
	// runs it with markdown_transform requests.
	MarkdownTransformer bool `json:"markdown_transformer,omitempty"`
	// MarkdownMessageTypes are the surfaces the transformer runs on, always listed when one is registered (an empty list runs it nowhere).
	MarkdownMessageTypes *[]string `json:"markdown_message_types,omitempty"`
	// OwnsThinkingRuns reports that the extension owns the thinking runs of assistant messages (PiG-only).
	// pig additive (D214)
	OwnsThinkingRuns bool `json:"owns_thinking_runs,omitempty"`
	// ToolRenderers is the number of tool renderer resolvers registered while the factory ran.
	ToolRenderers int `json:"tool_renderers,omitempty"`
	// McpServers and VirtualModels are the registrations made while the factory ran; the host applies them when the extension loads.
	McpServers    []mcpServerDecl    `json:"mcp_servers,omitempty"`
	VirtualModels []virtualModelDecl `json:"virtual_models,omitempty"`
	// UnregisterVirtualModels are the unregistrations made while the factory ran. The host removes them from the runtime-wide queue of models registered before the runner binds, including another extension's (loader.ts:228-232).
	UnregisterVirtualModels []virtualModelRef `json:"unregister_virtual_models,omitempty"`
}

// mcpServerDecl is one MCP server registration: the register payload entry and the registerMcpServer call argument.
type mcpServerDecl struct {
	Name   string          `json:"name"`
	Config McpServerConfig `json:"config"`
}

// virtualModelRef names one virtual model.
type virtualModelRef struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
}

// virtualModelDecl is a virtual model without its route: the register payload entry and the registerVirtualModel call argument.
type virtualModelDecl struct {
	Provider       string   `json:"provider"`
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	ThinkingLevels []string `json:"thinkingLevels,omitempty"`
	ContextWindow  int      `json:"contextWindow,omitempty"`
	MaxTokens      int      `json:"maxTokens,omitempty"`
	Input          []string `json:"input,omitempty"`
}

type toolDef struct {
	Name                string     `json:"name"`
	Label               string     `json:"label,omitempty"` // upstream ToolDefinition.label
	Description         string     `json:"description"`
	Parameters          schemaRoot `json:"parameters"`                     // JSON Schema: must match host's ToolDecl.Parameters; the root is written in the order TSchema.Schema recorded
	ConstrainedSampling any        `json:"constrained_sampling,omitempty"` // false | ConstrainedSampling: provider-side constrained sampling request
	PromptSnippet       string     `json:"prompt_snippet,omitempty"`
	ExecutionMode       string     `json:"execution_mode,omitempty"`
	PromptGuidelines    []string   `json:"prompt_guidelines,omitempty"` // Bullets injected into system prompt Guidelines section when tool is active
	Source              string     `json:"source,omitempty"`            // pig additive (D23): optional per-tool source; defaults to extension name
	RenderShell         string     `json:"render_shell,omitempty"`      // "self" when the renderers draw their own framing
	RendersCall         bool       `json:"renders_call,omitempty"`      // the tool has a call renderer
	RendersResult       bool       `json:"renders_result,omitempty"`    // the tool has a result renderer
	// The upstream 0.99.1 tool definition fields, in the host's ToolDecl shape.
	OutputSchema    Schema           `json:"output_schema,omitempty"`
	Exposure        ToolExposure     `json:"exposure,omitempty"`
	Namespace       *ToolNamespace   `json:"namespace,omitempty"`
	Annotations     *ToolAnnotations `json:"annotations,omitempty"`
	DefaultActive   *bool            `json:"default_active,omitempty"`
	PreparesLoadout bool             `json:"prepares_loadout,omitempty"`
	// PreparesArguments reports that the tool defines PrepareArguments; the host asks for it with tool_prepare_arguments before it validates the arguments.
	PreparesArguments bool `json:"prepares_arguments,omitempty"`

	// ReachesTools reports that the tool defines ReachesTools; the host asks for it with tool_reaches_tools.
	ReachesTools bool `json:"reaches_tools,omitempty"`
	// LenientValidation opts this tool out of hard host-side JSON Schema rejection.
	LenientValidation bool `json:"lenient_validation,omitempty"`
	// IntentField names a top-level string argument key to extract into ToolExecutionStartEvent.Intent and strip from args.
	IntentField string `json:"intent_field,omitempty"`
	// StreamsPartialArgs opts this tool into fire-and-forget partial argument notifications during streaming.
	StreamsPartialArgs bool `json:"streams_partial_args,omitempty"`

	// reachesTools is the tool's ReachesTools.
	reachesTools ToolReachesToolsFunc
	// prepareLoadout is the tool's PrepareLoadout; the host asks for it with tool_prepare_loadout when PreparesLoadout is set.
	prepareLoadout ToolPrepareLoadoutFunc
	// prepareRaw is an optional raw-JSON argument preparer that preserves exact wire bytes/order.
	prepareRaw ToolPrepareArgumentsRawFunc
	// onPartialArgs receives coalesced streaming partial arguments.
	onPartialArgs ToolPartialArgsFunc
}

type handlerDef struct {
	Event     string `json:"event"`
	HandlerID int    `json:"handler_id"`
}

type cmdDef struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// ArgumentCompletions reports a getArgumentCompletions the host asks for
	// with the command_argument_completions request.
	ArgumentCompletions bool `json:"argument_completions,omitempty"`
}

type shortcutDef struct {
	Key         string `json:"key"`
	Description string `json:"description"`
	Action      string `json:"action,omitempty"`
	Global      bool   `json:"global,omitempty"`
}

type flagDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Type        string          `json:"type"`
	Default     json.RawMessage `json:"default,omitempty"`
}

type providerDef struct {
	StreamSimple bool                       `json:"stream_simple,omitempty"`
	Name         string                     `json:"name"`
	Config       json.RawMessage            `json:"config"`
	Native       *providerObjectDeclaration `json:"native,omitempty"`
	// ImageAPIs and ClassifierAPIs name the APIs whose implementations (ProviderConfig images and classifiers) run in the extension.
	ImageAPIs      []string `json:"image_apis,omitempty"`
	ClassifierAPIs []string `json:"classifier_apis,omitempty"`
	// RefreshModels says the config's refreshModels callback runs in the extension (types.ts:1930).
	RefreshModels bool `json:"refresh_models,omitempty"`
}

type rendererDef struct {
	CustomType string `json:"custom_type"`
}

type readyMsg struct {
	Cwd    string          `json:"cwd"`
	Mode   string          `json:"mode"`
	Width  int             `json:"width"`
	Height int             `json:"height,omitempty"`
	State  json.RawMessage `json:"state,omitempty"` // initial StatePayload snapshot
	// SourceInfo is the provenance the loader stamped on this extension (Context.ExtensionSourceInfo).
	SourceInfo *SourceInfo `json:"sourceInfo,omitempty"`
	// ChildSessionDepth is this session's nesting depth (0 for top-level) and MaxChildSessionDepth is the host limit.
	ChildSessionDepth    int `json:"childSessionDepth,omitempty"`
	MaxChildSessionDepth int `json:"maxChildSessionDepth,omitempty"`
}

type requestMsg struct {
	Method     string          `json:"method"` // "tool_call", "event", "command", "shortcut", "render_message", "render_entry", "render_tool"
	Tool       string          `json:"tool,omitempty"`
	Event      string          `json:"event,omitempty"`
	HandlerID  int             `json:"handler_id,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Args       json.RawMessage `json:"args,omitempty"`
	Stream     *eventStreamMsg `json:"stream,omitempty"`
	// Batch, on tool_call, names the parallel batch the call belongs to; absent for a call outside one, which takes part in no order (toolBatchOrders).
	Batch string `json:"batch,omitempty"`
	// ChildSession names the child agent session whose customTools define Tool (tool_call, tool_prepare_arguments).
	ChildSession string `json:"child_session,omitempty"`
	// ToolCallIndex, on tool_call, is the call's position in its assistant message's batch (Context.ToolCallIndex).
	ToolCallIndex *int `json:"tool_call_index,omitempty"`
	// SignalAborted, on session_before_compact, session_before_tree and tool_call, reports that the request's AbortSignal had already aborted when the host dispatched the handler: the request's signal starts aborted, so Context.Done is closed in the handler's first line (its host calls run), as event.signal.aborted is true in Pi, and as the signal a tool receives is when Pi's tool.execute is called with an aborted signal.
	SignalAborted bool `json:"signal_aborted,omitempty"`

	// streamData and streamErr are the payload a stream request produced, or why it could not be produced (applyEventStream).
	streamData map[string]any
	streamErr  error
	// keyOrder is the member order of the objects of the payload an event handler was given, recorded when it was decoded (Context.ObjectKeys), until the reply.
	keyOrder *json.ObjectOrder
	keyMu    sync.Mutex
}

type responseMsg struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  *errorInfo      `json:"error,omitempty"`
}

type notifyMsg struct {
	Method string          `json:"method"`
	Args   json.RawMessage `json:"args,omitempty"`
}

type callMsg struct {
	Method          string          `json:"method"`
	Args            json.RawMessage `json:"args,omitempty"`
	ParentRequestID string          `json:"parent_request_id,omitempty"`
	// CommandContext marks a call made through a command context (a command handler's or a withSession callback's), kept with the context after its request ended: Pi gives newSession, fork, navigateTree, switchSession and reload to no other context, and the host refuses them without it.
	CommandContext bool `json:"command_context,omitempty"`
	// Timer marks a call made through a request's context after the request's handler returned: deferred work, which Pi runs from a timer, an immediate or a later continuation, once the loop turns (D189).
	Timer bool `json:"timer,omitempty"`
}

type callResultMsg struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  *errorInfo      `json:"error,omitempty"`

	// notifySeq is the number of notify frames the read loop had queued for the main loop when it routed this result. It orders the result among the notifies, so a state the host sent before the result never overwrites what the result says: a caller off the main loop may wait for the loop to apply that many, and a registration reply records it as the position of the list it installs.
	notifySeq uint64
}

// widgetPushMsg carries a string list widget or a widget view. It has no
// width: the host lays the list out, and renders the view, at its own width,
// as Pi does for setWidget(key, string[]). A view push carries no lines.
type widgetPushMsg struct {
	Key   string          `json:"key"`
	Lines []string        `json:"lines"`
	View  json.RawMessage `json:"view,omitempty"`
}

func (m widgetPushMsg) MarshalJSON() ([]byte, error) {
	if m.View != nil {
		return json.MarshalJS(struct {
			Key  string          `json:"key"`
			View json.RawMessage `json:"view"`
		}{m.Key, m.View})
	}
	type lines widgetPushMsg
	return json.MarshalJS(lines(m))
}

type cancelMsg struct {
	RequestID string `json:"request_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// SignalOnly reports that only the request's AbortSignal ended (session_before_compact, session_before_tree) and the request goes on: the signal its handler holds (Context.Done, Err) aborts and no host call is cancelled, as Pi's in-process calls never fail with the abort.
	SignalOnly bool `json:"signal_only,omitempty"`
}

type pingMsg struct {
	Nonce string `json:"nonce"`
}
type pongMsg struct {
	Nonce string `json:"nonce"`
}
type requestStateMsg struct {
	RequestID string `json:"request_id"`
	State     string `json:"state"`
	Reason    string `json:"reason,omitempty"`
}

type shutdownMsg struct {
	Reason string `json:"reason"`
}

type errorInfo struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	// ShellExit is Pi's ShellTimeoutError.shellExit: on the error of a local shell command that timed out after its shell had exited.
	ShellExit *shellExitInfo `json:"shellExit,omitempty"`
	// Details carries optional structured error details (for example from PrepareArgumentsError).
	Details json.RawMessage `json:"details,omitempty"`
}

type shellExitInfo struct {
	ExitCode     int     `json:"exitCode"`
	AfterSeconds float64 `json:"afterSeconds"`
}

// conn manages the socket connection with read/write goroutines and
// request/response correlation for extension→host calls.
type conn struct {
	nc net.Conn
	// fused reports a fused extension's connection (framePartsReader): the extension runs in the host's process.
	fused   bool
	writeMu sync.Mutex // serializes writes

	// callID generates unique IDs for extension→host calls.
	callID atomic.Int64

	// pending tracks outstanding call requests awaiting call_result.
	pendingMu      sync.Mutex
	pending        map[string]chan *callResultMsg
	pendingParents map[string]string
	requestParents map[string]*requestParent
	// unarmed holds the requests the read loop queued for the main loop and the main loop has not armed yet, with the cancel frames the read loop read for each (queuedCancel).
	unarmed map[string]queuedCancel
	// pendingSlots maps a dialog call to the response slot of the tool handler that waits for it. The read loop settles the slot when it reads the answer.
	pendingSlots map[string]*settleSlot

	// incoming is where the read loop puts request/notify/shutdown messages.
	incoming chan envelope

	// done is closed when the connection is shutting down.
	done chan struct{}

	// stopped is closed when the extension stops serving (shutdown or end of input). Every call waiting for a result ends then, and no call starts after it, as the Rust SDK's cancel_pending_calls and the Python SDK's _stop_runtime end them: a handler that is not tied to a request, such as a width handler, cannot hold shutdown on a reply the host no longer sends.
	stopped  chan struct{}
	stopOnce sync.Once

	// notifications counts notify frames queued for the main loop. The read
	// loop increments it before it delivers any later call_result, so a caller
	// can wait until the loop has applied every notification that preceded
	// its result.
	notifications atomic.Uint64

	// images is the set of image refs whose bytes a frame on this
	// connection carried (D107).
	images sentImages
}

type pendingCall struct {
	id     string
	method string
	ch     <-chan *callResultMsg
	ctx    context.Context
	// parent is the request the call was made under; nil for a call made outside one.
	parent *requestParent
}

func newConn(nc net.Conn) *conn {
	_, fused := nc.(framePartsReader)
	return &conn{
		nc:             nc,
		fused:          fused,
		pending:        make(map[string]chan *callResultMsg),
		pendingParents: make(map[string]string),
		pendingSlots:   make(map[string]*settleSlot),
		incoming:       make(chan envelope, 16),
		done:           make(chan struct{}),
		stopped:        make(chan struct{}),
	}
}

// stopCalls ends every waiting call and rejects later ones; see stopped.
func (c *conn) stopCalls() {
	c.stopOnce.Do(func() { close(c.stopped) })
}

// start begins the read loop goroutine.
func (c *conn) start() {
	go c.readLoop()
}

func (c *conn) readLoop() {
	defer func() {
		c.pendingMu.Lock()
		clear(c.pending)
		clear(c.pendingParents)
		clear(c.requestParents)
		clear(c.unarmed)
		c.pendingMu.Unlock()
		close(c.done)
	}()
	defer close(c.incoming)
	parts, _ := c.nc.(framePartsReader)
	for {
		var data, args []byte
		var err error
		if parts != nil {
			data, args, err = parts.ReadFrameParts()
		} else {
			data, err = c.readFrame()
		}
		if err != nil {
			return
		}
		var env envelope
		if err := json.UnmarshalFrame(data, &env); err != nil {
			// pig divergence (D268): Pi fails a call at a V8-stack-dependent depth (about 4400 levels); the SDK reads every frame the host can send (json.UnmarshalFrame).
			// A frame nested past what the reader takes is not a reason to end the connection (the host sends none: its own marshal refuses a value past 10000 levels): the
			// request it carries is answered with Pi's RangeError, a host call's result is that error, and a notification is dropped with a diagnostic. Any other frame the
			// SDK cannot decode ends the connection, as the host does; skipping it would leave the host waiting for the answer to a request it carried.
			if !strings.Contains(err.Error(), "exceeded max depth") {
				return
			}
			kind, id := frameHead(data)
			switch {
			case kind == msgRequest && id != "":
				if c.respond(id, nil, errTooDeep) != nil {
					return
				}
				continue
			case kind == msgCallResult && id != "":
				env = envelope{Type: msgCallResult, ID: id, CallResult: &callResultMsg{Error: &errorInfo{Message: errTooDeep.Error()}}}
			default:
				diagnosticf("pig-sdk: dropped a frame nested deeper than the reader takes\n")
				continue
			}
		}
		if args != nil {
			if env.Request == nil {
				return
			}
			env.Request.Args = args
		}
		if env.Type == msgPing && env.Ping != nil {
			if err := c.send(envelope{Type: msgPong, Pong: &pongMsg{Nonce: env.Ping.Nonce}}); err != nil {
				return
			}
			continue
		}
		// Route call_result to pending callers.
		if env.Type == msgCallResult {
			c.pendingMu.Lock()
			ch, ok := c.pending[env.ID]
			slot := c.pendingSlots[env.ID]
			if ok {
				delete(c.pending, env.ID)
				delete(c.pendingParents, env.ID)
				delete(c.pendingSlots, env.ID)
			}
			c.pendingMu.Unlock()
			// Pi resumes the handlers whose dialogs were answered in the order the answers arrived. This loop reads them in that order, which the goroutines that wait do not keep.
			slot.settle()
			if ok && ch != nil {
				if env.CallResult != nil {
					env.CallResult.notifySeq = c.notifications.Load()
				}
				ch <- env.CallResult
			}
			continue
		}
		if env.Type == msgCancel {
			id := env.ID
			if id == "" && env.Cancel != nil {
				id = env.Cancel.RequestID
			}
			signalOnly := env.Cancel != nil && env.Cancel.SignalOnly
			var cause error
			if env.Cancel != nil && env.Cancel.Reason != "" {
				cause = cancelReason(env.Cancel.Reason)
			}
			if c.routeCancel(id, signalOnly, cause) {
				continue
			}
		}
		// Everything else goes to the main loop.
		if env.Type == msgNotify {
			c.notifications.Add(1)
		}
		if env.Type == msgRequest {
			c.queueRequest(env.ID)
		}
		c.incoming <- env
	}
}

// errTooDeep is V8's RangeError, which Pi's JavaScript parser and stringify throw for a value nested past the stack: a request nested past the reader's bound fails with it.
var errTooDeep = errors.New("Maximum call stack size exceeded")

// frameHead is the "type" and "id" strings of the top-level object of frame, read without decoding the members that nest: brackets are counted, strings read whole. A
// frame the reader refused for its depth is answered from them.
func frameHead(frame []byte) (kind, id string) {
	i, n := 0, len(frame)
	skip := func() {
		for i < n && (frame[i] == ' ' || frame[i] == '\t' || frame[i] == '\r' || frame[i] == '\n') {
			i++
		}
	}
	// str reads the string at frame[i] (a quote) and leaves i after it.
	str := func() (string, bool) {
		start := i
		i++
		for i < n && frame[i] != '"' {
			if frame[i] == '\\' {
				i++
			}
			i++
		}
		if i >= n {
			return "", false
		}
		i++
		var text string
		if json.Unmarshal(frame[start:i], &text) != nil {
			return "", false
		}
		return text, true
	}
	skip()
	if i >= n || frame[i] != '{' {
		return "", ""
	}
	i++
	for {
		skip()
		if i >= n || frame[i] != '"' {
			return kind, id
		}
		key, ok := str()
		if !ok {
			return kind, id
		}
		skip()
		if i >= n || frame[i] != ':' {
			return kind, id
		}
		i++
		skip()
		if i < n && frame[i] == '"' {
			value, ok := str()
			if !ok {
				return kind, id
			}
			switch key {
			case "type":
				kind = value
			case "id":
				id = value
			}
		} else {
			depth := 0
		scan:
			for i < n {
				switch frame[i] {
				case '"':
					if _, ok := str(); !ok {
						return kind, id
					}
					continue
				case '{', '[':
					depth++
				case '}', ']':
					if depth == 0 {
						break scan
					}
					depth--
				case ',':
					if depth == 0 {
						break scan
					}
				}
				i++
			}
		}
		skip()
		if i < n && frame[i] == ',' {
			i++
			continue
		}
		return kind, id
	}
}

// framePartsReader is the connection of a fused extension (D31), which runs in the host's process: ReadFrameParts returns each host frame's JSON with the placeholder 0 in place of a request's Args, and the Args bytes the host encoded, by reference and never written again, or nil when the frame has none. The extension decodes the small envelope and reads Args where they are, without copying or validating them. A socket does not have the method, so an extension in its own process reads byte frames.
type framePartsReader interface {
	ReadFrameParts() (shell, args []byte, err error)
}

func (c *conn) readFrame() ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(c.nc, hdr[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(hdr[:])
	if size > MaxFrameSize {
		return nil, fmt.Errorf("frame too large: %d bytes", size)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(c.nc, data); err != nil {
		return nil, err
	}
	return data, nil
}

func (c *conn) writeFrame(data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFrameLocked(data)
}

func (c *conn) writeFrameLocked(data []byte) error {
	// One write: a header and a body written apart cost the host two reads and, on a stream socket, two segments. A small frame is copied behind its header; a large one goes out as one vectored write instead of being copied.
	if len(data) <= smallFrameBytes {
		frame := make([]byte, 4, 4+len(data))
		binary.BigEndian.PutUint32(frame, uint32(len(data)))
		_, err := c.nc.Write(append(frame, data...))
		return err
	}
	hdr := make([]byte, 4)
	binary.BigEndian.PutUint32(hdr, uint32(len(data)))
	buffers := net.Buffers{hdr, data}
	_, err := buffers.WriteTo(c.nc)
	return err
}

// smallFrameBytes is the largest frame copied behind its header to be written with one call.
const smallFrameBytes = 64 << 10

func (c *conn) send(env envelope) error {
	data, err := marshalEnvelope(env)
	if err != nil {
		return err
	}
	return c.writeFrame(data)
}

func (c *conn) sendLocked(env envelope) error {
	data, err := marshalEnvelope(env)
	if err != nil {
		return err
	}
	return c.writeFrameLocked(data)
}

func marshalEnvelope(env envelope) ([]byte, error) {
	data, err := json.MarshalJS(env)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxFrameSize {
		return nil, fmt.Errorf("%w: %d bytes exceeds %d", errFrameTooLarge, len(data), MaxFrameSize)
	}
	return data, nil
}

// errFrameTooLarge is the failure of a frame past MaxFrameSize.
var errFrameTooLarge = errors.New("frame too large")

// call sends a call message and blocks until the host replies with call_result.
func (c *conn) call(method string, args any) (*callResultMsg, error) {
	return c.callFor("", method, args)
}

func (c *conn) callFor(parentRequestID, method string, args any) (*callResultMsg, error) {
	pending, err := c.beginCallFor(parentRequestID, method, args)
	if err != nil {
		return nil, err
	}
	return c.waitCall(pending)
}

// beginCall sends a host call and returns only after its frame has been
// written. Streaming APIs use this to establish the host-side consumer before
// sending ordered notify frames on the same connection.
func (c *conn) beginCallFor(parentRequestID, method string, args any) (pendingCall, error) {
	return c.beginCall(parentRequestID, nil, method, args, nil)
}

// beginParentCallFor sends a call scoped to its parent request; a call whose answer settles slot has the read loop settle it when it reads the answer.
func (c *conn) beginParentCallFor(parent *requestParent, method string, args any, slot *settleSlot) (pendingCall, error) {
	return c.beginCall("", parent, method, args, slot)
}

// beginCallForSlot is beginCallFor for a call whose answer settles slot when the read loop reads it.
func (c *conn) beginCallForSlot(parentRequestID, method string, args any, slot *settleSlot) (pendingCall, error) {
	return c.beginCall(parentRequestID, nil, method, args, slot)
}

func (c *conn) beginCall(parentRequestID string, parent *requestParent, method string, args any, slot *settleSlot) (pendingCall, error) {
	id := fmt.Sprintf("c%d", c.callID.Add(1))

	argsJSON, err := json.MarshalJS(args)
	if err != nil {
		return pendingCall{}, err
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ch := make(chan *callResultMsg, 1)
	callCtx := context.Background()
	c.pendingMu.Lock()
	select {
	case <-c.done:
		c.pendingMu.Unlock()
		return pendingCall{}, fmt.Errorf("extension connection closed")
	case <-c.stopped:
		c.pendingMu.Unlock()
		return pendingCall{}, fmt.Errorf("extension connection closed")
	default:
	}
	timer := false
	commandContext := false
	if parent != nil {
		parentRequestID, err = c.parentIDLocked(parent)
		if err != nil {
			c.pendingMu.Unlock()
			return pendingCall{}, err
		}
		callCtx = parent.request
		if parent.completed {
			callCtx = parent.runtime
			timer = true
		}
		commandContext = parent.command
	}
	c.pending[id] = ch
	c.pendingParents[id] = parentRequestID
	if slot != nil {
		c.pendingSlots[id] = slot
	}
	c.pendingMu.Unlock()

	if err := c.sendLocked(envelope{
		Type: msgCall,
		ID:   id,
		Call: &callMsg{Method: method, Args: argsJSON, ParentRequestID: parentRequestID, CommandContext: commandContext, Timer: timer},
	}); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		delete(c.pendingParents, id)
		delete(c.pendingSlots, id)
		c.pendingMu.Unlock()
		return pendingCall{}, err
	}
	return pendingCall{id: id, method: method, ch: ch, ctx: callCtx, parent: parent}, nil
}

func (c *conn) waitCall(call pendingCall) (*callResultMsg, error) {
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, call.id)
		delete(c.pendingParents, call.id)
		delete(c.pendingSlots, call.id)
		c.pendingMu.Unlock()
	}()
	ctx := call.ctx
	for {
		select {
		case <-ctx.Done():
			// Pi's host calls belong to no request: a call the handler left running when it returned continues until it ends or its own cancellation arrives. The request's context ends with the handler, so a completed request hands the wait to the runtime's context. A cancelled request never completes.
			if call.parent != nil {
				if runtime, completed := call.parent.lifetime(); completed && ctx != runtime {
					ctx = runtime
					continue
				}
			}
			return nil, fmt.Errorf("host call %s: %w", call.method, ctx.Err())
		case result, ok := <-call.ch:
			if !ok {
				return nil, fmt.Errorf("host call %s cancelled with its parent request", call.method)
			}
			return result, nil
		case <-c.done:
			return nil, fmt.Errorf("connection closed while waiting for %s response", call.method)
		case <-c.stopped:
			return nil, fmt.Errorf("extension stopped while waiting for %s response", call.method)
		}
	}
}

func (c *conn) cancelParentCalls(parentRequestID string) {
	c.pendingMu.Lock()
	if parent := c.requestParents[parentRequestID]; parent != nil {
		parent.cancelled = true
	}
	var cancelled []chan *callResultMsg
	for id, parent := range c.pendingParents {
		if parent != parentRequestID {
			continue
		}
		if ch := c.pending[id]; ch != nil {
			cancelled = append(cancelled, ch)
		}
		delete(c.pending, id)
		delete(c.pendingParents, id)
	}
	c.pendingMu.Unlock()
	for _, ch := range cancelled {
		close(ch)
	}
}

func (c *conn) notify(method string, args any) error {
	argsJSON, err := json.MarshalJS(args)
	if err != nil {
		return err
	}
	return c.send(envelope{
		Type:   msgNotify,
		Notify: &notifyMsg{Method: method, Args: argsJSON},
	})
}

// notifyResult sends method with the arguments {"request_id": requestID, "result": result}. A result that is already encoded (json.RawMessage, such as the wire of an event an
// author pushed) is written into the arguments as it is, without being encoded or checked again.
func (c *conn) notifyResult(method, requestID string, result any) error {
	raw, ok := result.(json.RawMessage)
	if !ok {
		return c.notify(method, map[string]any{"request_id": requestID, "result": result})
	}
	id, err := json.MarshalJS(requestID)
	if err != nil {
		return err
	}
	args := make([]byte, 0, len(`{"request_id":,"result":}`)+len(id)+len(raw))
	args = append(args, `{"request_id":`...)
	args = append(args, id...)
	args = append(args, `,"result":`...)
	args = append(args, raw...)
	args = append(args, '}')
	return c.send(envelope{Type: msgNotify, Notify: &notifyMsg{Method: method, Args: args}})
}

// respond sends a response to a host request.
func (c *conn) respond(id string, result any, respErr error) error {
	// The response is encoded before the write lock is taken: a result of hundreds of MiB takes seconds to encode, and the same lock carries the
	// heartbeat's pong, which the host answers by closing a connection that stays silent.
	response, encodeErr := encodeResponse(id, result, respErr)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.pendingMu.Lock()
	if parent := c.requestParents[id]; parent != nil {
		parent.finished = true
		parent.completed = !parent.cancelled
		delete(c.requestParents, id)
		if parent.completed {
			// A call the handler left pending is no longer scoped to the finished request, so a later cancel frame for it does not reach it.
			for callID, owner := range c.pendingParents {
				if owner == id {
					c.pendingParents[callID] = ""
				}
			}
		}
	}
	c.pendingMu.Unlock()
	if err := c.sendLocked(envelope{Type: msgRequestState, RequestState: &requestStateMsg{RequestID: id, State: "completed"}}); err != nil {
		return err
	}
	if encodeErr != nil {
		return encodeErr
	}
	return c.writeFrameLocked(response)
}

// orderedReply is a result whose objects the host sent, written with the member order it sent them in (json.ObjectOrder).
type orderedReply struct {
	value any
	order json.KeyOrder
}

// encodeResponse is the response frame of a request. A result that cannot be encoded, or that cannot be framed (past MaxFrameSize), is answered with that
// failure, as the Node and Python SDKs answer it, rather than leaving the host waiting for a response until the call is aborted.
func encodeResponse(id string, result any, respErr error) ([]byte, error) {
	resp := &responseMsg{}
	if respErr != nil {
		resp.Error = &errorInfo{Message: respErr.Error()}
		// Pi's bash tool tells the error of the local backend by class, so only that error, rethrown unchanged, keeps the shell's exit.
		if timeout, ok := errors.AsType[*shellTimeoutError](respErr); ok {
			resp.Error.ShellExit = &shellExitInfo{ExitCode: timeout.exitCode, AfterSeconds: timeout.afterSeconds}
		}
		if detailed, ok := errors.AsType[interface {
			error
			ToolResultDetails() any
		}](respErr); ok {
			if d := detailed.ToolResultDetails(); d != nil {
				if encoded, err := json.MarshalJS(d); err == nil {
					resp.Error.Details = encoded
				}
			}
		}
	}
	if result != nil {
		var data []byte
		var err error
		if reply, ok := result.(orderedReply); ok {
			data, err = json.MarshalJSOrdered(reply.value, reply.order)
		} else {
			data, err = json.MarshalJS(result)
		}
		if err != nil {
			resp.Error = &errorInfo{Message: err.Error()}
		} else {
			resp.Result = data
		}
	}
	frame, err := marshalEnvelope(envelope{Type: msgResponse, ID: id, Response: resp})
	if errors.Is(err, errFrameTooLarge) {
		return marshalEnvelope(envelope{Type: msgResponse, ID: id, Response: &responseMsg{Error: &errorInfo{Message: err.Error()}}})
	}
	return frame, err
}

func (c *conn) requestState(id, state, reason string) error {
	return c.send(envelope{
		Type:         msgRequestState,
		RequestState: &requestStateMsg{RequestID: id, State: state, Reason: reason},
	})
}

// pushWidget sends a widget_push message (fire-and-forget).
func (c *conn) pushWidget(key string, lines []string) error {
	return c.send(envelope{
		Type:       msgWidgetPush,
		WidgetPush: &widgetPushMsg{Key: key, Lines: lines},
	})
}

// pushWidgetView sends a widget_push message carrying a view and no lines.
func (c *conn) pushWidgetView(key string, view json.RawMessage) error {
	return c.send(envelope{
		Type:       msgWidgetPush,
		WidgetPush: &widgetPushMsg{Key: key, View: view},
	})
}
