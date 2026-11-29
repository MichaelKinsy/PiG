package subprocess

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/extensions/sdk/json"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/uiview"
	"github.com/MichaelKinsy/PiG/internal/codingagent/tools"
	"github.com/MichaelKinsy/PiG/internal/orderedjson"
	"github.com/MichaelKinsy/PiG/internal/sessionentry"
)

// pig additive (D19): autocomplete callback handles stay on their owner connection. ui.addAutocompleteProvider names a factoryId; autocomplete.sync wraps it around current, invokes apply/trigger, or tells an installed editor's runtime that the host rebuilt the provider chain (operation "changed", current the new descriptor, answered with no result; Pi's setupAutocompleteProvider calls setAutocompleteProvider on the installed editor after every rebuild), while autocomplete.suggest awaits getSuggestions. Captured references use ui.autocomplete.invoke and one-way release notifications. Columns are UTF-16. Parent cancellation owns handler calls; queryId also cancels editor-owned calls without a parent.
type autocompleteDescriptor struct {
	ID                string   `json:"id"`
	LocalID           string   `json:"localId,omitempty"`
	TriggerCharacters []string `json:"triggerCharacters"`
	HasFileTrigger    bool     `json:"hasFileTrigger"`
}

type autocompleteInvocation struct {
	QueryID    string   `json:"queryId,omitempty"`
	ID         string   `json:"id"`
	Operation  string   `json:"operation"`
	Lines      []string `json:"lines"`
	CursorLine int      `json:"cursorLine"`
	CursorCol  int      `json:"cursorCol"`
	Force      bool     `json:"force"`
	// SuggestRequestID names the autocomplete.suggest request whose chain makes this call, when the call cannot name it as its parent: a
	// packed Node member's captured provider called directly by another member's provider.
	SuggestRequestID string                     `json:"suggestRequestId,omitempty"`
	Item             extension.AutocompleteItem `json:"item"`
	Prefix           string                     `json:"prefix"`
}

// MaxFrameSize bounds a single length-prefixed wire frame. The 4-byte length
// prefix is a uint32, so the hard ceiling is ~4 GB; this cap guards against
// unbounded allocation from a corrupt/oversized length while still allowing the
// large payloads legitimate extensions request: notably getBranch on a long
// session, whose full branch history can run to tens of MB (an earlier 16 MB
// cap silently disabled context-info on big sessions). Upstream pi's Node IPC
// has no comparable hard cap. Must stay in sync with the Go/Rust/Python SDK
// MaxFrameSize constants.
const MaxFrameSize = 128 * 1024 * 1024

// legacyFrameSize is the historical extension IPC frame cap, in force before
// MaxFrameSize was raised to 128 MB. A subprocess binary built against a pig
// SDK from before that change rejects any frame larger than this, so a host
// that has advanced its cap can silently kill such a binary by sending a
// bigger frame (notably a large getBranch call_result). The host uses this
// constant to attribute that disconnect to extension-SDK frame-cap skew and
// tell the user to rebuild. It is a historical fact, not a tunable.
const legacyFrameSize = 16 * 1024 * 1024

// Message types for the wire protocol.
const (
	// Extension → Host
	MsgRegister     = "register"      // Initial handshake: declare capabilities
	MsgResponse     = "response"      // Reply to a host request
	MsgCall         = "call"          // Extension calls a host method (ui.notify, sendMessage, etc.)
	MsgWidgetPush   = "widget_push"   // Push rendered widget lines to host cache
	MsgPong         = "pong"          // Dispatcher heartbeat reply
	MsgRequestState = "request_state" // Request lifecycle/activity update

	// Host → Extension
	MsgReady      = "ready"       // Acknowledge registration, send context
	MsgRequest    = "request"     // Tool call or event dispatch (expects response)
	MsgNotify     = "notify"      // Fire-and-forget notification (no response)
	MsgCancel     = "cancel"      // Cancel an in-flight request by ID
	MsgCallResult = "call_result" // Reply to an extension call
	MsgShutdown   = "shutdown"    // Graceful shutdown signal
	MsgPing       = "ping"        // Dispatcher heartbeat request
)

// Envelope is the top-level wire message. Every message on the socket is an
// Envelope serialized as length-prefixed JSON. The Type field determines which
// payload fields are populated.
// pig additive (D19): Pig's language SDKs use this one current subprocess
// wire because upstream Pi loads only in-process TypeScript extensions.
type Envelope struct {
	Type string `json:"type"`

	// barrier, when set, is a host-side marker, not a frame: the dispatcher closes it when it reaches it, so everything the read loop read before the marker is dispatched.
	barrier *dispatchMark

	// pooled is the reusable frame the read loop built this envelope in (response_frame.go); releaseResponse returns it.
	pooled *responseFrame

	// held, when set, marks a frame the read loop did not act on because a report_error notification it read earlier is not applied yet: the loop that reads Incoming acts on it after the report (Conn.applyHeld).
	held bool

	// ackCounted records that readLoop counted this MsgCall frame in its request's ackHold before sealing.
	ackCounted bool

	// afterAck, when non-nil, is the embedder's command-reply gate captured for a post-acknowledgment MsgCall frame (Host.SetPostAckGate).
	afterAck <-chan struct{}
	// afterAckCancel, when non-nil, closes if a later call on the same request needs an answer (is not a post-ack fire-and-forget call), releasing any held post-ack calls on that lane so the handler cannot deadlock waiting for the host.
	afterAckCancel <-chan struct{}

	// Common fields
	ID string `json:"id,omitempty"` // Correlation ID for request/response pairs

	// Register (ext→host)
	Register *RegisterPayload `json:"register,omitempty"`

	// Ready (host→ext)
	Ready *ReadyPayload `json:"ready,omitempty"`

	// Request (host→ext)
	Request *RequestPayload `json:"request,omitempty"`

	// Response (ext→host)
	Response *ResponsePayload `json:"response,omitempty"`

	// Notify (bidirectional)
	Notify *NotifyPayload `json:"notify,omitempty"`

	// Call (ext→host)
	Call *CallPayload `json:"call,omitempty"`

	// CallResult (host→ext)
	CallResult *CallResultPayload `json:"call_result,omitempty"`

	// WidgetPush (ext→host)
	WidgetPush *WidgetPushPayload `json:"widget_push,omitempty"`

	// Cancel (host→ext)
	Cancel *CancelPayload `json:"cancel,omitempty"`

	// Shutdown (host→ext)
	Shutdown *ShutdownPayload `json:"shutdown,omitempty"`

	// Heartbeat and request lifecycle.
	Ping         *PingPayload         `json:"ping,omitempty"`
	Pong         *PongPayload         `json:"pong,omitempty"`
	RequestState *RequestStatePayload `json:"request_state,omitempty"`
}

// ── Register (ext→host) ──────────────────────────────────────────────────────

// RegisterPayload declares an extension's capabilities at startup.
type RegisterPayload struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`

	Tools            []ToolDecl            `json:"tools,omitempty"`
	Commands         []CommandDecl         `json:"commands,omitempty"`
	Shortcuts        []ShortcutDecl        `json:"shortcuts,omitempty"`
	Handlers         []HandlerDecl         `json:"handlers,omitempty"`
	Flags            []FlagDecl            `json:"flags,omitempty"`
	Providers        []ProviderDecl        `json:"providers,omitempty"`
	MessageRenderers []MessageRendererDecl `json:"message_renderers,omitempty"`
	EntryRenderers   []EntryRendererDecl   `json:"entry_renderers,omitempty"`
	// MarkdownTransformer reports that the extension registered a Markdown
	// transformer. The host runs it with RequestMarkdownTransform.
	MarkdownTransformer bool `json:"markdown_transformer,omitempty"`
	// MarkdownMessageTypes are the surfaces the transformer runs on. Absent selects the default types; an empty list runs it nowhere.
	MarkdownMessageTypes *[]string `json:"markdown_message_types,omitempty"`
	// OwnsThinkingRuns reports that the extension owns the thinking runs of assistant messages (pi.ownThinkingRuns), as of the register frame. Later changes arrive as CallOwnThinkingRuns.
	// pig additive (D214)
	OwnsThinkingRuns bool `json:"owns_thinking_runs,omitempty"`
	// ToolRenderers is the number of tool renderer resolvers the extension
	// registered while loading (pi.registerToolRenderer). The host asks them
	// with RequestResolveToolRenderers; NotifyToolRenderers reports later ones.
	ToolRenderers int `json:"tool_renderers,omitempty"`
	// McpServers are the MCP servers the extension registered while loading. The host queues them like upstream's load-time registerMcpServer.
	McpServers []McpServerDecl `json:"mcp_servers,omitempty"`
	// VirtualModels are the virtual models the extension registered while loading. Routing calls back with RequestVirtualModelRoute.
	VirtualModels []VirtualModelDecl `json:"virtual_models,omitempty"`
	// UnregisterVirtualModels are the virtual models the extension unregistered while loading, in call order. Upstream's unregisterVirtualModel filters the runtime-wide queue of models registered before the runner binds, including another extension's (loader.ts:228-232), so the host applies them to that queue before it applies VirtualModels.
	UnregisterVirtualModels []VirtualModelRef `json:"unregister_virtual_models,omitempty"`

	// WantsSessionLog subscribes this extension to session-log replication from
	// the handshake, before the ready state is built, so the log is present on
	// the first read. Runtimes whose session readers can block on the host
	// subscribe on first use instead and leave this false; a runtime that
	// exposes those readers synchronously over asynchronous IPC has no such
	// moment and declares it here.
	WantsSessionLog bool `json:"wants_session_log,omitempty"`

	// WantsModelRegistry subscribes this extension to model-registry
	// replication: the ready payload's Models and every model_registry_update
	// notify. Runtimes whose ctx.modelRegistry readers can block on the host
	// read getModelRegistryState on use and leave this false, so the host
	// neither builds nor sends them a catalog snapshot; a runtime that answers
	// those readers synchronously over asynchronous IPC declares it here.
	WantsModelRegistry bool `json:"wants_model_registry,omitempty"`

	// flagDefaults holds each flag's decoded default. validateRegisterPayload
	// fills it, and rejects a default that is not valid JSON.
	flagDefaults map[string]any
}

func (p *RegisterPayload) UnmarshalJSON(data []byte) error {
	type registerPayload RegisterPayload
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var decoded registerPayload
	if err := decoder.Decode(&decoded); err != nil {
		return fmt.Errorf("decode register payload: %w", err)
	}
	*p = RegisterPayload(decoded)
	return nil
}

// CallRegisterTool carries one ToolDecl after the initial registration. The host validates and replaces the definition, refreshes the Session registry before replying, and replies with an empty result. The SDK reads the registry through getAllTools and getActiveTools, so the reply carries no catalog.
const CallRegisterTool = "registerTool"

// CallOwnThinkingRuns (ext→host) declares or withdraws the extension's ownership of thinking runs after the register frame. The host updates the extension's own flag and answers with an empty result; calls of one connection apply in arrival order.
// pig additive (D214)
const CallOwnThinkingRuns = "ownThinkingRuns"

// OwnThinkingRunsPayload is the CallOwnThinkingRuns argument; enabled is required.
type OwnThinkingRunsPayload struct {
	Enabled *bool `json:"enabled"`
}

// CallRegisterDeclaration carries a RegisterPayload holding only commands, shortcuts, flags, message renderers and entry renderers registered after the initial registration. The host applies each to the live extension, replacing an earlier one with the same key, and replies with an empty result.
const CallRegisterDeclaration = "registerDeclaration"

// ToolDecl declares a tool the extension provides.
type ToolDecl struct {
	Name                string                     `json:"name"`
	Label               string                     `json:"label,omitempty"`
	Description         string                     `json:"description"`
	Parameters          json.RawMessage            `json:"parameters"`                     // JSON Schema
	ConstrainedSampling json.RawMessage            `json:"constrained_sampling,omitempty"` // false | ConstrainedSamplingConfig (ai.ConstrainedSamplingConfig JSON); false/null/absent all disable
	ExecutionMode       string                     `json:"execution_mode,omitempty"`       // "sequential" | "parallel"
	PromptSnippet       string                     `json:"prompt_snippet,omitempty"`
	PromptGuidelines    []string                   `json:"prompt_guidelines,omitempty"`
	Annotations         *extension.ToolAnnotations `json:"annotations,omitempty"` // upstream ToolDefinition.annotations
	// OutputSchema is upstream ToolDefinition.outputSchema.
	OutputSchema json.RawMessage `json:"output_schema,omitempty"`
	// Exposure is upstream ToolDefinition.exposure; empty is "direct".
	Exposure string `json:"exposure,omitempty"`
	// Namespace is upstream ToolDefinition.namespace.
	Namespace *extension.ToolNamespace `json:"namespace,omitempty"`
	// DefaultActive is upstream ToolDefinition.defaultActive; nil is the exposure's default.
	DefaultActive *bool `json:"default_active,omitempty"`
	// PreparesLoadout reports that the tool defines prepareLoadout. The host asks with RequestPrepareLoadout.
	PreparesLoadout bool `json:"prepares_loadout,omitempty"`
	// ReachesTools reports that the tool defines reachesTools (upstream ToolDefinition.reachesTools). The host asks with RequestReachesTools.
	ReachesTools bool `json:"reaches_tools,omitempty"`
	// PreparesArguments reports that the tool defines prepareArguments. The host asks with RequestPrepareArguments before it validates the arguments.
	PreparesArguments bool   `json:"prepares_arguments,omitempty"`
	Source            string `json:"source,omitempty"` // pig additive (D23): per-tool source override; default: extension name
	// RenderShell is upstream ToolDefinition.renderShell: "self" when the
	// tool's renderers draw their own framing, else empty for "default".
	RenderShell string `json:"render_shell,omitempty"`
	// RendersCall and RendersResult report that the tool defines renderCall
	// and renderResult. The host asks for them with RequestRenderTool.
	RendersCall   bool `json:"renders_call,omitempty"`
	RendersResult bool `json:"renders_result,omitempty"`
	// BuiltInRenderers names the built-in tool whose host renderers draw the
	// halves the tool does not render itself: the Node runtime sets it for a
	// definition from Pi's create<Tool>ToolDefinition (D73).
	BuiltInRenderers string `json:"builtin_renderers,omitempty"`
	// LenientValidation opts this tool out of hard host-side JSON Schema rejection.
	LenientValidation bool `json:"lenient_validation,omitempty"`
	// IntentField names a top-level string argument key to extract into ToolExecutionStartEvent.Intent and strip from args.
	IntentField string `json:"intent_field,omitempty"`
	// StreamsPartialArgs opts this tool into fire-and-forget partial argument notifications during streaming.
	StreamsPartialArgs bool `json:"streams_partial_args,omitempty"`
}

// CommandDecl declares a slash command the extension provides.
type CommandDecl struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// ArgumentCompletions reports that the command defines upstream
	// getArgumentCompletions. The host asks for them with
	// RequestCommandArgumentCompletions.
	ArgumentCompletions bool `json:"argument_completions,omitempty"`
}

// ShortcutDecl declares a keyboard shortcut the extension binds.
type ShortcutDecl struct {
	Key         string `json:"key"` // e.g. "ctrl+shift+i"
	Description string `json:"description"`
	// Action is an optional logical keybinding action ID (e.g. "tasks.toggle")
	// that Piglet defaults and user keybindings.json can rebind.
	Action string `json:"action,omitempty"`
	// Global lets the shortcut fire while non-text modals or D91 frontends hold focus.
	Global bool `json:"global,omitempty"`
}

// HandlerDecl declares which events the extension wants to receive.
type HandlerDecl struct {
	Event     string `json:"event"`      // e.g. "tool_call", "session_start"
	HandlerID int    `json:"handler_id"` // Positive registration identity.
}

// FlagDecl declares a CLI flag the extension consumes.
type FlagDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Type        string          `json:"type"` // "boolean" | "string"
	Default     json.RawMessage `json:"default,omitempty"`
}

// ProviderDecl registers or overrides a model provider.
type ProviderDecl struct {
	StreamSimple bool                       `json:"stream_simple,omitempty"`
	Name         string                     `json:"name"`
	Config       json.RawMessage            `json:"config"`
	Native       *NativeProviderDeclaration `json:"native,omitempty"`
	// ImageAPIs and ClassifierAPIs name the APIs whose implementations (ProviderConfig images and classifiers) run in the extension.
	ImageAPIs      []string `json:"image_apis,omitempty"`
	ClassifierAPIs []string `json:"classifier_apis,omitempty"`
	// RefreshModels says the config's refreshModels callback runs in the extension (types.ts:1930); the host then runs it with provider_operation kind "refreshModels".
	RefreshModels bool `json:"refresh_models,omitempty"`
}

// NativeProviderDeclaration describes callback ownership, never executable code. Key identifies the owner's callback object; Handle identifies its host-owned reference lifetime. Methods lists the callable public members. Provider calls carry caller callbacks as request-scoped handles, and stream creation is acknowledged before ordered events.
type NativeProviderDeclaration struct {
	ID      string                          `json:"id"`
	Key     string                          `json:"key"`
	Handle  string                          `json:"handle,omitempty"`
	Headers *map[string]string              `json:"headers,omitempty"`
	Auth    *ProviderObjectAuthDeclaration  `json:"auth,omitempty"`
	Methods []string                        `json:"methods,omitempty"`
	Name    string                          `json:"name"`
	BaseURL *string                         `json:"baseUrl,omitempty"`
	Models  []extension.ProviderModelConfig `json:"models"`
	OAuth   *ProviderOAuthConfig            `json:"oauth,omitempty"`
	// RefreshModelsAuth is the Provider object's refreshModelsAuth (ai/src/models.ts:204): "credential" (the default when absent) or "configured". Pi types the member and never validates it, so the host carries it unchanged and anything but "configured" refreshes with the credential.
	RefreshModelsAuth ai.RefreshModelsAuthMode `json:"refreshModelsAuth,omitempty"`
}

type ProviderObjectAuthDeclaration struct {
	APIKey *ProviderObjectAuthMethodDeclaration `json:"apiKey,omitempty"`
	OAuth  *ProviderObjectAuthMethodDeclaration `json:"oauth,omitempty"`
}

type ProviderObjectAuthMethodDeclaration struct {
	Name           string  `json:"name"`
	IsSubscription *bool   `json:"isSubscription,omitempty"`
	LoginLabel     *string `json:"loginLabel,omitempty"`
}

type ProviderObjectCall struct {
	Handle     string          `json:"handle"`
	Method     string          `json:"method"`
	Params     json.RawMessage `json:"params"`
	StreamID   string          `json:"streamId,omitempty"`
	CallbackID string          `json:"callbackId,omitempty"`
}

const CallProviderObject = "provider.object"
const MethodProviderSync = "provider_sync"
const MethodProviderObjectCallback = "provider_object_callback"
const MethodProviderCall = "provider_call"
const MethodProviderStream = "provider_stream"

// MethodToolCall runs a registered tool's execute.
const MethodToolCall = "tool_call"
const CallProviderCallback = "provider.callback"

// ModelStreamCall invokes a registry stream or an already-resolved API leaf.
// Callback capabilities remain scoped to StreamID and the originating connection.
type ModelStreamCall struct {
	StreamID         string          `json:"streamId"`
	Simple           bool            `json:"simple,omitempty"`
	APIRequest       bool            `json:"apiRequest,omitempty"`
	Fetch            bool            `json:"fetch,omitempty"`
	OnPayload        bool            `json:"onPayload,omitempty"`
	OnResponse       bool            `json:"onResponse,omitempty"`
	TransformHeaders bool            `json:"transformHeaders,omitempty"`
	Model            map[string]any  `json:"model"`
	Request          json.RawMessage `json:"request"`
	// Runtime names the session graph ModelRuntime the stream runs on (CallSessionGraphNew, kind ModelRuntime); empty is the Session's.
	Runtime string `json:"runtime,omitempty"`
}

const MethodModelStreamCallback = "model_stream_callback"

// ModelStreamCallback invokes one advertised callback before its provider boundary proceeds.
type ModelStreamCallback struct {
	StreamID string `json:"streamId"`
	Callback string `json:"callback"`
	Value    any    `json:"value"`
}

// ── OAuth provider bridge (additive, the current subprocess wire) ────────────────────────────
//
// A subprocess extension contributes an OAuth provider by putting a
// ProviderOAuthConfig under the "oauth" key of its ProviderDecl.Config. The host
// builds an ai.OAuthProviderInterface proxy whose methods RPC the oauth_*
// request methods back into the extension; during an in-flight oauth_login the
// extension drives the host login UI with the oauth.cb.* call methods. These are
// new method names on the existing MsgRequest / MsgCall frames: not a new
// message type and not a protocol version bump. An extension built against an
// older SDK never sets the capability flags, so the host never dispatches them.

// ProviderOAuthConfig is the "oauth" sub-object inside a ProviderDecl.Config. It
// carries declarative fields and capability flags only, never functions.
type ProviderOAuthConfig struct {
	Name           string `json:"name"`
	IsSubscription bool   `json:"isSubscription,omitempty"`
	// UsesCallbackServer is Pi's deprecated flag, kept for source compatibility: canonical auth flows ignore it (types.ts:2026), so the host
	// carries the value in the registered config and never runs a callback server for it.
	UsesCallbackServer bool `json:"usesCallbackServer,omitempty"`
	HasLogin           bool `json:"has_login"`
	HasRefresh         bool `json:"has_refresh"`
	HasGetAPIKey       bool `json:"has_get_api_key"`
	// HasModifyModels says the extension implements oauth.modifyModels; the host then runs it with MethodOAuthModifyModels.
	HasModifyModels    bool `json:"has_modify_models,omitempty"`
	HasCredentialStore bool `json:"has_credential_store,omitempty"`
}

// OAuth bridge request methods (host→ext), carried in RequestPayload.Method.
const (
	MethodOAuthLogin             = "oauth_login"              // Args: none.                Result: OAuthCredentialsWire.
	MethodOAuthRefresh           = "oauth_refresh"            // Args: OAuthCredentialsWire. Result: OAuthCredentialsWire.
	MethodOAuthGetAPIKey         = "oauth_get_api_key"        // Args: OAuthCredentialsWire. Result: OAuthAPIKeyResult.
	MethodOAuthModifyModels      = "oauth_modify_models"      // Args: OAuthModifyModelsArgs. Result: OAuthModifyModelsResult.
	MethodOAuthCredentialStatus  = "oauth_credential_status"  // Args: none.                Result: OAuthCredentialStatusResult.
	MethodOAuthStoreCredentials  = "oauth_store_credentials"  // Args: OAuthCredentialsWire. Result: OAuthStoreResult.
	MethodOAuthDeleteCredentials = "oauth_delete_credentials" // Args: none.                Result: OAuthDeleteResult.
)

// OAuth login-callback methods (ext→host), carried in CallPayload.Method. Issued
// by the extension while its login flow is in flight to drive the host UI.
const (
	CallOAuthOnAuth            = "oauth.cb.onAuth"            // Args: OAuthAuthInfoWire.       No result.
	CallOAuthOnDeviceCode      = "oauth.cb.onDeviceCode"      // Args: OAuthDeviceCodeInfoWire. No result.
	CallOAuthOnProgress        = "oauth.cb.onProgress"        // Args: OAuthProgressWire.       No result.
	CallOAuthOnPrompt          = "oauth.cb.onPrompt"          // Args: OAuthPromptWire.         Result: OAuthInputResult.
	CallOAuthOnSelect          = "oauth.cb.onSelect"          // Args: OAuthSelectPromptWire.   Result: OAuthInputResult.
	CallOAuthOnManualCodeInput = "oauth.cb.onManualCodeInput" // Args: none, or a provider object's manual_code AuthPrompt. Result: OAuthInputResult.
)

// OAuthCredentialsWire is the wire shape of OAuth credentials: Pi's complete token object, including provider-owned keys and the exact JavaScript expires value.
type OAuthCredentialsWire = ai.OAuthCredentials

// OAuthAuthInfoWire, OAuthDeviceCodeInfoWire, OAuthProgressWire, OAuthPromptWire,
// OAuthSelectPromptWire, and OAuthSelectOptionWire carry the login-callback
// payloads. The host converts to/from the untagged ai callback types.
type OAuthAuthInfoWire struct {
	URL          string `json:"url"`
	Instructions string `json:"instructions,omitempty"`
}

type OAuthDeviceCodeInfoWire struct {
	UserCode             string  `json:"userCode"`
	VerificationURI      string  `json:"verificationUri"`
	OpenBrowserOnConfirm *bool   `json:"openBrowserOnConfirm,omitempty"`
	CopyCodeOnConfirm    *bool   `json:"copyCodeOnConfirm,omitempty"`
	IntervalSeconds      float64 `json:"intervalSeconds,omitempty"`
	ExpiresInSeconds     float64 `json:"expiresInSeconds,omitempty"`
}

type OAuthProgressWire struct {
	Message string `json:"message"`
}

type OAuthPromptWire struct {
	Message     string `json:"message"`
	Placeholder string `json:"placeholder,omitempty"`
	AllowEmpty  bool   `json:"allowEmpty,omitempty"`
}

type OAuthSelectOptionWire struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type OAuthSelectPromptWire struct {
	Message string                  `json:"message"`
	Options []OAuthSelectOptionWire `json:"options"`
}

// OAuthAPIKeyResult is the reply to MethodOAuthGetAPIKey.
type OAuthAPIKeyResult struct {
	APIKey string `json:"apiKey"`
}

// OAuthModifyModelsArgs is the argument of MethodOAuthModifyModels: Pi's modifyModels(models, credentials) inputs. Models are the chat models' model objects and
// Credentials the stored OAuth credential (the token object with its "type":"oauth" discriminator, as refreshToken and getApiKey receive it).
type OAuthModifyModelsArgs struct {
	Models      json.RawMessage `json:"models"`
	Credentials json.RawMessage `json:"credentials"`
}

// OAuthModifyModelsResult is the reply to MethodOAuthModifyModels: the model objects modifyModels returned.
type OAuthModifyModelsResult struct {
	Models []json.RawMessage `json:"models"`
}

// OAuthInputResult is the reply to a value-returning login callback. Cancel is
// true when the user dismissed the prompt.
type OAuthInputResult struct {
	Value  string `json:"value"`
	Cancel bool   `json:"cancel,omitempty"`
}

// OAuthCredentialStatusResult is the reply to MethodOAuthCredentialStatus.
type OAuthCredentialStatusResult struct {
	Present  bool   `json:"present"`
	AuthType string `json:"authType,omitempty"`
	Source   string `json:"source,omitempty"`
}

// OAuthStoreResult is the reply to MethodOAuthStoreCredentials.
type OAuthStoreResult struct {
	Path string `json:"path"`
}

// OAuthDeleteResult is the reply to MethodOAuthDeleteCredentials.
type OAuthDeleteResult struct {
	Deleted bool `json:"deleted"`
}

// MessageRendererDecl declares a custom message renderer.
type MessageRendererDecl struct {
	CustomType string `json:"custom_type"`
}

// EntryRendererDecl declares a custom session-entry renderer.
type EntryRendererDecl struct {
	CustomType string `json:"custom_type"`
}

// ── Ready (host→ext) ─────────────────────────────────────────────────────────

// ReadyPayload is sent after successful registration. The session name and the active model travel in State (State.Session.SessionName, State.Model), the one snapshot every state_update repeats.
type ReadyPayload struct {
	// Group names the Host whose Session this member serves, unique in the process; a runtime scopes its per-process bookkeeping by it. Absent for a Host that shares no cells. pig additive (D232).
	Group  string            `json:"group,omitempty"`
	Cwd    string            `json:"cwd"`              // Working directory
	Mode   string            `json:"mode,omitempty"`   // Run mode: tui|rpc|json|print (ctx.mode)
	Width  int               `json:"width"`            // Terminal width
	Height int               `json:"height,omitempty"` // Terminal height (0 if unavailable)
	Models []json.RawMessage `json:"models,omitempty"` //portlint:allow emptydrop PiG-only ready member (the complete registry snapshot for a runtime that declared WantsModelRegistry); absent and [] both give the Node runtime an empty catalog (runtime.mjs replaceModels → catalogOf)
	Theme  json.RawMessage   `json:"theme,omitempty"`  // Current theme data
	State  *StatePayload     `json:"state,omitempty"`  // Initial extension-host state snapshot
	// SourceInfo is the provenance the loader stamped on this extension (path, source, scope, origin, baseDir): upstream's extension.sourceInfo, which ExtensionRunner.getExtensionPaths reads. Absent when the host holds none.
	SourceInfo *extension.SourceInfo `json:"sourceInfo,omitempty"`
	// ChildSessionDepth is the session nesting depth (0 for top-level, 1 for a child, etc.) and MaxChildSessionDepth is the ceiling.
	ChildSessionDepth    int `json:"childSessionDepth,omitempty"`
	MaxChildSessionDepth int `json:"maxChildSessionDepth,omitempty"`
}

// StatePayload is the host's view of state visible to extensions through
// the upstream-faithful synchronous getters (pi.getThinkingLevel(),
// ctx.isIdle(), etc.). The context usage is not state: Pi computes it live from the branch, so ctx.getContextUsage() is a host call. The tool registry is not state:
// pi.getAllTools() and pi.getActiveTools() are host calls, so a registration
// costs the SDK nothing in the size of the registry. It is
// sent with [ReadyPayload] at startup and re-sent via "state_update"
// notifies whenever the host knows it has changed.
// Order: the ready payload is a connection's first state. The Host writes no state_update to a connection before its ready (Conn.withholdState), and pushes a change the ready's snapshot missed right after it. An SDK that reads a state_update before the ready applies it before the ready's snapshot and goes on loading.
// State fields carry explicit empty/null values so a snapshot clears prior values; session log pages remain incremental. A state_update omits commands and systemPromptOptions while the recipient already holds them byte for byte; the ready state always carries them.
type StatePayload struct {
	// Commands is the wire form of the slash-command catalog ([]CommandInfo),
	// pre-encoded so the host can omit it from a state_update whose recipient already holds it.
	Commands      json.RawMessage `json:"commands,omitempty"`
	ThinkingLevel string          `json:"thinkingLevel"`
	// Model is the active model object, null for a bound Session with no model. It is omitted while the host has no model source bound, so a replica keeps the value unknown and asks the host.
	Model               any                        `json:"model,omitempty"`
	ScopedModels        []scopedModelSnapshot      `json:"scopedModels"`
	Session             *SessionStatePayload       `json:"session,omitempty"`
	IsIdle              bool                       `json:"isIdle"`
	ProjectTrusted      bool                       `json:"projectTrusted"`
	HasPendingMessages  bool                       `json:"hasPendingMessages"`
	SystemPrompt        string                     `json:"systemPrompt"`
	SystemPromptOptions json.RawMessage            `json:"systemPromptOptions,omitempty"`
	Flags               map[string]json.RawMessage `json:"flags"`
	HasUI               bool                       `json:"hasUI"`
	// Frontend reports that a D91 frontend session draws the interactive
	// mode (D107): the Node runtime derives views only then, and SDKs send
	// frontend-only view annotations only then.
	Frontend   bool               `json:"frontend,omitempty"`
	FooterData *FooterDataPayload `json:"footerData,omitempty"`
	// Settings is the effective settings object behind pi.getSettings() (global and project merged, with overrides).
	Settings json.RawMessage `json:"settings,omitempty"`
	// McpServers is every server registered by extensions, behind pi.getMcpServers().
	McpServers []extension.RegisteredMcpServer `json:"mcpServers"`
	// Always serialized: an emptied editor must clear the replicated value
	// rather than leave the previous text in place.
	EditorText    string         `json:"editorText"`
	ToolsExpanded bool           `json:"toolsExpanded"`
	AllThemes     []themeMetaDTO `json:"allThemes"`
	// TerminalCapabilities is the host terminal's resolved capabilities
	// (detection plus settings overrides). The Node runtime seeds pi-tui's
	// capability cache with it, so Pi's Markdown renders links as the host
	// terminal supports them.
	TerminalCapabilities *TerminalCapabilitiesPayload `json:"terminalCapabilities,omitempty"`
	// Theme is the host's active theme as extensions see it (ctx.ui.theme):
	// its name, foreground and background escape sequences by token, and
	// whether chalk styles draw. The Node runtime's theme helpers
	// (getSelectListTheme, highlightCode, keyHint, ...) color with it.
	Theme any `json:"theme,omitempty"`
	// Keybindings is Pi's keybinding table as the host resolved it: every
	// tui.* and app.* definition with the user's keybindings.json overrides.
	// The Node runtime installs it as pi-tui's keybindings manager, the one
	// Pi hands editor and custom-component factories and sets globally.
	Keybindings any `json:"keybindings,omitempty"`
	// UIAbilities (D614) is what the attached client draws; absent when none is attached, so an extension cannot mount.
	// Every state is a full snapshot, so an absent value clears it.
	UIAbilities *uiview.ClientAbilities `json:"uiAbilities,omitempty"`
}

// TerminalCapabilitiesPayload mirrors pi-tui's TerminalCapabilities.
type TerminalCapabilitiesPayload struct {
	Images     string `json:"images,omitempty"` // "kitty", "iterm2", or empty for none
	TrueColor  bool   `json:"trueColor"`
	Hyperlinks bool   `json:"hyperlinks"`
}

// themeMetaDTO mirrors extension.ThemeMeta on the wire. The Node runtime
// answers ui.getAllThemes and ui.getTheme synchronously, so the theme list
// travels with the state snapshot rather than as a call.
type themeMetaDTO struct {
	Name string `json:"name"`
	Path string `json:"path,omitempty"`
}

// FooterDataPayload carries the data behind upstream's
// ReadonlyFooterDataProvider (footer-data-provider.ts:387), the third argument
// handed to a ui.setFooter factory.
type FooterDataPayload struct {
	GitBranch              string            `json:"gitBranch,omitempty"`
	ExtensionStatuses      map[string]string `json:"extensionStatuses,omitempty"`
	AvailableProviderCount int               `json:"availableProviderCount"`
}

// SessionStatePayload mirrors the synchronous sessionManager getters exposed
// to TS extensions (session id/name/file, current leaf, branch, full entry
// list). Branch/Entries carry raw session-entry objects serialized from the
// host session file.
type SessionStatePayload struct {
	SessionID   string `json:"sessionId,omitempty"`
	SessionName string `json:"sessionName"`
	SessionFile string `json:"sessionFile"`
	LeafID      string `json:"leafId"`
	// EntriesAppended carries only the next bounded page after this extension's
	// cursor. EntryCount is the cursor after applying the page. When
	// EntriesRemaining is true, the host sends another ordered state update.
	EntriesAppended  []json.RawMessage `json:"entriesAppended,omitempty"`
	EntryCount       int               `json:"entryCount"`
	EntriesRemaining bool              `json:"entriesRemaining,omitempty"`
	// MessageEntries names, for the entries message_end persisted since the last push, the sequence the message_end request carried for each (RequestPayload.MessageSeqs). A Node runtime that kept the object a handler held for that sequence gives the entry that object, as Pi's entry holds the event's own message. They ride on every push, whether or not the runtime has the log: a runtime that reads the session file later binds the entries it finds there by id.
	MessageEntries []sessionentry.MessageSeq `json:"messageEntries,omitempty"` //portlint:allow emptydrop a PiG-only frame field; absent means no entry was persisted since the last push
	// Info carries the session manager facts the log does not hold: the
	// header, cwd, session directory, and whether the session persists
	// (upstream getHeader, getCwd, getSessionDir, isPersisted,
	// usesDefaultSessionDir).
	Info json.RawMessage `json:"info,omitempty"`
}

// ── Request (host→ext) ───────────────────────────────────────────────────────

// RequestPayload carries a host request that expects a response.
type RequestPayload struct {
	Method     string          `json:"method"` // "tool_call", "event", "command", "shortcut", "render_message", "render_entry", "render_tool"
	Tool       string          `json:"tool,omitempty"`
	Event      string          `json:"event,omitempty"`
	HandlerID  int             `json:"handler_id,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"` // For tool_call: unique ID
	Args       json.RawMessage `json:"args,omitempty"`         // Tool args or event payload
	// Batch, on tool_call, names the parallel batch the call belongs to: the same value for every call of one assistant message's batch, absent for a call of a sequential batch or one a tool makes inside its own. A runtime that runs each request on a thread of its own orders only the calls of one batch (Pi's single thread orders a batch's calls, not the calls of other sessions).
	Batch string `json:"batch,omitempty"`
	// ChildSession, on tool_call and tool_prepare_arguments, names the child agent session (CallChildSessionCreate) whose customTools define Tool: the tool is the one that session was created with, not one the extension registered. Absent, Tool is a registered tool.
	ChildSession string `json:"child_session,omitempty"`
	// ToolCallIndex, on tool_call, is the call's position among the tool calls of the assistant message that issued it (its batch). Absent for a call no assistant message issued (a nested executeTool call).
	ToolCallIndex *int `json:"tool_call_index,omitempty"`
	// MessageSeqs, on message_start, message_end, turn_end and agent_end, numbers the messages the event carries, in the order the event holds them (message_start and message_end have one, turn_end has its message and then its tool results, agent_end its messages): the sequence the session gave each, 0 for a message Pi shares no object for. The same message has the same number in every event and in SessionStatePayload.MessageEntries, so a Node runtime hands each handler the one object Pi's handlers share (agent-session.ts appendMessage stores the message object message_end carried).
	MessageSeqs []uint64 `json:"message_seqs,omitempty"` //portlint:allow emptydrop a PiG-only frame field; absent means no message of the event is shared
	// SignalTimeoutMS, on oauth_refresh, tells a runtime whose refresh callback receives an AbortSignal that the signal is AbortSignal.timeout(SignalTimeoutMS) alone: the caller's cancellation never reaches it, as in Pi's refreshStoredOAuthCredential (auth/resolve.ts). Absent, the signal follows the request's cancellation.
	SignalTimeoutMS *float64 `json:"signal_timeout_ms,omitempty"`
	// SignalAborted, on a session_before_compact or session_before_tree event, reports that the event's AbortSignal had already aborted when the host dispatched the handler: Pi's runner awaits every handler of those events with event.signal aborted (runner.ts emit), so a handler dispatched after the abort starts with event.signal.aborted true. When the signal ends while the handler runs, the host sends a signal-only cancel (CancelPayload.SignalOnly) and keeps waiting for the reply, as Pi keeps the handler's result. On tool_call it reports that the call's context had ended when the call reached the host (a direct call of the tool, or an abort that lands after the agent's gate): Pi runs tool.execute with an aborted signal, so the tool starts with signal.aborted true and its host calls run; the signal-only cancel follows the request, and D111's grace period runs from the abort.
	SignalAborted bool `json:"signal_aborted,omitempty"`
	// OwnSignal, on tool_call, reports a nested call that runs with the signal its caller passed in options.signal: the tool's signal parameter is that signal, not the run's.
	OwnSignal bool `json:"own_signal,omitempty"`
	// ExecuteID, with OwnSignal, names the executeTool call of the same connection that made this nested call, so its runtime can hand the tool the very signal object its caller passed.
	ExecuteID string `json:"execute_id,omitempty"`
	// Stream, on a message_update or tool_execution_update event, says the payload is one of a numbered sequence on this connection: a request with Args is a keyframe the runtime keeps, a request without Args applies Stream.Ops to the payload numbered Stream.Base. The runtime hands the handler the full event either way.
	Stream *EventStream `json:"stream,omitempty"`
	// encodedArgs marks Args as json.Marshal output that nothing writes after the request is sent: the frame carries those bytes as they are, without the encoder's second pass over them (encodedFrame).
	encodedArgs bool
}

// EventStream numbers the payloads of one connection's message_update and tool_execution_update events and carries the operations that turn the previous one into the next. An operation is {"op":"set"|"append","path":[...],"value":...}: set writes the value at the path (an object key, or an array index no further than the array's length), append adds the string value to the string at the path. A path element is an object key or an array index; an empty path is the whole payload. Members keep the order the full payload would have: set creates a new key last.
//
// A payload belongs to the sequence named by the event and Key: message_update has one sequence, and tool_execution_update has one for each toolCallId, which Key carries, so parallel tools that interleave their updates each send only what changed. Seq and Base number the payloads of one sequence. Evict names sequences of the same event whose payloads the runtime drops once it applied this frame: the host keeps a bounded number and releases the least recently updated, so a runtime's memory is bounded; the next frame of an evicted sequence is a keyframe.
type EventStream struct {
	Seq   uint64          `json:"seq"`
	Base  uint64          `json:"base,omitempty"`
	Ops   json.RawMessage `json:"ops,omitempty"`
	Key   string          `json:"key,omitempty"`
	Evict []string        `json:"evict,omitempty"` //portlint:allow emptydrop a PiG-only frame field (D112 bounded cache); Pi has no such frame
}

// RequestWithSession (host→ext) runs the withSession callback that a newSession, fork or switchSession call registered under WithSessionArgs.Handle. The call's args name that handle in their withSession field. The host sends it after the replacement Session is bound and before the call returns, as Pi's finishSessionReplacement awaits withSession (agent-session-runtime.ts:187-194). Host calls whose parent is this request act on the replacement Session; the response settles the callback, and its error rejects the call.
const RequestWithSession = "with_session"

// RequestSetup (host→ext) runs the setup callback of a newSession call that named it under SetupArgs.Handle in its setup field (types.ts:411, agent-session-runtime.ts:254-257). The host sends it after the replacement Session is bound and before the withSession callback runs. Host calls whose parent is this request act on the replacement Session: sessionRead reads its SessionManager and sessionWrite appends to it (SessionManager.appendMessage, appendCustomEntry, appendCustomMessageEntry, appendSessionInfo, appendModelChange, appendThinkingLevelChange, appendLabelChange). The response settles the callback, and its error rejects the newSession call.
const RequestSetup = "setup"

// SetupArgs carries the setup callback handle.
type SetupArgs struct {
	Handle string `json:"handle"`
}

// WithSessionArgs carries the callback handle and the replacement Session's ready payload. A runtime that answers context getters from local state answers the replacement context from Ready.
type WithSessionArgs struct {
	Handle string        `json:"handle"`
	Ready  *ReadyPayload `json:"ready"`
}

// NotifyInvalidate (host→ext) carries the stale message after the host invalidated the extension's Session. A runtime that answers pi or ctx members locally throws InvalidateArgs.Message from them afterwards, as Pi's runner.invalidate makes them throw (runner.ts:679-690).
const NotifyInvalidate = "invalidate"

// InvalidateArgs is the NotifyInvalidate argument. Ack, when it is not zero, asks a Node runtime to answer with NotifyInvalidateAck once it has applied the invalidation; it numbers such frames of one connection.
type InvalidateArgs struct {
	Message string `json:"message"`
	Ack     uint64 `json:"ack,omitempty"`
}

// NotifyInvalidateAck (Node runtime→host) says the runtime applied the NotifyInvalidate frame whose Ack is Seq: the members of a captured pi or ctx that it answers locally throw the stale message from here on, and every call it made before is on the wire ahead of the ack. Pi's runner.invalidate() is synchronous, so the old ctx is stale before reload() goes on to load the settings and the extensions (agent-session.ts:3825-3826); a reload waits for this ack at the same point (Host.supersedeGenerations). The args are InvalidateAckArgs.
const NotifyInvalidateAck = "invalidate_ack"

// InvalidateAckArgs carries NotifyInvalidateAck.
type InvalidateAckArgs struct {
	Seq uint64 `json:"seq"`
}

// NotifyReloadStarted (host→ext) tells a running generation that Host.Reload has begun, before the host writes the replacement generations' admissions to the process's control channel. In print and JSON mode a Node runtime that answered a prompt's last call or session_shutdown waits in place for the host's next step (Pi's print mode continues without an event-loop turn); this notification is that step for a reload, so the runtime returns to its event loop, which reads the admissions. It carries no arguments and changes no state. The host sends it only to a Node runtime: the Go, Rust and Python SDKs have no such wait.
const NotifyReloadStarted = "reload_started"

// NotifyTimerDefer (host→Node runtime) says whether the runtime must hold the timer and immediate callbacks it would run (D189): Pi runs the microtasks of a stdin command and its response before any timer, so a callback that fires while a command runs waits for the response, and the host cannot hold such a callback's calls because the runtime may wait for their answers. The args are TimerDeferArgs. The frame precedes every request the host sends for the command, so the runtime holds the callbacks before its handlers run.
const NotifyTimerDefer = "timer_defer"

// TimerDeferArgs carries NotifyTimerDefer. Seq numbers the frames of one connection; the runtime answers each with NotifyTimerDeferAck.
type TimerDeferArgs struct {
	On  bool   `json:"on"`
	Seq uint64 `json:"seq"`
}

// NotifyTimerDeferAck (Node runtime→host) says the runtime applied the NotifyTimerDefer frame numbered Seq: its timer and immediate callbacks follow the hold from here on, and every call it made before the ack is already on the wire ahead of it. The host arms a stdin command's hold and waits for this ack before it dispatches the command's first event, so no extension code of the command runs before the hold (Turns.Arm). The args are TimerDeferAckArgs.
const NotifyTimerDeferAck = "timer_defer_ack"

// TimerDeferAckArgs carries NotifyTimerDeferAck.
type TimerDeferAckArgs struct {
	Seq uint64 `json:"seq"`
}

// NotifyLoopTurned (Node runtime→host, then host→ext) tells the host that a handler yielded to its process's event loop, and the host tells every other Node process. Pi runs every extension on one event loop, so while one extension's handler awaits a timer, I/O or a child process, the callbacks another extension queued run, with a live ctx, before that handler resumes. In print and JSON mode a Node runtime sends it when a request's turn window closes with the request unanswered: after the handler's synchronous run and microtasks, once the short host calls Pi settles in microtasks have settled. The Conn read loop hands it to the host before it reads any later frame of the connection, such as that handler's response, and the host queues it on every connection of every other Node process, so each one reads it before anything the host sends after that response, such as invalidate. A Node runtime waiting for the host's next step after a prompt's last call or session_shutdown takes it as that step, and delivers the frames that follow it only after the immediates it had queued have run. Its LoopTurnArgs number the turn: the sender numbers its own, and the host numbers each turn it forwards. From the closing phase of the event-loop iteration that sent it, the sender's process stays in the turn until the host answers NotifyLoopTurnTaken, so a handler that awaits a timer or I/O resumes only after the other processes ran what Pi's loop runs first, however the OS schedules them. It changes no state; the Go, Rust and Python SDKs, which have no such wait, ignore it.
const NotifyLoopTurned = "loop_turned"

// NotifyLoopTurnTaken (Node runtime→host, then host→the turn's sender) reports that a forwarded NotifyLoopTurned was taken, with the LoopTurnArgs of the copy it answers. A runtime that was waiting for the host's next step takes the turn once the immediates and the timers due that it had queued before the turn have run; any other runtime takes it on arrival. When every connection the host forwarded the turn to took it or closed, the host sends NotifyLoopTurnTaken with the sender's own number to the sender, which then lets its handler resume; a turn with no recipient is taken at once. A request for the sender's process or its connection's close also ends that wait. The host sends it only to a Node runtime.
const NotifyLoopTurnTaken = "loop_turn_taken"

// LoopTurnArgs numbers one loop turn (NotifyLoopTurned, NotifyLoopTurnTaken, RequestEventLoopTurn, NotifyEventLoopTurned).
type LoopTurnArgs struct {
	Turn uint64 `json:"turn"`
}

// RequestEventLoopTurn (host→Node runtime) asks a Node process for one turn of its event loop after a tool the host ran outside it. Pi runs the tool on the extensions' event loop, so the immediates a tool_call handler queued, and the input a sendUserMessage among them started, run before tool_result (agent-session.ts:1968-2000). The runtime answers after one setImmediate, sending NotifyEventLoopTurned with the request's LoopTurnArgs first. The host sends it only to a Node runtime.
const RequestEventLoopTurn = "event_loop_turn"

// NotifyEventLoopTurned (Node runtime→host) reports that the process took the turn RequestEventLoopTurn asked for. The host applies the calls the connection sent before it, as it does for a request_state report, before the turn counts as taken.
const NotifyEventLoopTurned = "event_loop_turned"

// NotifyToolWindowSettled (host→Node runtime) tells a runtime that reported a tool_call request's handler blocked on something that is not a host call (RequestStatePayload
// blocked, external_io) that the edit and write calls waiting for the request's start window registered in the file mutation queue. Pi registers them before the handler's next
// call, so the runtime holds that request's next fileMutation.enter until it arrives. Args carry {"request_id": ...}. The host sends it only to a runtime that sent the report.
const NotifyToolWindowSettled = "tool_window_settled"

// TerminalInputArgs carries an ordered input and the UI values visible before its listener runs. Data and EditorText preserve UTF-16 units using WTF-8 in Go and surrogate escapes in JSON. Runtimes with synchronous local UI getters refresh those values before invoking the listener; host-query SDKs read the same live UI through their existing calls.
type TerminalInputArgs struct {
	Data          string `json:"data"`
	EditorText    string `json:"editorText"`
	ToolsExpanded bool   `json:"toolsExpanded"`
}

// ── Response (ext→host) ──────────────────────────────────────────────────────

// BoundaryEventResultPayload is the current-wire result for turn_end and
// agent_before_settle. Entries is the complete replacement proposal; pointers
// preserve an omitted field from an explicit empty list or false continuation.
type BoundaryEventResultPayload struct {
	Entries  *json.RawMessage `json:"entries,omitempty"`
	Continue *bool            `json:"continue,omitempty"`
}

// BeforeAgentStartResponsePayload carries per-run mutations even when a handler fails. SelectedTools retains the untyped value until the handler chain ends: non-string entries cannot name registered tools, and null rejects prompt admission. Options is the handler's whole options object; the host applies every field except sections and selectedTools from it. Result carries the handler's ordinary message/systemPrompt result.
type BeforeAgentStartResponsePayload struct {
	Sections      ai.OrderedSections `json:"_pigPromptSections"`
	SelectedTools json.RawMessage    `json:"_pigPromptSelectedTools"`
	Options       json.RawMessage    `json:"_pigPromptOptions"`
	Result        json.RawMessage    `json:"_pigPromptResult"`
}

// ToolCallResponsePayload is the result of a tool_call handler. Input is the event's input when the handler left it different from the one it received; an omitted Input means the handler made no edit. Result is the handler's ordinary block result. Any other member is an error: a reply in another shape would otherwise decode as no result and lose a block.
type ToolCallResponsePayload struct {
	Input json.RawMessage `json:"_pigToolCallInput"`
	// EventInput is event.input when the handler assigned a new object to it instead of editing the one it received; the next handlers receive it and the tool does not.
	EventInput json.RawMessage `json:"_pigToolCallEventInput"`
	Result     json.RawMessage `json:"_pigToolCallResult"`
}

func (p *ToolCallResponsePayload) UnmarshalJSON(data []byte) error {
	type toolCallResponsePayload ToolCallResponsePayload
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var decoded toolCallResponsePayload
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*p = ToolCallResponsePayload(decoded)
	return nil
}

// EventResponsePayload is the result of an extension's message_start, message_end, turn_end or agent_end handler, from every SDK (turn_end's reply carries it beside its boundary members). Edits are the messages of the event the handler left different from the ones it received (an in-place edit, which Pi's later handlers, the saved entry and the next provider request all hold), each at its position in the event's list of messages; an omitted Edits means the handler made no edit. Result is the handler's ordinary result. Any other member is an error.
type EventResponsePayload struct {
	Edits  []EventEdit     `json:"_pigEventEdits"`
	Result json.RawMessage `json:"_pigEventResult"`
}

func (p *EventResponsePayload) UnmarshalJSON(data []byte) error {
	type eventResponsePayload EventResponsePayload
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var decoded eventResponsePayload
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*p = EventResponsePayload(decoded)
	return nil
}

// EventEdit is one message of an event as a handler left it: At is its position in the messages the event holds (message_start and message_end: 0; turn_end: 0 for the assistant message, then the tool results; agent_end: the index in messages) and Message the message. It has no decoder of its own: the reply's strict decode reaches its members, and applyEventEdits refuses an entry that names no position or no message object.
//
// The second form names a member of the event itself: {"member":"note","value":<json>} assigns it and {"member":"note","deleted":true} removes it (a top-level member of message_start, message_update, turn_start, agent_start or agent_end that a handler added, reassigned or deleted; see [extension.EventMember]). An entry is of one form: an entry with At or Message and Member, Value or Deleted is refused.
type EventEdit struct {
	At      *int            `json:"at"`
	Message json.RawMessage `json:"message"`
	Member  string          `json:"member"`
	Value   json.RawMessage `json:"value"`
	Deleted bool            `json:"deleted"`
}

// isMemberEntry tells whether the entry is of the second form (it names a member, or carries a member's value or deletion).
func (e EventEdit) isMemberEntry() bool { return e.Member != "" || len(e.Value) > 0 || e.Deleted }

// memberEvent tells whether a handler's edit of a top-level member of the event is carried: the events a Pi handler shares one object across handlers for (runner.ts emit) whose own members are not messages the entry holds.
func memberEvent(event string) bool {
	switch event {
	case "message_start", "message_update", "turn_start", "agent_start", "agent_end":
		return true
	}
	return false
}

// ToolResultResponsePayload is the result of an extension's tool_result handler, from every SDK. Edits names the members of the event the handler left different from the ones it received and, of those, the ones it edited in the object it received (see [extension.ToolResultEdits]); an omitted Edits means the handler made no edit. Result is the handler's ordinary result. Any other member is an error.
type ToolResultResponsePayload struct {
	Edits  *ToolResultEditsPayload `json:"_pigToolResultEdits"`
	Result json.RawMessage         `json:"_pigToolResultResult"`
}

// ToolResultEditsPayload is the members a tool_result handler changed, as ToolResultEventResult holds them (Members), and which of them are edits to the object the handler received (Shared).
type ToolResultEditsPayload struct {
	Members extension.ToolResultEventResult `json:"members"`
	Changed []string                        `json:"changed"`
	Shared  []string                        `json:"shared"`
}

func (p *ToolResultResponsePayload) UnmarshalJSON(data []byte) error {
	type toolResultResponsePayload ToolResultResponsePayload
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var decoded toolResultResponsePayload
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*p = ToolResultResponsePayload(decoded)
	return nil
}

// ResponsePayload is the extension's reply to a request. For tool_call, Result carries a [ToolCallResponsePayload]. For agent_before_settle and turn_end,
// Result carries {_pigBoundaryEntries, _pigBoundaryResult}: the mutated input
// draft list and the explicit handler result. Mutations also accompany Error;
// the host applies them before surfacing the error and ignores the explicit result.
type ResponsePayload struct {
	Result json.RawMessage `json:"result,omitempty"` // Tool result, event result, etc.
	Error  *ErrorInfo      `json:"error,omitempty"`  // Non-nil on failure
}

// ErrorInfo carries structured error information.
type ErrorInfo struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	// Stack is the thrown error's own stack when the extension runtime has
	// one (a JavaScript `err.stack`). Hosts report it as upstream reports
	// `ExtensionError.stack`.
	Stack string `json:"stack,omitempty"`
	// ShellExit is set on the error of a local shell command (Pi's createLocalBashOperations().exec) that timed out after its shell had already exited, so the
	// tool was only still waiting for background processes that held the output pipes (Pi's ShellTimeoutError.shellExit). The host sets it on the error reply of
	// builtinTool.localExec, and an SDK sets it on the error response of user_bash_exec when the error its exec raised is the one its local operations returned,
	// unchanged. Message is then "timeout:<seconds>". It is omitted otherwise.
	ShellExit *ShellExitInfo `json:"shellExit,omitempty"`
	// Details carries optional structured error details (for example from PrepareArgumentsError).
	Details json.RawMessage `json:"details,omitempty"`
	// closedByHost is set only on the answer a Conn makes up for a request still pending when the host closed the connection (Close, Retire): the extension did not give it, so it is no failure of the handler. It is neither sent nor read on the wire, and a copy of the value outside this process loses it, which is right: only the host's callers classify it (managedExt.answerError).
	closedByHost bool
}

// ShellExitInfo is Pi's `shellExit`: the shell's own exit code and the seconds it ran, rounded to a tenth as Pi rounds them (Math.round(ms / 100) / 10).
type ShellExitInfo struct {
	ExitCode     int     `json:"exitCode"`
	AfterSeconds float64 `json:"afterSeconds"`
}

// errorInfoOf is the wire error of err: its message, and the shell's exit when err is the local shell backend's timeout after the shell had exited.
func errorInfoOf(err error) *ErrorInfo {
	info := &ErrorInfo{Message: err.Error()}
	var timeout *tools.ShellTimeoutError
	if errors.As(err, &timeout) && timeout.ShellExit != nil {
		info.ShellExit = &ShellExitInfo{ExitCode: timeout.ShellExit.ExitCode, AfterSeconds: timeout.ShellExit.AfterSeconds}
	}
	return info
}

func (e *ErrorInfo) ToError() error {
	if e == nil {
		return nil
	}
	if timeout, ok := strings.CutPrefix(e.Message, "timeout:"); ok && e.Code == "" && e.ShellExit != nil {
		// Pi's bash tool tells the error of its local backend by class, and the error an extension's exec rethrows unchanged is that error.
		return &tools.ShellTimeoutError{Timeout: timeout, ShellExit: &tools.ShellExit{ExitCode: e.ShellExit.ExitCode, AfterSeconds: e.ShellExit.AfterSeconds}}
	}
	message := e.Message
	if e.Code != "" {
		message = fmt.Sprintf("[%s] %s", e.Code, e.Message)
	}
	return &remoteError{message: message, stack: e.Stack, details: e.Details}
}

// remoteError is an error an extension process returned. It carries the
// extension's own stack for [extension.ErrorStack] and optional structured details
// for [agent.DetailedError].
type remoteError struct {
	message string
	stack   string
	details json.RawMessage
}

func (e *remoteError) Error() string      { return e.message }
func (e *remoteError) ErrorStack() string { return e.stack }
func (e *remoteError) ToolResultDetails() any {
	if len(e.details) == 0 {
		return nil
	}
	return orderedjson.Value(e.details)
}

// ── Notify (bidirectional) ───────────────────────────────────────────────────

// NotifyPayload carries a fire-and-forget notification. The host-only runtime_input_end notification, sent only to a Node runtime, removes stdin as a Node keepalive and releases each command's suspension: a command's request_state suspended is sent only after it, as a re-evaluation of the command's closed window (a command that started or finished a host call since its window closed gets a fresh window). After it, a Node process reports when its event loop drained, without arguments, on each connection it hosts, and the host applies runtime_drained and runtime_quit_yield to the process after every connection it holds for that process reported or closed. runtime_drained reports a still-pending quit handler whose event loop drained: Pi's exit when its loop empties, which takes the host's loop-drain checkpoint. runtime_commands_drained reports, from a process with no pending quit handler, that its event loop drained with an unanswered command it had not reported: the process cannot answer the commands whose started request_state precedes the report on each connection, and the host does not end. A command read after a report is reported again if the loop drains with it unanswered. runtime_quit_yield reports a post-disposal boundary that suspended beyond its immediately fulfilled continuations: Pi's exit at the stdout flush, which applies the flush checkpoint. Command suspension travels as request_state, after runtime_input_end. None completes an extension request. runtime_commands_drained is also the report of a Node process that has nothing unanswered: after runtime_input_end, and never before it, every Node process reports each time its event loop drained, whatever it has left unanswered, so that the host can tell a process that holds a timer, a socket or a child process from one that holds nothing (Pi's one event loop holds them for every extension; Host.evaluateLoopDrain). The report carries no arguments; a request the host sent that crossed it is not covered by it, and the process reports again after it ran.
type NotifyPayload struct {
	Method string          `json:"method"` // e.g. "width_change", "widget_invalidate"
	Args   json.RawMessage `json:"args,omitempty"`
}

// NotifyLoadFailed (ext→host) takes the place of the register handshake
// when an extension's module or factory throws: the Node runtime reports its
// loader's error, as Pi's loader words it, and closes. Args is a
// FactoryLoadError.
// NotifyToolPartialArgs (host→ext) delivers fire-and-forget coalesced partial JSON tool arguments
// during assistant streaming to tools that opted in via StreamsPartialArgs.
const NotifyToolPartialArgs = "tool_partial_args"

const NotifyLoadFailed = "load_failed"

// FactoryLoadError is an extension's own report that it failed to load.
// Message is Pi's loader error ("Failed to load extension: <message>", or the
// missing-factory message); Stack is the thrown error's stack. Phase is
// LoadPhaseImport when the module failed before its factory was called and
// LoadPhaseFactory once the factory ran.
type FactoryLoadError struct {
	Message string `json:"error"`
	Stack   string `json:"stack,omitempty"`
	Phase   string `json:"phase,omitempty"`
}

// Load phases of a FactoryLoadError.
const (
	LoadPhaseImport  = "import"
	LoadPhaseFactory = "factory"
)

func (e *FactoryLoadError) Error() string      { return e.Message }
func (e *FactoryLoadError) ErrorStack() string { return e.Stack }

// RequestProviderStream invokes a legacy streamSimple callback. Native Provider objects retain their provider_stream method/params carrier.
const RequestProviderStream = "provider_stream_simple"

// NotifyProviderStreamEvent carries ordered assistant events before the final request response.
const NotifyProviderStreamEvent = "provider_stream_event"

// NotifyToolUpdate (ext→host) carries a tool's partial result while its
// tool_call request runs, as upstream's onUpdate(partialResult) does. The host
// delivers it to the running tool in frame order, before the final response.
const NotifyToolUpdate = "tool_update"

// ToolUpdatePayload is the NotifyToolUpdate argument. Result has the shape of
// a ToolResult.
type ToolUpdatePayload struct {
	RequestID string          `json:"request_id"`
	Result    json.RawMessage `json:"result"`
}

// CallYield (ext→host) is the explicit yield of a thread-based SDK (ctx.Yield, and ctx.Sleep before it waits): the handler of the request that made it
// stands where Pi's code writes `await`, so the hold a triggering send set (sync_run_hold.go) ends and later reads of isIdle are live. Args are empty, the
// result is empty. A runtime with an event loop needs no such call: it reports its first microtask checkpoint (NotifyHandlerYielded).
const CallYield = "yield"

// NotifyHandlerYielded (ext→host) tells the host that the code that sent a message, a handler or a timer's or an I/O callback, awaited or
// returned control to the runtime's event loop. The send carried the token in its yield_token argument: a triggering sendMessage, and a sendUserMessage that names no delivery. A runtime with an event
// loop sends it from the first microtask checkpoint after the send, because the host cannot see an await. For a sendMessage it comes only after the host answered the send, and
// the host then answers isIdle from the Session again (sync_run_hold.go); a sendUserMessage is not awaited, so the host first applies the calls queued before the report. The host makes the held
// failure report of the sends of that token at the report (sync_run_report.go). A thread-based SDK does not send it: its handler yields in a call whose
// upstream API returns a Promise, or when it returns.
const NotifyHandlerYielded = "handler_yielded"

// HandlerYieldedPayload is the NotifyHandlerYielded argument.
type HandlerYieldedPayload struct {
	Token string `json:"token"`
}

// NotifyReportError (ext→host) is Pi's `runtime.reportError` (types.ts ExtensionRuntimeState.reportError, Pi 18e99051be24): an error the extension raised where no
// host request is waiting to carry it, reported as one of that extension's errors like the error of a pi.on handler. The extension path comes from the
// connection and the host fills in the rest of the ExtensionError. The notification is fire-and-forget (like NotifyEventsQuiesce).
//
// Order (pig additive; Pi's reportError is synchronous): Pi reports a handler's error inside the handler and answers the request whose handler it was after
// the handler returned, so an error reaches the runner's error listeners before that request's response does (loader.ts:537-549, runner.ts:749-753,
// agent-session.ts:2172-2178), and a rejection after an await before the emitter's later microtasks (event-bus.ts:15-27). The host's loop applies a
// notification off the read loop, which routes a response straight to its waiter and counts a quiesce (NotifyEventsQuiesce, the realm's microtask
// checkpoint that releases the emitter) itself, so either could overtake the report written before it on the same socket. The read loop therefore
// counts the reports it has passed to the host's loop and the loop has not applied (reportOrder), and queues behind them the response of a request that
// was in flight when it read the report and the quiesce of an emission that existed then; the host's loop acts on them once it applied the report. This
// is host-internal state of the read loop (Envelope.held, the report's emission mark): nothing of it is on the wire. A request the host sent after the
// report was read, and the quiesce of an emission created after it, are never queued behind it: the error listener the report is applied to may call the
// extension or emit and wait for the answer, which would wait for the listener. A queued frame is acted on when its report was applied; when the
// connection ends (the emission forgets the connection, hostEventBus.closed, so the emitter's settle goes on); when the process is restarted (the old
// connection ends, and the new one has an order of its own); and when the run is cancelled (the emitter's events.settle call returns its context's error).
// The order is kept per connection; the report of a listener that runs inside another extension's emit travels on the connection of that emit's extension
// (ReportErrorPayload.Extension).
//
// The rule for an error is one: an error of a host-initiated call travels in that call's response, and one raised with no request to answer is reported
// with this notification. Every handler of the Go, Python, Rust and Lisp SDKs runs inside the host's events.dispatch request, so its failure is that
// request's error response (ResponsePayload.Error with Message and Stack) and no SDK of them sends this notification. Node's pi.events handler can run with no
// request to answer: the single Node realm keeps Pi's in-heap emitter and the host never dispatches to it, and a handler's rejection after its await comes
// after the dispatch response was written; the Node runtime sends this notification for those. The host drops it as it drops a failed dispatch response:
// when no runner reports yet, when the runner is stale, and for a generation a reload replaced.
const NotifyReportError = "report_error"

// ReportErrorPayload is the NotifyReportError argument: ExtensionError.event, ExtensionError.error and ExtensionError.stack (omitted when the runtime has none).
type ReportErrorPayload struct {
	Event string `json:"event"`
	Error string `json:"error"`
	Stack string `json:"stack,omitempty"`
	// Extension names the extension whose listener failed when the report travels on the connection of another extension of the same shared Node realm.
	// The in-heap pi.events bus of a shared realm runs a listener inside the emit of the extension that emitted, and Pi reports its error before that emit
	// returns, so the report must precede the emitter's response, which only the emitter's own connection orders. Empty means the connection's own extension.
	// This is not multi-registration or cross-extension targeting: every extension of a cell keeps its own connection and registers, serves its tools,
	// events and requests only on it, and no request is addressed to another extension. Only this error report of a listener that ran inside another
	// extension's emit names its owner, and only the Node runtime sends it: the Go, Python, Rust and Lisp SDKs send no report_error at all (their
	// handlers run inside the host's events.dispatch request and fail it). The host takes the name for that extension's error only when the extension is
	// of the connection's own process; any other name (an extension the host does not know, or one that runs in another process) is ignored, the report is
	// applied as the connection's own extension's in its place in the order, and the refused name is reported first as an error of the connection's
	// extension through the runner's error listeners (a notification has no reply to carry a refusal). A report without a name is the connection's own, as before.
	Extension string `json:"extension,omitempty"`
}

// Focused custom UI uses three current-wire message classes. Input is an
// ordered, non-idempotent event; render is a replaceable snapshot; open and
// close/error are exactly-once barriers that delimit one key generation.
const (
	CallUICustom = "ui.custom"
	// pig additive (D60): typed native login crosses the subprocess boundary.
	CallUISetLogin = "ui.setLogin"
	// CallUIBell rings the terminal bell of the interactive terminal; it does nothing without one.
	CallUIBell = "ui.bell"
	// CallUIFormDialog presents a structured multi-field form dialog (pig additive, D91).
	CallUIFormDialog = "ui.formDialog"
	// pig divergence (D2): an extension's sprite joins /sprite.
	CallUIRegisterSprite = "ui.registerSprite"
	NotifyUICustomInput  = "ui.custom.input"
	NotifyUICustomRender = "ui.custom.render"
	NotifyUICustomClose  = "ui.custom.close"
	NotifyUICustomOpened = "ui.custom.opened"
	CallUICustomControl  = "ui.custom.control"
	// NotifyUICustomMouse (host→ext) hands a fullscreen
	// mouse event to a ui.custom component that takes the mouse, as Pi's
	// renderer calls its handleMouse.
	NotifyUICustomMouse = "ui.custom.mouse"
	// NotifyUICustomFocus (host→ext) reports that a mounted ui.custom component lost or regained TUI focus, in order with its input:
	// another custom component, dialog or overlay opened over it, or the one over it closed. The extension sets the component's
	// focused flag and the handle's isFocused as Pi's TUI.setFocus does, and renders again.
	NotifyUICustomFocus = "ui.custom.focus"
	// NotifyUICustomInvalidate (host→ext) tells a mounted ui.custom component that the host's TUI was invalidated, as Pi's
	// TUI.invalidate calls invalidate() on every mounted root and every overlay's component (tui.ts:951-954) after a theme change, a
	// cell-size report or a change of image support. The extension calls the component's invalidate and renders it again. A
	// theme_change with the active palette precedes it on the connection when the palette changed. Nobody waits for it.
	NotifyUICustomInvalidate = "ui.custom.invalidate"
	// CallUICustomShowOverlay, CallUICustomHideOverlay and CallUICustomSetFocus (ext→host, synchronous) are Pi's TUI.showOverlay,
	// hideOverlay and setFocus (tui.ts:598-842) on the tui a ui.custom factory receives. showOverlay mounts a raw overlay for a
	// component of the extension under its own key, with no ui.custom call behind it: its frames, input, focus and controls use
	// the ui.custom messages with that key, and its handle's hide (ui.custom.control) ends it.
	CallUICustomShowOverlay = "ui.custom.showOverlay"
	CallUICustomHideOverlay = "ui.custom.hideOverlay"
	CallUICustomSetFocus    = "ui.custom.setFocus"
	// CallTuiAlt (ext→host) drives a TuiAltScreen the extension constructed (pi-tui's alternate-screen host) and RequestTuiAltCallback
	// (host→ext request) asks the extension for what it owns: its Terminal, its components and its listeners. The host sends the callbacks of one screen from
	// one goroutine, the screen's owner, one at a time and each answered before the next, as Pi's one event loop runs a screen's frames, input and mouse events:
	// a component's render and its handleInput never run together. A tui.alt call the extension makes while it serves a callback names that request as its
	// parent (CallPayload.ParentRequestID): the owner waits for the callback and runs the call at once, as Pi's callbacks call the screen on its one thread;
	// any other call runs on the owner after the task it is in. When the callback is one of a frame's (a component's render, an overlay's visible callback, a
	// style callback, a terminal write, an invalidate or focus it triggered) the owner holds the frame lock, and from such a callback the calls render,
	// renderNow, start, stop, copyActiveSelectionToClipboard, queryTerminalColors and input fail (D208).
	CallTuiAlt            = "tui.alt"
	RequestTuiAltCallback = "tui.alt.cb"
)

type RemoteOverlayOpenPayload struct {
	Key            string  `json:"key"`
	Title          string  `json:"title,omitempty"`
	WidthFraction  float64 `json:"widthFraction,omitempty"`
	HeightFraction float64 `json:"heightFraction,omitempty"`
	Overlay        bool    `json:"overlay,omitempty"`
	HasHandle      bool    `json:"hasHandle,omitempty"`
	// OverlayOptions is upstream ui.custom()'s serialisable overlayOptions.
	OverlayOptions *extension.OverlayLayout `json:"overlayOptions,omitempty"`
	// Blocked is upstream ui.custom()'s blocked option, the status an inline component reports while it is visible.
	Blocked *extension.CustomBlocked `json:"blocked,omitempty"`
}

type RemoteOverlayControlPayload struct {
	Key    string                      `json:"key"`
	Action string                      `json:"action"`
	Hidden bool                        `json:"hidden,omitempty"`
	Target *RemoteOverlayTargetPayload `json:"target,omitempty"`
}

// RemoteOverlayTargetPayload names an explicit unfocus target: "null", "editor", or "overlay" with the key of another mounted overlay of the same extension.
type RemoteOverlayTargetPayload struct {
	Kind string `json:"kind"`
	Key  string `json:"key,omitempty"`
}

// RemoteOverlayShowPayload is a CallUICustomShowOverlay argument: the key the extension names the raw overlay by, and Pi's
// showOverlay options that can cross the process boundary.
type RemoteOverlayShowPayload struct {
	Key            string                   `json:"key"`
	OverlayOptions *extension.OverlayLayout `json:"overlayOptions,omitempty"`
}

// RemoteOverlayFocusResult answers a ui.custom control, showOverlay, hideOverlay or setFocus call: the overlay's state when the
// call names one, and FocusedKey, the key of the extension's mounted overlay that holds TUI focus afterwards ("" for none), so
// the extension clears the focused flag of every other component as Pi's setFocus does. OK is false when the UI has no TUI
// (showOverlay only).
type RemoteOverlayFocusResult struct {
	OK *bool `json:"ok,omitempty"`
	extension.RemoteOverlayState
	FocusedKey string `json:"focusedKey"`
}

type RemoteOverlayInputPayload struct {
	Key   string                        `json:"key"`
	Data  string                        `json:"data"`
	State *extension.RemoteOverlayState `json:"state,omitempty"`
}

// RemoteOverlayMousePayload is a NotifyUICustomMouse argument: Event is
// local to the component's first rendered cell.
type RemoteOverlayMousePayload struct {
	Key   string                     `json:"key"`
	Event extension.RemoteMouseEvent `json:"event"`
}

// RemoteOverlayInvalidatePayload is a NotifyUICustomInvalidate argument.
type RemoteOverlayInvalidatePayload struct {
	Key string `json:"key"`
	// Count is how many times the TUI was invalidated since the last notify for this component, at least 1: the extension calls
	// the component's invalidate that many times and renders once. A burst the connection has no room for is one frame.
	Count int `json:"count"`
}

// RemoteOverlayFocusPayload is a NotifyUICustomFocus argument.
type RemoteOverlayFocusPayload struct {
	Key     string `json:"key"`
	Focused bool   `json:"focused"`
}

type RemoteOverlayRenderPayload struct {
	Key string `json:"key"`
	// Lines are the frame's rows. Absent (nil) with a View, the view is
	// authoritative and the host renders it (D107).
	Lines []string `json:"lines"`
	// Width is the terminal width the frame was laid out for (stale-frame
	// key), not the overlay render width.
	Width int    `json:"width,omitempty"`
	Seq   uint64 `json:"seq,omitempty"`
	// View is the frame's component structure, a [ViewPayload] (D107).
	View json.RawMessage `json:"view,omitempty"`
	// Mouse reports a component that takes the mouse:
	// the host hands it NotifyUICustomMouse events inside its bounds.
	Mouse bool `json:"mouse,omitempty"`
	// CapturesViewportInput is the component's capturesViewportInput when the frame was drawn (Component.capturesViewportInput in
	// packages/tui/src/tui.ts): the host keeps fullscreen viewport keys (PageUp, PageDown, ...) away from the transcript while it is true.
	CapturesViewportInput bool `json:"capturesViewportInput,omitempty"`
}

// pig additive (D107): the extension component kit. A view describes an
// extension surface as Pi's tui components. With lines absent it is
// authoritative: the host renders it with its tui ports. With lines present
// (Node) it annotates them and survives only when rendering it reproduces
// them byte for byte. See docs/plan/extension-component-kit.md.
const (
	// NotifyUIViewEvent (host→ext) reports a callback of an interactive view
	// node (select-list, settings-list) of a ui.custom frame, in firing
	// order after every ui.custom.input sent before it.
	NotifyUIViewEvent = "ui.view.event"
	// NotifyUIViewEvicted (host→ext) reports image refs whose bytes the
	// host dropped; the next frame that references one sends its data again.
	NotifyUIViewEvicted = "ui.view.evicted"
)

// pig additive (D614): plugin UI mounts over D107 views. An extension mounts a view in a client slot and the host sends
// back the user's intents. The records are in coding/uiview; the wire has no version field.
const (
	CallUIViewMount  = "ui.view.mount"
	CallUIViewUpdate = "ui.view.update"
	CallUIViewHide   = "ui.view.hide"
	CallUIViewShow   = "ui.view.show"
	CallUIViewFinish = "ui.view.finish"
	CallUIViewRemove = "ui.view.remove"
	CallUIViewState  = "ui.view.state"
	// CallUIViewDiagnostics returns the notices of a mount: what the host rejected or ended and what a client could not draw.
	CallUIViewDiagnostics = "ui.view.diagnostics"
	// RequestUIViewIntent (host→ext) raises one intent of a mount and expects {outcome: done|refused|failed, answer?, error?}.
	// A cancellable intent that times out or is cancelled by its caller is cancelled through the request's ordinary cancel frame.
	RequestUIViewIntent = "ui.view.intent"
)

// View node kinds. Each mirrors the upstream pi-tui (or coding-agent
// DynamicBorder) component of the same name; ViewKindLines is an opaque
// range of rows a custom render(width) drew.
const (
	ViewKindContainer     = "container"
	ViewKindBox           = "box"
	ViewKindText          = "text"
	ViewKindTruncatedText = "truncated-text"
	ViewKindMarkdown      = "markdown"
	ViewKindSpacer        = "spacer"
	ViewKindDynamicBorder = "dynamic-border"
	ViewKindSelectList    = "select-list"
	ViewKindSettingsList  = "settings-list"
	ViewKindImage         = "image"
	ViewKindLoader        = "loader"
	ViewKindHStack        = "hstack"
	ViewKindVStack        = "vstack"
	ViewKindLines         = "lines"
	// The conversation kinds mirror the coding-agent components Pi exports
	// to extensions (UserMessageComponent, AssistantMessageComponent,
	// ToolExecutionComponent, BashExecutionComponent and renderDiff in a
	// Text).
	ViewKindUserMessage      = "user-message"
	ViewKindAssistantMessage = "assistant-message"
	ViewKindToolExecution    = "tool-execution"
	ViewKindBashExecution    = "bash-execution"
	ViewKindDiff             = "diff"
)

// Tool definitions of a tool-execution node: the renderers a closure-free
// tool definition names.
const (
	// ViewToolDefinitionBuiltin is the built-in tool's definition when the
	// tool name has one, and a definition without renderers otherwise: the
	// card the main transcript draws for a tool without its own renderers.
	ViewToolDefinitionBuiltin = "builtin"
	// ViewToolDefinitionEmpty is a definition without renderers ({}).
	ViewToolDefinitionEmpty = "empty"
)

// View event types: the upstream callbacks of SelectList (onSelect,
// onCancel, onSelectionChange) and SettingsList (onChange, onCancel).
const (
	ViewEventSelect          = "select"
	ViewEventCancel          = "cancel"
	ViewEventSelectionChange = "selectionChange"
	ViewEventChange          = "change"
)

// ViewPayload is one view: a component tree with the surface's focus,
// theme overrides and the image bytes first sent with this frame.
type ViewPayload struct {
	Root ViewNode `json:"root"`
	// Focus is the id of the select-list or settings-list that receives
	// the keys it binds (ui.custom only).
	Focus string `json:"focus,omitempty"`
	// Theme overrides theme tokens for this surface only: token name to
	// "#rrggbb".
	//portlint:allow emptydrop the D107 view wire is PiG-owned with no Pi counterpart, and an absent and an empty theme mean the same: none
	Theme map[string]string `json:"theme,omitempty"`
	// Width is the cells the sender laid the frame's lines out at; required
	// when the frame also carries lines.
	Width int `json:"width,omitempty"`
	// Images carries image bytes the first time a frame on the connection
	// references them.
	//portlint:allow emptydrop the D107 view wire is PiG-owned with no Pi counterpart, and an absent and an empty image list mean the same: none
	Images []ViewImageData `json:"images,omitempty"`
}

// ViewNode is one component. Fields mirror the upstream constructor
// parameters and state; an omitted field takes the upstream default.
type ViewNode struct {
	Kind string `json:"kind"`
	// ID names the node; required and unique for select-list and
	// settings-list.
	ID string `json:"id,omitempty"`
	//portlint:allow emptydrop the D107 view wire is PiG-owned with no Pi counterpart, and an absent and an empty child list mean the same: none
	Children []ViewNode `json:"children,omitempty"`
	// Stack holds the StackEntry options of a child of hstack or vstack.
	Stack *ViewStackEntry `json:"stack,omitempty"`

	// Text is the text of text, truncated-text and markdown.
	Text     string `json:"text,omitempty"`
	PaddingX *int   `json:"paddingX,omitempty"`
	PaddingY *int   `json:"paddingY,omitempty"`
	// Bg is the background token of box (bgFn) and text (customBgFn).
	Bg string `json:"bg,omitempty"`
	// Color is dynamic-border's foreground token (default "border").
	Color            string         `json:"color,omitempty"`
	DefaultTextStyle *ViewTextStyle `json:"defaultTextStyle,omitempty"`
	RenderLatex      *bool          `json:"renderLatex,omitempty"`
	// Lines is a spacer's line count.
	Lines *int `json:"lines,omitempty"`
	//portlint:allow emptydrop the D107 view wire is PiG-owned with no Pi counterpart, and an absent and an empty item list mean the same: none
	Items         []ViewItem        `json:"items,omitempty"`
	MaxVisible    *int              `json:"maxVisible,omitempty"`
	Layout        *ViewSelectLayout `json:"layout,omitempty"`
	SelectedIndex *int              `json:"selectedIndex,omitempty"`
	Filter        *string           `json:"filter,omitempty"`
	EnableSearch  bool              `json:"enableSearch,omitempty"`
	// Ref names an image node's bytes.
	Ref            string `json:"ref,omitempty"`
	MimeType       string `json:"mimeType,omitempty"`
	MaxWidthCells  *int   `json:"maxWidthCells,omitempty"`
	MaxHeightCells *int   `json:"maxHeightCells,omitempty"`
	// ImageID is upstream ImageOptions.imageId, the Kitty image id; an
	// absent one is allocated by the host as upstream allocates it.
	ImageID       *int   `json:"imageId,omitempty"`
	Filename      string `json:"filename,omitempty"`
	FallbackColor string `json:"fallbackColor,omitempty"`
	// Message is a loader's message (default "Loading..."). On the wire an
	// assistant-message's "message" is an object, [ViewNode.AssistantMessage].
	Message      *string              `json:"message,omitempty"`
	SpinnerColor string               `json:"spinnerColor,omitempty"`
	MessageColor string               `json:"messageColor,omitempty"`
	Indicator    *ViewLoaderIndicator `json:"indicator,omitempty"`
	// Frame is a loader's current frame index (upstream currentFrame);
	// the host's animation continues from it.
	Frame *int `json:"frame,omitempty"`
	// Gap and Align are StackOptions of hstack and vstack.
	Gap   *int   `json:"gap,omitempty"`
	Align string `json:"align,omitempty"`
	// Content is a lines node's rows, drawn verbatim.
	//portlint:allow emptydrop the D107 view wire is PiG-owned with no Pi counterpart, and an absent and an empty row list mean the same: none
	Content []string `json:"content,omitempty"`
	// Image, Progress and List are frontend-only annotations of a lines
	// node: the rows depict that image, show a position in a range, or are
	// a list with one item per row.
	Image    *ViewImageRef `json:"image,omitempty"`
	Progress *ViewProgress `json:"progress,omitempty"`
	List     *ViewList     `json:"list,omitempty"`

	// OutputPad is the outputPad of a user-message and an assistant-message
	// (0 or 1), and of a tool-execution and a bash-execution (any
	// non-negative integer, as their constructors and setOutputPad take it);
	// default 1.
	OutputPad *int `json:"outputPad,omitempty"`
	// AssistantMessage is an assistant-message's message, the wire's
	// "message" object; nil before one arrives.
	AssistantMessage    *ViewAssistantMessage `json:"-"`
	HideThinkingBlock   bool                  `json:"hideThinkingBlock,omitempty"`
	HiddenThinkingLabel *string               `json:"hiddenThinkingLabel,omitempty"`
	IsStreaming         bool                  `json:"isStreaming,omitempty"`

	// ToolName, ToolCallID, Args, ToolDefinition and Cwd are a
	// tool-execution's constructor arguments; Args is any JSON value
	// (default {}) and ToolDefinition a ViewToolDefinition* name (default
	// builtin).
	ToolName        string          `json:"toolName,omitempty"`
	ToolCallID      string          `json:"toolCallId,omitempty"`
	Args            json.RawMessage `json:"args,omitempty"`
	ToolDefinition  string          `json:"toolDefinition,omitempty"`
	Cwd             string          `json:"cwd,omitempty"`
	ShowImages      *bool           `json:"showImages,omitempty"`
	ImageWidthCells *int            `json:"imageWidthCells,omitempty"`
	// ExecutionStarted, ArgsComplete, Result and IsPartial (default true)
	// are a tool-execution's state; Expanded is a tool-execution's and a
	// bash-execution's.
	ExecutionStarted bool            `json:"executionStarted,omitempty"`
	ArgsComplete     bool            `json:"argsComplete,omitempty"`
	Expanded         bool            `json:"expanded,omitempty"`
	Result           *ViewToolResult `json:"result,omitempty"`
	IsPartial        *bool           `json:"isPartial,omitempty"`

	// Command, ExcludeFromContext, Output and Complete are a
	// bash-execution's: Output is the output appended so far and Complete
	// the setComplete arguments, nil while the command runs.
	Command            string            `json:"command,omitempty"`
	ExcludeFromContext bool              `json:"excludeFromContext,omitempty"`
	Output             string            `json:"output,omitempty"`
	Complete           *ViewBashComplete `json:"complete,omitempty"`

	// Diff and FilePath are a diff node's renderDiff arguments.
	Diff     string `json:"diff,omitempty"`
	FilePath string `json:"filePath,omitempty"`

	// ViewWidgetFields are the fields of the widget kinds (view_widget_wire.go).
	ViewWidgetFields
	// ViewGridFields are the fields of a grid (view_grid_wire.go).
	ViewGridFields
}

// viewNodeWire is a ViewNode with its "message" as raw JSON: a loader's
// string or an assistant-message's object.
type viewNodeWire struct {
	viewNodeFields
	Message json.RawMessage `json:"message,omitempty"`
}

type viewNodeFields ViewNode

// UnmarshalJSON reads "message" as a loader's string or an
// assistant-message's object.
func (n *ViewNode) UnmarshalJSON(data []byte) error {
	var wire viewNodeWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*n = ViewNode(wire.viewNodeFields)
	if n.Kind == ViewKindGrid {
		// pig additive (D614): a grid is read strictly, in the node, its cells and its chips.
		if err := decodeGridNode(data); err != nil {
			return err
		}
	}
	if len(wire.Message) == 0 || string(wire.Message) == "null" {
		return nil
	}
	if wire.Message[0] == '"' {
		var message string
		if err := json.Unmarshal(wire.Message, &message); err != nil {
			return err
		}
		n.Message = &message
		return nil
	}
	var message ViewAssistantMessage
	if err := json.Unmarshal(wire.Message, &message); err != nil {
		return err
	}
	n.AssistantMessage = &message
	return nil
}

// MarshalJSON writes "message" from Message, or from AssistantMessage after
// the other fields.
func (n ViewNode) MarshalJSON() ([]byte, error) {
	data, err := json.Marshal(viewNodeFields(n))
	if err != nil || n.AssistantMessage == nil {
		return data, err
	}
	message, err := json.Marshal(n.AssistantMessage)
	if err != nil {
		return nil, err
	}
	data = append(data[:len(data)-1], `,"message":`...)
	data = append(data, message...)
	return append(data, '}'), nil
}

// ViewAssistantMessage is the part of upstream AssistantMessage that
// AssistantMessageComponent draws. StopReason "" is "stop".
type ViewAssistantMessage struct {
	Content      []ViewContentBlock `json:"content"`
	StopReason   string             `json:"stopReason,omitempty"`
	ErrorMessage string             `json:"errorMessage,omitempty"`
}

// ViewContentBlock is a content block of an assistant message ("text" with
// Text, "thinking" with Thinking, or "toolCall") or of a tool result ("text"
// with Text, or "image" with Ref and MimeType).
type ViewContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Thinking string `json:"thinking,omitempty"`
	Ref      string `json:"ref,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// ViewToolResult is the result a tool-execution's updateResult receives.
// DurationMs is the final result's recorded execution time in milliseconds,
// nil for none (upstream tool-execution.ts result.durationMs); a card shows
// it only once the result is final.
type ViewToolResult struct {
	Content    []ViewContentBlock `json:"content"`
	IsError    bool               `json:"isError,omitempty"`
	Details    json.RawMessage    `json:"details,omitempty"`
	DurationMs *int64             `json:"durationMs,omitempty"`
}

// ViewBashComplete is a bash-execution's setComplete arguments: the exit
// code (nil: unknown), whether it was cancelled, whether the output was
// truncated, and where the full output is.
type ViewBashComplete struct {
	ExitCode        *int   `json:"exitCode,omitempty"`
	Cancelled       bool   `json:"cancelled,omitempty"`
	Truncated       bool   `json:"truncated,omitempty"`
	FullOutputPath  string `json:"fullOutputPath,omitempty"`
	FullOutputError string `json:"fullOutputError,omitempty"`
}

// ViewStackEntry mirrors upstream StackEntryOptions without visible. A nil
// Basis is "auto".
type ViewStackEntry struct {
	Basis   *int `json:"basis,omitempty"`
	Grow    *int `json:"grow,omitempty"`
	Shrink  *int `json:"shrink,omitempty"`
	MinSize *int `json:"minSize,omitempty"`
	MaxSize *int `json:"maxSize,omitempty"`
}

// ViewTextStyle mirrors upstream Markdown DefaultTextStyle with tokens for
// its color functions.
type ViewTextStyle struct {
	Color         string `json:"color,omitempty"`
	BgColor       string `json:"bgColor,omitempty"`
	Bold          bool   `json:"bold,omitempty"`
	Italic        bool   `json:"italic,omitempty"`
	Strikethrough bool   `json:"strikethrough,omitempty"`
	Underline     bool   `json:"underline,omitempty"`
}

// ViewItem is a SelectItem (value, label, description) or a SettingItem
// (id, label, description, currentValue, values, submenu).
type ViewItem struct {
	Value        string `json:"value,omitempty"`
	ID           string `json:"id,omitempty"`
	Label        string `json:"label,omitempty"`
	Description  string `json:"description,omitempty"`
	CurrentValue string `json:"currentValue,omitempty"`
	//portlint:allow emptydrop the D107 view wire is PiG-owned with no Pi counterpart, and an absent and an empty value list mean the same: none
	Values  []string  `json:"values,omitempty"`
	Submenu *ViewNode `json:"submenu,omitempty"`
}

// ViewSelectLayout mirrors SelectListLayoutOptions without truncatePrimary.
type ViewSelectLayout struct {
	MinPrimaryColumnWidth *int `json:"minPrimaryColumnWidth,omitempty"`
	MaxPrimaryColumnWidth *int `json:"maxPrimaryColumnWidth,omitempty"`
}

// ViewLoaderIndicator mirrors LoaderIndicatorOptions. A given indicator is
// rendered verbatim, as upstream renders it; nil Frames are the default
// spinner and an empty list hides it.
type ViewLoaderIndicator struct {
	Frames     *[]string `json:"frames,omitempty"`
	IntervalMs int       `json:"intervalMs,omitempty"`
}

// ViewImageData is image bytes: Ref is the lowercase hex SHA-256 of the
// decoded Data.
type ViewImageData struct {
	Ref      string `json:"ref"`
	MimeType string `json:"mimeType"`
	Data     string `json:"data"` // base64
}

// ViewImageRef names image bytes already sent on the connection.
type ViewImageRef struct {
	Ref string `json:"ref"`
}

// ViewProgress is a position in a range.
type ViewProgress struct {
	Value float64 `json:"value"`
	Max   float64 `json:"max"`
}

// ViewList says a lines node's rows are a list: Items[i] is row i, so there
// are as many items as rows. SelectedIndex is the highlighted item, or -1.
type ViewList struct {
	Items         []ViewListItem `json:"items"`
	SelectedIndex int            `json:"selectedIndex"`
}

// ViewListItem is one row of a [ViewList]: its primary text, an optional
// secondary text, and optional further cells of a table row (for example a
// track's artist, album and length).
type ViewListItem struct {
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
	//portlint:allow emptydrop the D107 view wire is PiG-owned with no Pi counterpart, and an absent and an empty column list mean the same: none
	Columns []string `json:"columns,omitempty"`
}

// ViewEventPayload is a NotifyUIViewEvent argument. Index is the item's
// index among the shown (filtered) items for select and selectionChange; ID
// and Value are the setting and its new value for change.
type ViewEventPayload struct {
	Key   string    `json:"key"`
	Node  string    `json:"node"`
	Type  string    `json:"type"`
	Index int       `json:"index"`
	Item  *ViewItem `json:"item,omitempty"`
	ID    string    `json:"id,omitempty"`
	Value string    `json:"value,omitempty"`
	ViewEventExtras
}

// ViewEvictedPayload is a NotifyUIViewEvicted argument.
type ViewEvictedPayload struct {
	Refs []string `json:"refs"`
}

type RemoteOverlayClosePayload struct {
	Key    string          `json:"key"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// ── Call (ext→host) ──────────────────────────────────────────────────────────

// CallPayload is an extension calling a host method.
type CallPayload struct {
	Method          string          `json:"method"` // e.g. "ui.notify", "ui.setStatus", "sendMessage"
	Args            json.RawMessage `json:"args,omitempty"`
	ParentRequestID string          `json:"parent_request_id,omitempty"`
	// Timer marks a call made by deferred work: from a callback of a timer or an immediate (setTimeout, setInterval, setImmediate) or from work such a callback started, and in the Go, Python and Rust SDKs from a context whose request already returned. The host runs such a call when Pi's loop would run the callback: not while the agent's run chains microtasks (jsloop.Turns, D189).
	Timer bool `json:"timer,omitempty"`
	// Tick marks a Timer call that Pi runs right after the tool_execution_end of the tool that queued it: the call of a process.nextTick callback, or of deferred work that makes the call while a sibling tool call still runs, so Pi's loop is turning (a timer callback in the Node runtime, a call through a request's context after its handler returned in the Go, Python and Rust SDKs).
	Tick bool `json:"tick,omitempty"`
	// OriginToolCallID, with Tick, is the tool call whose handler queued the callback that made the call (a Node runtime knows it from the request the callback was queued in). The host runs the call after that call's tool_execution_end, whether the call reaches the host before or after the event: the runtime is another process, so the time between its answer and the callback's call decides nothing about Pi's order. Empty when no tool call queued the callback.
	OriginToolCallID string `json:"origin_tool_call_id,omitempty"`
	// CommandContext marks a call made through a command context: the context of a command handler or of a withSession callback, the only contexts Pi gives newSession, fork, navigateTree, switchSession and reload (runner.ts createCommandContext). The SDK sets it from the kind of the context the call is made through, so a context kept past its request keeps its kind; the host refuses those five calls without it (commandOnlyCall).
	CommandContext bool `json:"command_context,omitempty"`
}

// ── CallResult (host→ext) ────────────────────────────────────────────────────

// CallResultPayload is the host's reply to an extension call.
type CallResultPayload struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  *ErrorInfo      `json:"error,omitempty"`
}

// ── WidgetPush (ext→host) ────────────────────────────────────────────────────

// WidgetPushPayload carries widget lines from extension to host. With a width
// the lines are a frame a component rendered at that width; without one they
// are a string list the host lays out as Pi's setWidget(key, string[]) does.
type WidgetPushPayload struct {
	Key   string   `json:"key"`             // Widget slot key
	Lines []string `json:"lines"`           // Frame rows or string list entries (may contain ANSI)
	Width int      `json:"width,omitempty"` // Width the frame was rendered at (0 = a string list)
	// View is the widget's component structure (D107); with Lines absent
	// the host renders it at the widget's width.
	View json.RawMessage `json:"view,omitempty"`
}

// ── Shutdown (host→ext) ──────────────────────────────────────────────────────

// CancelPayload asks the extension SDK to cancel an in-flight request.
type CancelPayload struct {
	RequestID string `json:"request_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// SignalOnly reports that only the request's AbortSignal ended (session_before_compact, session_before_tree: Pi's abortCompaction aborts the AbortController, agent-session.ts:2867; tool_call: Pi's run abort aborts the signal executePreparedToolCall hands tool.execute, agent-loop.ts:817-853) and the request goes on: the runtime aborts the signal its handler holds and cancels no host call, as Pi's in-process calls never fail with the abort. The host keeps answering the handler's calls, before and after, and waits for its reply. An ordinary cancel, without it, ends the request and its host calls; a tool_call whose grace period ended is ended by one.
	SignalOnly bool `json:"signal_only,omitempty"`
}

// ShutdownPayload signals the extension to exit gracefully.
type ShutdownPayload struct {
	Reason string `json:"reason,omitempty"` // "quit", "reload", "disable"
}

// PingPayload and PongPayload correlate one dispatcher liveness probe.
type PingPayload struct {
	Nonce string `json:"nonce"`
}

type PongPayload struct {
	Nonce string `json:"nonce"`
}

// RequestStatePayload reports activity for one host-owned request. A blocked
// state means the handler has entered an awaited operation; completed means its
// body returned. The Node runtime reports suspended when an extension command's, or a quit session_shutdown handler's, event-loop window closed with the request unresponded. Either admits the next unawaited UI prompt event. Started alone
// reports dispatch and does not establish handler-body invocation order.
type RequestStatePayload struct {
	RequestID string `json:"request_id"`
	State     string `json:"state"`            // started | progress | blocked | completed | suspended
	Reason    string `json:"reason,omitempty"` // user | host_call | external_io
}

// ── Tool Result (within Response) ────────────────────────────────────────────

// ToolResult retains the ordered text/image array returned by a subprocess tool. The SDK's text shorthand decodes as one text block, including an explicit empty string.
type ToolResult struct {
	// MemberOrder names the AgentToolResult members of the wire object in the order the tool wrote them, with upstream's names (isError for is_error). Pi hands the tool's own object on, so the events and the JSON stream write its members in that order (agent-loop.ts:778-786, 912-919).
	MemberOrder []string                      `json:"-"`
	Content     []ai.ToolResultMessageContent `json:"-"`
	Details     json.RawMessage               `json:"details,omitempty"`
	IsError     bool                          `json:"is_error,omitempty"`
	// StructuredContent is upstream AgentToolResult.structuredContent: the machine-readable result of a tool that declares an outputSchema.
	StructuredContent json.RawMessage `json:"structured_content,omitempty"`
	// Usage is upstream AgentToolResult.usage: the tool execution's own usage.
	Usage *ai.Usage `json:"usage,omitempty"`
	// Terminate mirrors upstream AgentToolResult.terminate: the agent stops
	// after the current tool batch when every result in it sets terminate.
	Terminate bool `json:"terminate,omitempty"`
	// pig additive (D160): the collapsed-view preview of a subprocess extension's tool result.
	// Preview is an optional short summary shown when the tool result
	// is collapsed in the TUI. Extensions set this to provide a custom
	// collapsed view instead of the default tail-of-output preview.
	Preview string `json:"preview,omitempty"`
}

func (r *ToolResult) UnmarshalJSON(data []byte) error {
	var raw struct {
		Content           json.RawMessage `json:"content,omitempty"`
		Details           json.RawMessage `json:"details,omitempty"`
		StructuredContent json.RawMessage `json:"structured_content,omitempty"`
		IsError           bool            `json:"is_error,omitempty"`
		Usage             *ai.Usage       `json:"usage,omitempty"`
		Terminate         bool            `json:"terminate,omitempty"`
		Preview           string          `json:"preview,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.Details = raw.Details
	r.StructuredContent = raw.StructuredContent
	r.IsError = raw.IsError
	r.Usage = raw.Usage
	r.Terminate = raw.Terminate
	r.Preview = raw.Preview
	r.MemberOrder = toolResultMemberOrder(data)
	r.Content = nil

	if len(raw.Content) == 0 {
		return nil
	}
	switch raw.Content[0] {
	case '"':
		var text string
		if err := json.Unmarshal(raw.Content, &text); err != nil {
			return err
		}
		r.Content = []ai.ToolResultMessageContent{ai.TextContent{Text: text}}
		return nil
	case '[':
		var blocks []json.RawMessage
		if err := json.Unmarshal(raw.Content, &blocks); err != nil {
			return fmt.Errorf("decode tool result content blocks: %w", err)
		}
		r.Content = make([]ai.ToolResultMessageContent, 0, len(blocks))
		for _, rawBlock := range blocks {
			block, err := ai.UnmarshalContentBlock(rawBlock)
			if err != nil {
				return fmt.Errorf("decode tool result content block: %w", err)
			}
			value, ok := block.(ai.ToolResultMessageContent)
			if !ok {
				return fmt.Errorf("tool result content block %T is not text or image", block)
			}
			r.Content = append(r.Content, value)
		}
		return nil
	}
	return fmt.Errorf("tool result content must be a string or a block array, got %s", raw.Content)
}

// toolResultWireMembers maps the wire object's keys to the AgentToolResult members they carry. preview and any other key are not members of the object Pi writes.
var toolResultWireMembers = map[string]string{
	"content": "content", "details": "details", "is_error": "isError",
	"structured_content": "structuredContent", "usage": "usage", "terminate": "terminate",
}

func toolResultMemberOrder(data []byte) []string {
	object, err := orderedjson.Parse(data)
	if err != nil {
		return nil
	}
	var names []string
	for _, key := range object.Keys() {
		if name, ok := toolResultWireMembers[key]; ok {
			names = append(names, name)
		}
	}
	return names
}

// RenderResult is the structured result from a renderer execution.
type RenderResult struct {
	Lines []string `json:"lines,omitempty"`
	// View is the rendered component's structure (D107); with Lines absent
	// the host renders it at the requested width.
	View json.RawMessage `json:"view,omitempty"`
	// Mouse is set by an extension whose component lives in its process (Node) and takes the mouse; the host then hands it the clicks inside the
	// component (a kit view needs no flag: its mouse regions are in the view).
	Mouse bool `json:"mouse,omitempty"`
	// Regions are the rectangles, local to the component's first cell, in which the MouseRegions of a Node component's tree answer a click, as Pi's
	// hit test finds them; the host hit-tests them itself and leaves a click outside them to text selection. Absent for a component without a
	// MouseRegion, and for one that handles the mouse itself (Mouse).
	Regions []RenderMouseRegion `json:"regions,omitempty"` //portlint:allow emptydrop a frame between the host and the Node runtime, not Pi output; an empty list and an absent one both mean no MouseRegion
}

// RenderMouseRegion is one rectangle of RenderResult.Regions.
type RenderMouseRegion struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// RenderComponentPayload is the argument of RequestRenderMessage and RequestRenderEntry: the message (PayloadKey "message") or entry ("entry") and
// the options and width to draw it at.
//
// Key names the transcript component the renderer draws for (RenderIdentity); it is the same on every request for one message or entry and is
// empty for a renderer call that is not for a displayed one. Pi hands a renderer the same message object on every rebuild, so an extension keeps
// per-message state in a WeakMap; the extension keeps it under Key (the Go, Rust, Python and Lisp SDKs as a state bag of the renderer's options, Node as
// the message object itself) until NotifyRenderRelease names Key.
//
// Rerender runs the renderer, as Pi does when it builds the component: the first request, a new expansion or padding, an invalidation. Without it
// the extension draws the component its last run returned at Width (a Node extension; a resize, or the events below), as Pi draws the same component
// every frame. An extension that keeps no component runs the renderer either way.
//
// Events are the mouse events the view took since the last request: kit "mouse" view events of the mouse regions of the view (Node names the
// region, with coordinates local to it), or, for a Node component, the click inside it (local to the component). The extension applies them in order
// before it draws.
type RenderComponentPayload struct {
	Key      string             `json:"key,omitempty"`
	Rerender bool               `json:"rerender,omitempty"`
	Events   []ViewEventPayload `json:"events,omitempty"` //portlint:allow emptydrop a frame between the host and the Node runtime, not Pi output; an empty list and an absent one both mean no events
	Options  json.RawMessage    `json:"options"`
	Width    int                `json:"width"`
	// Message or Entry is the custom message or session entry, as upstream's renderer receives it.
	Message json.RawMessage `json:"message,omitempty"`
	Entry   json.RawMessage `json:"entry,omitempty"`
}

// NotifyRenderRelease (host→ext) reports that a message or entry the extension rendered is no longer shown, so it drops the state it kept under the
// key. Args is a RenderReleasePayload.
const NotifyRenderRelease = "render_release"

// RenderReleasePayload names one released message or entry.
type RenderReleasePayload struct {
	Key string `json:"key"`
}

// RequestRenderTool (host→ext) runs a tool's renderCall or renderResult for
// one tool card and renders the component it returns, as upstream
// ToolExecutionComponent.updateDisplay and render do. Args is a
// RenderToolPayload; the response is a RenderResult, and an error response
// means the renderer threw, so the card draws upstream's fallback.
const RequestRenderTool = "render_tool"

// RequestCommandArgumentCompletions (host→ext) runs a command's
// getArgumentCompletions for the editor's autocomplete. Tool names the
// command and Args is the argument prefix as a JSON string; the response is
// the items as a JSON array, or null for none.
const RequestCommandArgumentCompletions = "command_argument_completions"

// RequestResolveToolRenderers (host→ext) runs the extension's tool renderer
// resolvers, in registration order, for one tool. Args is a
// ResolveToolRenderersPayload; the result is a ResolvedToolRenderers.
const RequestResolveToolRenderers = "resolve_tool_renderers"

// NotifyToolRenderers (ext→host) reports the extension's resolver count after
// a registration that followed loading. Args is a ToolRenderersPayload.
const NotifyToolRenderers = "tool_renderers"

// NotifyUIAutocompletePending (ext→host, args {"requestId"}) tells the host that the provider chain serving the autocomplete.suggest request with that
// id awaits real I/O. Pi's editor awaits the whole wrapper chain in the Promise jobs after the terminal read (editor.ts startAutocompleteRequest), so a
// chain that settles there has opened its menu before the next read, and the host holds that read for it. Only a runtime whose providers are async sends
// the notice: the Node runtime, at the end of its macrotask, when the chain is neither settled nor waiting on a ui.autocomplete.invoke it made. The Go,
// Rust, Python and Lisp SDKs call blocking providers, which settle when they return, as a synchronous Pi provider holds the loop until it returns.
// The notice is sent at most once per request and before the response; a request the host did not hold ignores it.
const NotifyUIAutocompletePending = "ui.autocomplete.pending"

// ToolRenderersPayload is the NotifyToolRenderers argument.
type ToolRenderersPayload struct {
	Count int `json:"count"`
}

// ToolRenderersDecl describes renderers by what they draw: upstream
// ToolRenderers' renderShell and whether renderCall and renderResult exist.
type ToolRenderersDecl struct {
	RenderShell   string `json:"render_shell,omitempty"`
	RendersCall   bool   `json:"renders_call,omitempty"`
	RendersResult bool   `json:"renders_result,omitempty"`
}

// ResolveToolRenderersPayload is the RequestResolveToolRenderers argument.
// Next describes what next() returns: the renderers the remaining resolvers,
// then the registered tool, use, or null for none. The host evaluates it
// before asking; the extension's next() returns a marker for it.
type ResolveToolRenderersPayload struct {
	Tool string             `json:"tool"`
	Next *ToolRenderersDecl `json:"next"`
}

// ResolvedToolRenderers is the RequestResolveToolRenderers result. Use is
// "next" when the resolvers returned next()'s renderers, "none" when they
// returned none, and "own" for renderers of the extension, which the host
// draws with RequestRenderTool naming Renderers.
type ResolvedToolRenderers struct {
	Use string `json:"use"`
	ToolRenderersDecl
	Renderers string `json:"renderers,omitempty"`
}

// NotifyToolRenderInvalidate (ext→host) is a renderer's context.invalidate():
// the host runs the card's renderers again and repaints. Args is a
// ToolRenderCardPayload.
const NotifyToolRenderInvalidate = "tool_render_invalidate"

// NotifyToolRenderRelease (host→ext) reports that a tool card no longer
// exists, so the extension drops the card's renderer state and components.
// Args is a ToolRenderCardPayload.
const NotifyToolRenderRelease = "tool_render_release"

// ToolRenderCardPayload names one tool card.
type ToolRenderCardPayload struct {
	Card string `json:"card"`
}

// RenderToolPayload is the RequestRenderTool argument. Card identifies the
// tool card; upstream keeps one renderer state per card, shared by both
// renderers, and one last component per renderer. Rerender runs the renderer
// again; without it the extension renders the card's last component at Width,
// as a resize does upstream, and runs the renderer only when it has none.
type RenderToolPayload struct {
	Card  string `json:"card"`
	Phase string `json:"phase"` // "call" | "result"
	// Renderers names resolved renderers (ResolvedToolRenderers.Renderers) to
	// draw instead of the registered tool's.
	Renderers string                             `json:"renderers,omitempty"`
	Rerender  bool                               `json:"rerender"`
	Args      json.RawMessage                    `json:"args"`
	Result    *RenderToolResult                  `json:"result,omitempty"`
	Options   *extension.ToolRenderResultOptions `json:"options,omitempty"`
	Context   RenderToolContext                  `json:"context"`
	Width     int                                `json:"width"`
}

// RenderToolResult is the result renderResult receives: upstream's
// {content, details}.
type RenderToolResult struct {
	Content []RenderToolContent `json:"content"`
	Details json.RawMessage     `json:"details,omitempty"`
}

// RenderToolContent is one text or image block of a RenderToolResult.
type RenderToolContent struct {
	Type          string `json:"type"`
	Text          string `json:"text,omitempty"`
	TextSignature string `json:"textSignature,omitempty"`
	Data          string `json:"data,omitempty"`
	MimeType      string `json:"mimeType,omitempty"`
}

// MarshalJSON retains required empty text and image fields on the renderer wire.
func (block RenderToolContent) MarshalJSON() ([]byte, error) {
	switch block.Type {
	case "text":
		return json.Marshal(ai.TextContent{Text: block.Text, TextSignature: block.TextSignature})
	case "image":
		return json.Marshal(ai.ImageContent{Data: block.Data, MimeType: block.MimeType})
	default:
		return nil, fmt.Errorf("invalid render tool content type %q", block.Type)
	}
}

// RenderToolContext carries the serializable fields of upstream
// ToolRenderContext. The extension supplies args, state, lastComponent and
// invalidate from the card.
type RenderToolContext struct {
	ToolCallID       string `json:"toolCallId"`
	Cwd              string `json:"cwd"`
	ExecutionStarted bool   `json:"executionStarted"`
	ArgsComplete     bool   `json:"argsComplete"`
	IsPartial        bool   `json:"isPartial"`
	Expanded         bool   `json:"expanded"`
	ShowImages       bool   `json:"showImages"`
	IsError          bool   `json:"isError"`
	OutputPad        int    `json:"outputPad"`
	// DurationMs is the recorded execution time of a final result in milliseconds. Absent while the result is partial and for results stored without one. upstream: ToolRenderContext.durationMs
	DurationMs *int64 `json:"durationMs,omitempty"`
}

// pig additive (D19): a user_bash handler's `{ operations }` result carries functions that cannot cross the socket. The extension keeps the BashOperations object and the reply names it: `{"operations": {"handle": "<id>"}}`. The host wraps the handle in an extension.BashOperations whose Exec sends RequestUserBashExec to the owner connection, as Pi's runner holds the extension's own object (runner.ts isUserBashEventResult, types.ts UserBashEventResult).

// RequestUserBashExec (host→ext) runs `operations.exec(command, cwd, { onData, signal, timeout, env })` of the object RequestPayload.Tool names. The extension streams each onData chunk as a NotifyToolUpdate whose result is a UserBashExecData, in order and before the response, and answers with a UserBashExecResult. The request's cancellation is the exec's signal. An error response is the exec's rejection.
const RequestUserBashExec = "user_bash_exec"

// UserBashExecArgs is the RequestUserBashExec argument. Timeout is seconds; Env, when present even if empty, replaces the inherited environment.
type UserBashExecArgs struct {
	Command string             `json:"command"`
	Cwd     string             `json:"cwd"`
	Timeout *float64           `json:"timeout,omitempty"`
	Env     *map[string]string `json:"env,omitempty"`
}

// UserBashExecData is one onData chunk: the raw bytes, base64 encoded.
type UserBashExecData struct {
	Data string `json:"data"`
}

// UserBashExecResult is the RequestUserBashExec answer: Pi's `{ exitCode: number | null }`. A null exit code is a failed command.
type UserBashExecResult struct {
	ExitCode *int `json:"exitCode"`
}

// NotifyBashOperationsRelease (host→ext) reports that the host dropped the BashOperations object a user_bash reply named, so the extension drops its table entry. Args is a BashOperationsRelease.
const NotifyBashOperationsRelease = "bash_operations_release"

// BashOperationsRelease is the NotifyBashOperationsRelease argument.
type BashOperationsRelease struct {
	Handle string `json:"handle"`
}

// dispatchMark is the marker Conn.dispatchBarrier queues: released once, by the dispatcher that reached it or by the sender that gave up.
type dispatchMark struct {
	done chan struct{}
	once sync.Once
}

func (m *dispatchMark) release() { m.once.Do(func() { close(m.done) }) }
