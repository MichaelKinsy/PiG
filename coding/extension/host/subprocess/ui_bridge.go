package subprocess

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
	"github.com/MichaelKinsy/PiG/internal/orderedjson"
	"github.com/MichaelKinsy/PiG/internal/sessionentry"
	"github.com/MichaelKinsy/PiG/internal/streamattachhook"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/uiview"
)

// UIBridge translates extension→host call messages into real UI/action method
// invocations. It holds a reference to the host's [extension.UIContext] and
// [HostCallbacks] and manages PushProxy instances for widget components.
//
// The bridge replaces the need for a narrow adapter interface: it directly
// calls the UIContext methods, which handle the "TUI not ready" case via the
// noop implementation (NoopUIContext returns sane zero values for every
// method).
//
// pig-specific: no upstream equivalent.
type UIBridge struct {
	// waitForIdleBlocks reports whether a waitForIdle call waits now (extension.CommandActions.WaitForIdleBlocks); guarded by mu.
	waitForIdleBlocks   func() bool
	modelCatalogEncoder func() (json.RawMessage, error)
	// modelCatalogBatches counts open BatchModelCatalogPublication calls; modelCatalogPending records a publication one of them deferred, and
	// modelCatalogPendingAll that a deferred one was a PublishModelCatalog, which reaches every replica.
	modelCatalogBatches    int
	modelCatalogPending    bool
	modelCatalogPendingAll bool
	// commandsCache memoizes the encoded command catalog between matching GetCommandsVersion readings; version 0 is empty.
	commandsCache struct {
		version uint64
		encoded json.RawMessage
	}
	// optionsCache memoizes the encoded system prompt options for the key GetSystemPromptOptionsKey last reported.
	optionsCache struct {
		key     any
		encoded json.RawMessage
		valid   bool
	}
	// modelCache memoizes the active model's encoded metadata for the model identity GetModelKey last reported.
	modelCache struct {
		key     any
		encoded json.RawMessage
		valid   bool
	}
	// afterRun returns, for a send of the extension on owner, the function that makes a failure report when the sending code's run ends (Host.syncReports); nil when the Host has none.
	afterRun func(owner *Conn, request, token string) func(report func())

	// mcpServers reads the servers extensions registered; the Host installs its runtime's registry.
	mcpServers    func() []extension.RegisteredMcpServer
	mu            sync.RWMutex
	headerMu      sync.Mutex
	footerMu      sync.Mutex             // footer admission, pending state and application are one step, as for headerMu; lock headerMu first
	widgets       map[string]*PushProxy  // widget key → proxy; one namespace for every extension, as Pi's setExtensionWidget keys its maps
	widgetOwners  map[string]widgetOwner // widget key → the extension that set it and its connection, for ClearExtension
	widgetOrder   uint64
	surfaceOwners map[string]surfaceOwner

	// customOverlays tracks the active ui.custom overlays keyed by
	// "<extName>:<key>" so render/close notifications from the TS
	// shim runtime can be routed back to the originating overlay.
	customOverlays map[string]extension.RemoteOverlayHandle
	// tuiAltState holds the *tuiAltRegistry of the TuiAltScreens extensions constructed (CallTuiAlt), created by the first call that needs it (tuiAlt). It is
	// an atomic.Value so that UIBridge, which every program links, does not name the renderer's types: they stay out of a program that never calls
	// EnableTuiAltScreens.
	tuiAltState atomic.Value

	// extConns holds the per-extension socket connection so the
	// bridge can forward overlay input notifications back to the
	// extension subprocess.
	extConns               map[string]*Conn
	autocompleteReferences map[string]autocompleteReference
	autocompleteOrigins    map[weak.Pointer[extension.AutocompleteProvider]]autocompleteOrigin
	autocompleteQueries    map[autocompleteQueryKey]*autocompleteQuery
	autocompleteSuggests   map[string]func()

	// editor is the extension editor component installed last
	// (ctx.ui.setEditorComponent), and editorsByConn each connection's
	// latest one, keyed by customOverlayOwnerPrefix.
	editor        *editorProxy
	editorsByConn map[string]*editorProxy

	// modelStreams cancels an in-flight modelStream call, keyed by the
	// owning connection and its stream ID, so an extension's AbortSignal
	// (upstream options.signal) ends the provider request.
	modelStreamMu sync.Mutex
	modelStreams  map[modelStreamKey]context.CancelFunc

	// uiCtx is the per-mode UI surface. Initially [extension.NoopUIContext],
	// upgraded to the real TUI after startup via [SetUIContext].
	// terminalInputSubs holds the retire func for each extension's raw
	// terminal-input subscription, keyed by extension name.
	terminalInputSubs map[string]func()
	// terminalCapabilities reports the host terminal's resolved capabilities.
	terminalCapabilities func() TerminalCapabilitiesPayload
	// theme reports the host's active theme palette for the state snapshot.
	theme func() any
	// keybindings reports the host's resolved keybinding table.
	keybindings func() any

	uiCtx              extension.UIContext
	uiReady            bool
	promptScope        UIPromptScope
	pendingStatuses    map[string]*string // nil: the extension sent no text (Pi's undefined)
	pendingFooterSet   bool
	pendingFooterClear bool
	pendingFooter      []string
	pendingFooterW     int
	pendingHeaderSet   bool
	pendingHeaderClear bool
	pendingHeader      []string
	pendingHeaderW     int
	// pendingFooterView and pendingHeaderView replace the pending lines when
	// the extension's frame carried a view (D107); footerView and headerView
	// are the slots' view surfaces, kept while their connection sets them.
	pendingFooterView, pendingHeaderView *extension.FramedView
	footerView, headerView               *viewSurface
	footerViewConn, headerViewConn       *Conn
	pendingLogin                         *extension.LoginDefinition
	// sprites are the sprites each extension registered, in registration order. They are kept across UI bindings and
	// handed to every UI that keeps sprites (extension.SpriteRegistrar), and dropped with their extension. spritesMu
	// guards them and orders their registrations with the UI's; it is taken before mu.
	spritesMu sync.Mutex
	sprites   map[string][]extension.ValidatedSpriteDefinition

	// actions holds agent-loop callbacks (sendMessage, setModel, etc.).
	// Set via [SetActions] after the agent session is created.
	actions *HostCallbacks
	// childDepth and maxChildDepth bound recursive child-session creation (0 = root, <= 0 = DefaultMaxChildSessionDepth).
	childDepth    int
	maxChildDepth int
	// resolveFlag enforces registration scope and supplies host-owned defaults after CLI overrides.
	resolveFlag func(extName, name string, override any) any
	// extensionPath names a loaded extension by the path it was selected from, as its ExtensionError does. Set by the Host.
	extensionPath func(extName string) string

	// withSession builds the WithSession option of a replacement call that names a callback handle. Set by the Host.
	withSession func(ctx context.Context, extName string, owner *Conn, handle string) func(*extension.ReplacedSessionContext) error
	// setup builds the Setup option of a newSession call that names a setup callback handle. Set by the Host.
	setup func(ctx context.Context, extName string, owner *Conn, handle string) func(any) error

	// registeredProviderConfigs holds the provider configs extensions
	// registered, merged per upstream registerProvider, and
	// registeredProviderOrder their registration order. Upstream keeps them in
	// ModelRuntime.extensionProviders, shared by every extension.
	registeredProviderConfigs map[string]map[string]json.RawMessage
	registeredProviderOrder   []string
	registeredNativeProviders map[string]NativeProviderDeclaration
	// providerContributions are the registrations merged into registeredProviderConfigs[name], in order, so one a registry refused can be withdrawn without undoing the others.
	providerContributions map[string][]providerContribution
	nextContributionID    uint64

	// WatchSessionLog enrolls one extension in session-log replication and
	// returns the entries it has not seen. Set by the Host, which owns the
	// per-extension cursor and subscription flag.
	WatchSessionLog func(extName string, cursor int, complete bool) ([]json.RawMessage, int, bool, string)

	// OnStateChanged is called after a host-side change to the synchronous
	// getter surface that a subprocess extension cannot observe on its own,
	// such as an extension status set through ui.setStatus. Set by the Host
	// to its own BroadcastStateUpdate, which pushes a fresh state_update to
	// every connected extension. Mirrors upstream's setExtensionStatus,
	// which calls this.ui.requestRender() synchronously in the single
	// in-process runtime (interactive-mode.ts:2203); pig's footer factory
	// runs in a separate subprocess and only re-renders on a pushed
	// state_update, so the host must proactively push one.
	OnStateChanged func()
	// onRuntimeStateMutated is called when an extension's runtime changes its
	// replicated state ahead of the host: a setThinkingLevel
	// call (the runtime applies the value locally first) and a terminal_input
	// request (the runtime adopts the editor text it carries). The host then
	// sends that runtime a full snapshot on its next push.
	onRuntimeStateMutated func(extName string)

	// OnRunSignalChanged is called when a run begins or ends. Set by the Host, which brings every runtime up to date with the active run's signal (see [UIBridge.RunSignalChanged]).
	OnRunSignalChanged func()

	// OnHostStateChanged is called when host state that runtimes replicate changed with no extension call or event to announce it. Set by the Host, which pushes the new state to every connected runtime off the caller's goroutine (see [UIBridge.HostStateChanged]).
	OnHostStateChanged func()
	// OnHostStateChanging and OnHostStateSettled bracket a change of the identity state (the model, the session id, name and file) that the Session makes: the first runs before the change is visible, the second after the change was reported through OnHostStateChanged. Set by the Host (see [UIBridge.HostStateChanging]).
	OnHostStateChanging func()
	OnHostStateSettled  func()

	// invalidateTUI triggers a TUI render cycle.
	invalidateTUI func()
	currentWidth  int
	// frontend is true while a D91 frontend session draws the interactive
	// mode (D107). Every state snapshot carries it as StatePayload.frontend.
	frontend bool
	// frontendPush is the owned worker that pushes the state_update for a
	// SetFrontend change, or a change of the view abilities, off the caller's
	// goroutine. pending coalesces changes made while a push runs, since each
	// push reads the current state. The worker ends when nothing is pending and
	// the next change starts it again, so an idle bridge holds no goroutine;
	// StopFrontendPushes stops the worker and waits for it.
	frontendPush struct {
		mu      sync.Mutex
		pending bool
		started bool
		stopped bool
		wg      sync.WaitGroup
	}
	// views is the D614 plugin UI mount registry.
	views *uiview.Registry
	// viewAnswers maps each unanswered ui.view.intent request (viewAnswer) to its intent's ticket.
	viewAnswers sync.Map
	// viewSuperseded holds the connections of the extension instances a reload is replacing (SupersedeViews), until each is cleared. mu guards it.
	viewSuperseded map[*Conn]struct{}

	// notifyFunc renders notifications via the TUI chat area.
	// Set by InteractiveMode after TUI creation.
	notifyFunc func(message, level string)

	// widgetSyncFunc is called whenever an extension sets or clears a widget.
	// The callback receives all current widget proxies so the host can sync
	// them into the TUI layout.
	widgetSyncFunc    func(widgets map[string]*PushProxy)
	widgetRequestFunc func(extName, key string, lines []string, opts *extension.ExtensionWidgetOptions)
	// widgetClearFunc is called when an extension clears a widget key the extension processes do not hold (SetWidgetClearFunc).
	widgetClearFunc func(key string)
}

// sessionLogPageBytes sizes one session-log chunk on the wire. Every reader
// pages until the log is complete, so it never limits what an extension sees.
// pig additive (D19): the subprocess wire chunks the log that upstream's
// in-process session manager exposes directly.
const sessionLogPageBytes = 4 * 1024 * 1024

// HostCallbacks provides the agent-loop callbacks that extensions can invoke.
// These map to upstream ExtensionActions (types.ts:1447-1462).
//
// All fields are optional (nil = no-op). They are set after the agent session
// is created, which happens after extensions load. Promise-shaped callbacks
// receive the call context and invoke [extension.CallInitiated] after their
// synchronous prefix has applied; they may then block until completion.
type HostCallbacks struct {
	// SendMessage injects a custom message into the conversation.
	// upstream: types.ts:1448: SendMessageHandler
	SendMessage func(msg extension.CustomMessageRef, opts SendMessageOptions) error

	// SendUserMessage injects a user message into the conversation.
	// upstream: types.ts:1449: SendUserMessageHandler
	SendUserMessage func(content any, opts SendUserMessageOptions) error

	// AppendEntry appends a custom session entry.
	// upstream: types.ts:1450: AppendEntryHandler
	// A non-nil direct carries the identity already allocated in the extension process. direct.Event distinguishes pi.appendEntry (true) from ctx.sessionManager.appendCustomEntry (false). A nil direct asks the host to allocate the identity and emit entry_appended.
	AppendEntry func(customType string, data any, direct *DirectEntryAppend) error

	// AppendUsage appends a model-attributed usage entry to the session.
	// upstream: types.ts:2182: AppendUsageHandler (Pi 49e0b00656, #12654)
	AppendUsage func(record extension.UsageRecord) error

	// Exec runs a local command and returns stdout/stderr/exit status.
	// ExecContext is preferred by production hosts: the call context carries
	// the ordered-initiation mark that ExecCommand reports after process start.
	// Exec remains for direct adapters that cannot report an earlier initiation;
	// those adapters release the call lane when they return.
	// upstream: types.ts:1190
	Exec        func(command string, args []string, opts *extension.ExecOptions) (extension.ExecResult, error)
	ExecContext func(context.Context, string, []string, *extension.ExecOptions) (extension.ExecResult, error)

	// GetSessionName returns the current session name.
	// upstream: types.ts:1452
	GetSessionName func() string

	// GetSessionID returns the current session id.
	// upstream: session-manager.ts session.id getter
	GetSessionID func() string

	// GetSessionFile returns the current session file path.
	// upstream: session-manager.ts getSessionFile()
	GetSessionFile func() string

	// GetLeafID returns the current branch leaf entry id.
	// upstream: session-manager.ts getLeafId()
	GetLeafID func() string

	// GetFlag returns the value of a registered CLI flag for an extension.
	// upstream: types.ts:1145
	GetFlag func(extName, name string) any

	// SetSessionName sets the session name.
	// upstream: types.ts:1451
	SetSessionName func(name string) error

	// SetLabel records what pi.setLabel was given for a session entry: label is the string, an empty one included; a nil label with null set is a
	// label written as null; a nil label without it is the call without a label. Pi writes a different entry for each
	// (session-manager.ts appendLabelChange), and all but a string that is not empty clear the label.
	// Its error fails the extension's call, as upstream appendLabelChange
	// throws.
	// upstream: types.ts:1453
	SetLabel func(entryID string, label *string, null bool) error

	// GetActiveTools returns the currently active tool names.
	// upstream: types.ts:1454
	GetActiveTools func() []string

	// GetAllTools returns metadata about all available tools.
	// upstream: types.ts:1455
	GetAllTools func() []ToolInfo

	// GetSettings returns the effective settings object: global and project settings merged, with overrides. Backs pi.getSettings().
	// upstream: types.ts:2135 (GetSettingsHandler)
	GetSettings func() extension.Settings

	// GetSettingsJSON, when set, returns GetSettings() as JSON in the member order of Pi's settings object, and a state push uses it in
	// GetSettings' place: the host encodes the settings once per change, so a push does not encode them again. The bridge does not change the bytes.
	GetSettingsJSON func() json.RawMessage

	// GetCallableTools returns the tools a nested call can run. Backs ctx.tools.
	// upstream: types.ts:2169 (getCallableTools)
	GetCallableTools func() []extension.AgentTool

	// ExecuteTool runs a nested tool call for the tool call callerID. ctx carries the calling request's cancellation. Backs ctx.executeTool().
	// upstream: types.ts:2162 (executeTool)
	ExecuteTool func(ctx context.Context, callerID, name string, args json.RawMessage, options extension.ExecuteToolOptions) (extension.AgentToolCallOutcome, error)

	// SetActiveTools sets the active tool list.
	// upstream: types.ts:1456
	SetActiveTools func(names []string)

	// RefreshTools reloads tool definitions.
	// upstream: types.ts:1457
	RefreshTools func() error

	// GetCommands returns available slash commands.
	// upstream: types.ts:1458
	GetCommands func() []CommandInfo

	// GetCommandsVersion numbers the states of the catalog GetCommands returns. A push re-encodes the catalog only when the number changes, so it must change whenever GetCommands can return something different, and never repeat. Nil means every push encodes it.
	GetCommandsVersion func() uint64

	// SetModel makes the model object an extension passed the active model. The model has no backend: the Session binds one for its provider.
	// upstream: types.ts:1459
	SetModel func(context.Context, *ai.Model) (bool, error)

	// ResolveModel builds the model a `provider/id` name stands for (CallResolveModel).
	ResolveModel func(context.Context, string) (*ai.Model, error)

	// GetThinkingLevel returns the current thinking level.
	// upstream: types.ts:1460
	GetThinkingLevel func() string

	// SetThinkingLevel sets the thinking level.
	// upstream: types.ts:1461
	SetThinkingLevel func(level string)

	// GetContextUsage returns context window utilization data.
	// upstream: runner.ts:614-617
	GetContextUsage func() *extension.ContextUsage

	// GetSystemPrompt returns the current system prompt text.
	// upstream: runner.ts:620 (getSystemPrompt getter on ExtensionContext)
	GetSystemPrompt func() string

	// GetSystemPromptOptions returns the base inputs pi currently uses to
	// build the system prompt. Backs ctx.getSystemPromptOptions().
	// upstream: runner.ts:653 (createCommandContext getSystemPromptOptions)
	GetSystemPromptOptions func() extension.BuildSystemPromptOptions

	// GetSystemPromptOptionsKey returns a key for the contents of the options GetSystemPromptOptions returns: it changes whenever they change, whether the host replaced the options or an in-process extension wrote the object it was handed, so a state push encodes them again only when the key changes. Nil means every push encodes them.
	GetSystemPromptOptionsKey func() any

	// GetModelInfo returns the active model's object (extension.ModelObject), or nil without a model.
	// upstream: runner.ts:609 (model getter on ExtensionContext)
	GetModelInfo func() json.RawMessage

	// GetModelKey returns the identity of the model GetModelInfo describes: the metadata is a pure function of an immutable model value, so a state push re-encodes it only when the key changes. Nil means every push encodes it.
	GetModelKey func() any

	// GetScopedModels returns the Session's resolved model scope in selection order.
	GetScopedModels func() []extension.ScopedModel

	// GetModel resolves a model object (extension.ModelObject) by provider and model ID through the Session-owned runtime registry; nil when none matches.
	GetModel  func(providerID, modelID string) json.RawMessage
	GetModels func() []json.RawMessage

	// GetBranch was the conversation history as raw session entries.
	//
	// Deprecated: no extension call reads it, and the host never calls it. Extensions read the branch through sessionRead (SessionManager.getBranch) or the state_update session mirror.
	GetBranch func() []json.RawMessage

	// GetEntries was every session entry in append order.
	//
	// Deprecated: no extension call reads it, and the host never calls it. Extensions read the entries through sessionRead (SessionManager.getEntries) or the state_update session mirror.
	GetEntries func() []json.RawMessage

	// GetEntriesPage returns a bounded page at or after cursor, the cursor after
	// that page, whether more entries remain, and the current branch leaf.
	GetEntriesPage func(cursor, maxBytes int) ([]json.RawMessage, int, bool, string)

	// GetMessageEntries returns the entries message_end persisted since cursor, each with the sequence its message was numbered by, and the cursor after them.
	GetMessageEntries func(cursor int) ([]sessionentry.MessageSeq, int)

	// GetModelAuth resolves request auth for a model lookup.
	// upstream: modelRegistry.getApiKeyAndHeaders(model)
	GetModelAuth func(context.Context, string, string) map[string]any

	// Complete performs a one-shot LLM completion.
	// upstream: @mariozechner/pi-ai complete()
	Complete func(context.Context, map[string]any, map[string]any, map[string]any) (map[string]any, error)

	// StreamModel starts a model operation through the Session-owned runtime.
	StreamModel func(context.Context, map[string]any, map[string]any) (*ai.AssistantMessageEventStream, error)

	// GetModelRegistryState returns the state behind upstream ModelRegistry's
	// synchronous reads: the catalog, the available models, each provider's
	// display name, auth status and OAuth use, and the registry error.
	// upstream: model-registry.ts getAll, getAvailable, hasConfiguredAuth,
	// getProviderAuthStatus, getProvider, getProviderDisplayName,
	// isUsingOAuth, getError.
	GetModelRegistryState func() map[string]any

	// GetProviderAuth resolves request auth for a provider, or nil when it has
	// none. upstream: model-registry.ts getProviderAuth(provider)
	GetProviderAuth func(ctx context.Context, provider string) (map[string]any, error)

	// GetAvailableOfType lists the models of one type whose provider has working credentials; provider "" means every provider.
	// upstream: model-registry.ts getAvailableOfType(type, provider?)
	GetAvailableOfType func(ctx context.Context, modelType, provider string) ([]json.RawMessage, error)

	// Classify classifies through the Session runtime with request-time auth. The request is the classifier context object and the result is a ClassifierResult object, both as JSON so the order of questions and answers survives; failures are results, never errors.
	// upstream: model-registry.ts classify(model, context, options?)
	Classify func(ctx context.Context, model map[string]any, request json.RawMessage, options map[string]any) (json.RawMessage, error)

	// GenerateImages generates images through the Session runtime with request-time auth. The request is the images context object and the result is an AssistantImages object, both as JSON; failures are results, never errors.
	// upstream: model-registry.ts generateImages(model, context, options?)
	GenerateImages func(ctx context.Context, model map[string]any, request json.RawMessage, options map[string]any) (json.RawMessage, error)

	// RefreshModelRegistry reloads models.json and refreshes the provider
	// catalogs. allowNetwork nil means the runtime default; providers nil
	// means every provider. upstream: model-registry.ts refresh(options)
	RefreshModelRegistry func(ctx context.Context, allowNetwork *bool, providers []string, force *bool) (map[string]any, error)

	// CreateChildSession builds a child agent session for an extension: Pi's createAgentSession (core/sdk.ts). The session shares the model runtime of the Session the host serves, so providers the extensions registered are available to it. Nil refuses the call.
	CreateChildSession ChildSessionFactory

	// SessionRead answers a ReadonlySessionManager read computed from the
	// host's session: the header facts (method "info"), and for the Go, Rust
	// and Python SDKs the reads their session mirror cannot answer.
	// upstream: session-manager.ts ReadonlySessionManager
	SessionRead func(method string, args json.RawMessage) (any, error)

	// Agent control.

	// IsIdle returns whether the agent is currently idle (not streaming).
	// upstream: types.ts:307
	IsIdle func() bool

	// GetSignal returns the active run's cancellation, or nil while no run is active.
	// upstream: types.ts:2158
	GetSignal func() context.Context

	// IsProjectTrusted returns whether the current project is trusted.
	// upstream: types.ts:332
	IsProjectTrusted func() bool

	// Footer data behind upstream's ReadonlyFooterDataProvider.
	GetGitBranch              func() string
	GetExtensionStatuses      func() map[string]string
	GetAvailableProviderCount func() int

	// Abort cancels the current agent operation.
	// upstream: types.ts:311
	Abort func()

	// HasPendingMessages returns whether there are queued messages waiting.
	// upstream: types.ts:313
	HasPendingMessages func() bool

	// Shutdown triggers a graceful shutdown and exit.
	// upstream: types.ts:315
	Shutdown func()

	// Compact triggers compaction without awaiting completion.
	// upstream: types.ts:319
	Compact func(context.Context, *extension.CompactOptions)

	// Command-only session control.

	// WaitForIdle blocks until the agent finishes streaming.
	// upstream: types.ts:331 (ExtensionCommandContext)
	WaitForIdle func(context.Context) error

	// NewSession starts a new session.
	// upstream: types.ts:333
	NewSession func(context.Context, *extension.NewSessionOptions) (extension.CancelledResult, error)

	// Fork creates a new branch from an entry.
	// upstream: types.ts:340
	Fork func(context.Context, string, *extension.ForkOptions) (extension.CancelledResult, error)

	// NavigateTree moves to a different point in the session tree.
	// upstream: types.ts:346
	NavigateTree func(context.Context, string, *extension.NavigateTreeOptions) (extension.CancelledResult, error)

	// SwitchSession switches to a different session file.
	// upstream: types.ts:352
	SwitchSession func(context.Context, string, *extension.SwitchSessionOptions) (extension.CancelledResult, error)

	// Reload reloads extensions, skills, prompts, themes.
	// upstream: types.ts:358
	Reload func(context.Context) error
}

// SendMessageOptions mirrors upstream options for sendMessage.
// Both fields are optional upstream and their defaults depend on session
// state, so an omitted field stays unset: TriggerTurn is nil and DeliverAs is
// empty.
type SendMessageOptions struct {
	TriggerTurn *bool  `json:"triggerTurn,omitempty"`
	DeliverAs   string `json:"deliverAs,omitempty"` // "steer" | "followUp" | "nextTurn"
	// AfterRun is SendUserMessageOptions.AfterRun for the failure of a message that starts or joins a run (agent-session.ts:3544-3546).
	AfterRun func(report func()) `json:"-"`
}

// SendUserMessageOptions mirrors upstream options for sendUserMessage.
type SendUserMessageOptions struct {
	DeliverAs string `json:"deliverAs,omitempty"` // "steer" | "followUp"
	// ExpandPromptTemplates is Pi's option (types.ts:1792, agent-session.ts:2557): true dispatches extension commands and expands skill commands and prompt templates; absent is false.
	ExpandPromptTemplates *bool `json:"expandPromptTemplates,omitempty"`
	// AfterRun, when set, takes the function that reports a failure of this send. Pi reports it from a catch callback, a microtask after the sending code's run
	// (agent-session.ts:3552-3555), so the host makes the report when that run ends (sync_run_report.go). Nil: the Session reports at once.
	AfterRun func(report func()) `json:"-"`
}

// ToolInfo is one entry of getAllTools on the wire. Mirrors upstream ToolInfo
// (types.ts): the tool definition's name, description, parameter schema and
// prompt guidelines, with the sourceInfo of whatever registered it.
type ToolInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	// PromptGuidelines is omitted when the definition has none, as upstream
	// copies an undefined definition.promptGuidelines.
	PromptGuidelines []string `json:"promptGuidelines,omitempty"`
	// Exposure, Namespace, Annotations and ReachesTools are the tool definition's fields;
	// upstream's Exposure is never absent (a definition without one is "direct").
	// They precede sourceInfo, the member order of upstream's object literal,
	// which a Node extension observes through Object.keys and JSON.stringify.
	// upstream: types.ts:2122-2130 (ToolInfo), agent-session.ts:1498-1510 (getAllTools)
	Exposure     extension.ToolExposure     `json:"exposure,omitempty"`
	Namespace    *extension.ToolNamespace   `json:"namespace,omitempty"`
	Annotations  *extension.ToolAnnotations `json:"annotations,omitempty"`
	ReachesTools ToolInfoReachesTools       `json:"reachesTools,omitzero"`
	// SourceInfo is upstream's SourceInfo object: path, source, scope, origin
	// and an optional baseDir.
	SourceInfo extension.SourceInfo `json:"sourceInfo"`
	// Source is PiG's per-tool source attribution (D23): "builtin", the
	// registering extension's name, or the tool's declared source. It is
	// not part of upstream's ToolInfo, so the replicated state Node
	// extensions read omits it; the getAllTools host call keeps sending it
	// as "source" for SDKs released before sourceInfo existed.
	Source string `json:"-"`
}

// ToolInfoReachesTools is a ToolInfo's reachesTools: the definition's hook, nil
// for a tool that reaches no other tools. A function cannot cross the wire, so
// it encodes as true, the mark an SDK turns into a function that runs the hook
// with [CallToolReachesTools].
//
// upstream: types.ts:2122-2130 (ToolInfo picks reachesTools)
type ToolInfoReachesTools extension.ToolReachesToolsFunc

// MarshalJSON encodes the hook as its mark.
func (ToolInfoReachesTools) MarshalJSON() ([]byte, error) { return []byte("true"), nil }

// CommandInfo is one entry of getCommands on the wire. Mirrors upstream
// SlashCommandInfo (slash-commands.ts): an extension command, prompt template
// or skill, with its source kind and sourceInfo.
type CommandInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Source is "extension", "prompt" or "skill".
	Source     string               `json:"source"`
	SourceInfo extension.SourceInfo `json:"sourceInfo"`
}

// Snapshot returns the current host-side state visible to the extension via
// upstream-faithful synchronous getters.
//
// The result is suitable for the protocol's [StatePayload]: callers send it
// at handshake time (embedded in [ReadyPayload]) and on host-side state
// changes via "state_update" notifies.
// Snapshot builds the state pushed to one extension. cursor is how many
// session entries that extension already holds. wantSessionLog reports whether
// it has ever read the log; when false no entries are sent, because an
// extension that never inspects the session would otherwise hold a full copy
// of it in resident memory for nothing.
func (b *UIBridge) Snapshot(flagNames []string, cursor int, wantSessionLog bool) *StatePayload {
	b.mu.RLock()
	actions := b.actions
	uiCtx := b.uiCtx
	terminalCapabilities := b.terminalCapabilities
	theme := b.theme
	keybindings := b.keybindings
	mcpServers := b.mcpServers
	frontend := b.frontend
	b.mu.RUnlock()

	// Upstream runner.ts:578-580 reports UI availability from the bound context.
	// A catalog the host has no source for stays the explicit null the wire always carried, which the runtime reads as an empty list.
	state := &StatePayload{Commands: json.RawMessage("null"), IsIdle: true, HasUI: uiCtx != nil && uiCtx != extension.NoopUIContext, Frontend: frontend, ProjectTrusted: true, ScopedModels: []scopedModelSnapshot{}, McpServers: []extension.RegisteredMcpServer{}}
	// pi.getMcpServers() is synchronous upstream (types.ts:1839), so the SDKs answer it from state.
	if mcpServers != nil {
		state.McpServers = mcpServers()
	}
	// The Node runtime answers getEditorText, getToolsExpanded, and
	// getAllThemes synchronously, matching the in-process API, so it cannot
	// make a host call for them. The host pushes state immediately before
	// dispatching a tool, command, or event handler, so these are current when
	// an extension reads them. They come from the UI context rather than the
	// host actions, so they are filled before the unbound-actions return.
	state.UIAbilities = b.views.Abilities()
	if terminalCapabilities != nil {
		caps := terminalCapabilities()
		state.TerminalCapabilities = &caps
	}
	if theme != nil {
		state.Theme = theme()
	}
	if keybindings != nil {
		state.Keybindings = keybindings()
	}
	if ui := uiCtx; ui != nil {
		state.EditorText = ui.GetEditorText()
		state.ToolsExpanded = ui.GetToolsExpanded()
		for _, m := range ui.GetAllThemes() {
			state.AllThemes = append(state.AllThemes, themeMetaDTO{Name: m.Name, Path: m.Path})
		}
	}
	if len(flagNames) > 0 {
		state.Flags = make(map[string]json.RawMessage, len(flagNames))
		for _, name := range flagNames {
			val := b.flagValue(actions, "", name)
			if val == nil {
				state.Flags[name] = json.RawMessage("null")
				continue
			}
			if raw, err := json.Marshal(val); err == nil {
				state.Flags[name] = raw
			}
		}
	}
	if actions == nil {
		return state
	}
	// pi.getSettings() is synchronous upstream (types.ts:1708).
	switch {
	case actions.GetSettingsJSON != nil:
		state.Settings = actions.GetSettingsJSON()
	case actions.GetSettings != nil:
		if encoded, err := json.Marshal(actions.GetSettings()); err == nil {
			state.Settings = encoded
		}
	}
	if actions.GetCommands != nil {
		if encoded, ok := b.commandsWire(actions); ok {
			state.Commands = encoded
		}
	}
	if actions.GetThinkingLevel != nil {
		state.ThinkingLevel = actions.GetThinkingLevel()
	}
	if actions.GetModelInfo != nil {
		state.Model = b.modelWire(actions)
	}
	if actions.GetScopedModels != nil {
		state.ScopedModels = snapshotScopedModels(actions.GetScopedModels())
	}
	if actions.GetSessionID != nil || actions.GetSessionName != nil || actions.GetSessionFile != nil || actions.GetLeafID != nil || actions.GetEntriesPage != nil || actions.SessionRead != nil {
		state.Session = &SessionStatePayload{}
		if actions.SessionRead != nil {
			if info, err := actions.SessionRead("info", nil); err == nil {
				state.Session.Info, _ = json.Marshal(info)
			}
		}
		if actions.GetSessionID != nil {
			state.Session.SessionID = actions.GetSessionID()
		}
		if actions.GetSessionName != nil {
			state.Session.SessionName = actions.GetSessionName()
		}
		if actions.GetSessionFile != nil {
			state.Session.SessionFile = actions.GetSessionFile()
		}
		if actions.GetLeafID != nil {
			state.Session.LeafID = actions.GetLeafID()
		}
		if actions.GetEntriesPage != nil && wantSessionLog {
			state.Session.EntriesAppended, state.Session.EntryCount, state.Session.EntriesRemaining, _ = actions.GetEntriesPage(cursor, sessionLogPageBytes)
		}
	}
	if actions.IsIdle != nil {
		state.IsIdle = actions.IsIdle()
	}
	if actions.IsProjectTrusted != nil {
		state.ProjectTrusted = actions.IsProjectTrusted()
	}
	if actions.GetGitBranch != nil || actions.GetExtensionStatuses != nil || actions.GetAvailableProviderCount != nil {
		state.FooterData = &FooterDataPayload{}
		if actions.GetGitBranch != nil {
			state.FooterData.GitBranch = actions.GetGitBranch()
		}
		if actions.GetExtensionStatuses != nil {
			state.FooterData.ExtensionStatuses = actions.GetExtensionStatuses()
		}
		if actions.GetAvailableProviderCount != nil {
			state.FooterData.AvailableProviderCount = actions.GetAvailableProviderCount()
		}
	}
	if actions.HasPendingMessages != nil {
		state.HasPendingMessages = actions.HasPendingMessages()
	}
	if actions.GetSystemPrompt != nil {
		state.SystemPrompt = actions.GetSystemPrompt()
	}
	// ExtensionCommandContext.getSystemPromptOptions (types.ts:355) is
	// synchronous upstream, so the Node runtime answers it from state.
	if actions.GetSystemPromptOptions != nil {
		if encoded, ok := b.systemPromptOptionsWire(actions); ok {
			state.SystemPromptOptions = encoded
		}
	}
	return state
}

// systemPromptOptionsWire is the encoded system prompt options for a state push, made once for each key the host reports.
func (b *UIBridge) systemPromptOptionsWire(actions *HostCallbacks) (json.RawMessage, bool) {
	if actions.GetSystemPromptOptionsKey == nil {
		encoded, err := json.Marshal(actions.GetSystemPromptOptions())
		return encoded, err == nil
	}
	key := actions.GetSystemPromptOptionsKey()
	if key == nil {
		encoded, err := json.Marshal(actions.GetSystemPromptOptions())
		return encoded, err == nil
	}
	b.mu.Lock()
	if b.optionsCache.valid && b.optionsCache.key == key {
		encoded := b.optionsCache.encoded
		b.mu.Unlock()
		return encoded, true
	}
	b.mu.Unlock()
	encoded, err := json.Marshal(actions.GetSystemPromptOptions())
	if err != nil {
		return nil, false
	}
	// The Session can replace its options between the two reads; an encoding is kept only for a key that held across them.
	if actions.GetSystemPromptOptionsKey() != key {
		return encoded, true
	}
	b.mu.Lock()
	b.optionsCache.key, b.optionsCache.encoded, b.optionsCache.valid = key, encoded, true
	b.mu.Unlock()
	return encoded, true
}

// messageEntries returns the message entries persisted since cursor and the cursor after them.
func (b *UIBridge) messageEntries(cursor int) ([]sessionentry.MessageSeq, int) {
	b.mu.RLock()
	get := b.actions.GetMessageEntries
	b.mu.RUnlock()
	if get == nil {
		return nil, cursor
	}
	return get(cursor)
}

// SetThemeFunc registers the source of the host's active theme palette,
// which every state snapshot carries.
func (b *UIBridge) SetThemeFunc(fn func() any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.theme = fn
}

// SetKeybindingsFunc registers the source of the host's resolved keybinding
// table, which every state snapshot carries.
func (b *UIBridge) SetKeybindingsFunc(fn func() any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.keybindings = fn
}

// SetTerminalCapabilitiesFunc registers the source of the host terminal's
// resolved capabilities, sent to extensions with every state snapshot.
func (b *UIBridge) SetTerminalCapabilitiesFunc(fn func() TerminalCapabilitiesPayload) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.terminalCapabilities = fn
}

// SetFrontend records whether a frontend session draws the interactive mode
// and, when that changes, pushes a state_update so extensions see
// StatePayload.frontend: Node derives views and the SDKs send frontend-only
// annotations only while it is true. The push runs on the bridge's owned
// worker, off the caller's goroutine, because the caller is the UI loop and a
// push waits on every extension's connection.
//
// pig additive (D107): stock PiG has no frontend and never sets it.
func (b *UIBridge) SetFrontend(on bool) {
	b.mu.Lock()
	changed := b.frontend != on
	b.frontend = on
	b.mu.Unlock()
	if !changed {
		return
	}
	b.schedulePush()
}

// schedulePush asks the push worker for one state_update; requests made while a push runs coalesce.
func (b *UIBridge) schedulePush() {
	w := &b.frontendPush
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	w.pending = true
	if !w.started {
		w.started = true
		w.wg.Go(b.runFrontendPushes)
	}
}

// runFrontendPushes pushes one state_update per batch of changes and ends
// when none is pending or StopFrontendPushes stopped it.
func (b *UIBridge) runFrontendPushes() {
	w := &b.frontendPush
	for {
		w.mu.Lock()
		if !w.pending || w.stopped {
			w.started = false
			w.mu.Unlock()
			return
		}
		w.pending = false
		w.mu.Unlock()
		b.mu.RLock()
		push := b.OnStateChanged
		b.mu.RUnlock()
		if push != nil {
			push()
		}
	}
}

// StopFrontendPushes stops the SetFrontend push worker and waits for a push
// in flight; later SetFrontend changes update the flag without a push.
func (b *UIBridge) StopFrontendPushes() {
	w := &b.frontendPush
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
	w.wg.Wait()
}

func NewUIBridge(invalidateTUI func()) *UIBridge {
	b := &UIBridge{
		widgets:         make(map[string]*PushProxy),
		widgetOwners:    make(map[string]widgetOwner),
		surfaceOwners:   make(map[string]surfaceOwner),
		customOverlays:  make(map[string]extension.RemoteOverlayHandle),
		extConns:        make(map[string]*Conn),
		viewSuperseded:  make(map[*Conn]struct{}),
		editorsByConn:   make(map[string]*editorProxy),
		modelStreams:    make(map[modelStreamKey]context.CancelFunc),
		uiCtx:           extension.NoopUIContext,
		pendingStatuses: make(map[string]*string),
		invalidateTUI:   invalidateTUI,
	}
	b.views = uiview.New(uiview.Options{KnownKind: knownViewKind})
	b.views.OnAbilities(b.schedulePush)
	return b
}

// SetInvalidate replaces the TUI invalidation callback. Thread-safe.
// Called by InteractiveMode after TUI creation to wire live rendering.
//
// pig-specific: no upstream equivalent.
func (b *UIBridge) SetInvalidate(fn func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if fn == nil {
		fn = func() {}
	}
	b.invalidateTUI = fn
}

// Invalidate requests a TUI render using the current host callback.
func (b *UIBridge) Invalidate() {
	b.mu.RLock()
	fn := b.invalidateTUI
	b.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (b *UIBridge) SetWidth(width int) {
	if width <= 0 {
		return
	}
	b.mu.Lock()
	b.currentWidth = width
	b.mu.Unlock()
}

// SetUIContext upgrades the UI context from noop to the real TUI. Thread-safe.
// Called by InteractiveMode after TUI creation.
func (b *UIBridge) SetUIContext(ctx extension.UIContext) {
	// The replay paints each slot's current value, so it holds the slot mutexes a later call takes; otherwise the replay can paint over a call applied after it read the value.
	b.headerMu.Lock()
	defer b.headerMu.Unlock()
	b.footerMu.Lock()
	defer b.footerMu.Unlock()
	b.spritesMu.Lock()
	defer b.spritesMu.Unlock()
	b.mu.Lock()
	if ctx == nil {
		ctx = extension.NoopUIContext
	}
	b.uiCtx = ctx
	ready := ctx != extension.NoopUIContext
	b.uiReady = ready
	statuses := maps.Clone(b.pendingStatuses)
	footerSet, footer := b.pendingFooterSet, extension.FrameFooter(b.pendingFooter, b.pendingFooterW)
	headerSet, header := b.pendingHeaderSet, extension.FrameHeader(b.pendingHeader, b.pendingHeaderW)
	if b.pendingFooterView != nil {
		footer = extension.ViewFooter(*b.pendingFooterView)
	}
	if b.pendingHeaderView != nil {
		header = extension.ViewHeader(*b.pendingHeaderView)
	}
	if b.pendingFooterClear {
		footer = nil
	}
	if b.pendingHeaderClear {
		header = nil
	}
	pendingLogin := cloneLoginDefinition(b.pendingLogin)
	sprites := b.sprites
	conns := make([]*Conn, 0, len(b.extConns))
	for _, conn := range b.extConns {
		conns = append(conns, conn)
	}
	b.mu.Unlock()
	if ready {
		for key, text := range statuses {
			setStatus(ctx, key, text)
		}
		if editor := b.activeEditor(); editor != nil {
			ctx.SetEditorComponent(extension.RemoteEditorFactory(editor))
		}
		if footerSet {
			ctx.SetFooter(footer)
		}
		if registrar, ok := ctx.(extension.SpriteRegistrar); ok {
			for _, owner := range slices.Sorted(maps.Keys(sprites)) {
				for _, definition := range sprites[owner] {
					// A sprite the new UI rejects (its ID taken there) stays out of that UI's catalogue.
					_ = registrar.RegisterSprite(owner, definition)
				}
			}
		}
		if pendingLogin != nil {
			if err := ctx.SetLogin(*pendingLogin); err == nil {
				b.mu.Lock()
				b.pendingLogin = nil
				b.pendingHeaderSet = false
				b.pendingHeader = nil
				b.pendingHeaderView = nil
				b.mu.Unlock()
			}
		} else if headerSet {
			ctx.SetHeader(header)
		}
	}

	theme := ctx.Theme()
	if theme == nil {
		return
	}
	args, err := json.Marshal(theme)
	if err != nil {
		return
	}
	for _, conn := range conns {
		_ = conn.Send(&Envelope{
			Type: MsgNotify,
			Notify: &NotifyPayload{
				Method: "theme_change",
				Args:   args,
			},
		})
	}
}

// SetNotifyFunc sets the function used to render notifications in the chat area.
// Thread-safe. Called by InteractiveMode after TUI creation.
func (b *UIBridge) SetNotifyFunc(fn func(message, level string)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.notifyFunc = fn
}

// SetWidgetSyncFunc sets a callback invoked whenever an extension widget
// is set or cleared. The callback receives all current widget proxies.
// The host uses this to sync PushProxy components into the TUI layout.
// PushProxy implements Render(int)[]string + Invalidate() which matches
// tui.Component via structural typing.
func (b *UIBridge) SetWidgetSyncFunc(fn func(widgets map[string]*PushProxy)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.widgetSyncFunc = fn
}

// SetWidgetClearFunc sets a callback for an extension clearing a widget key the extension processes do not hold: the key is one
// namespace with the host-process extensions' widgets, so the host clears its own widget under the key (Pi's setExtensionWidget).
func (b *UIBridge) SetWidgetClearFunc(fn func(key string)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.widgetClearFunc = fn
}

// RemoveWidget drops the extension processes' widget under key, as a host-process extension setting the same key replaces it. It
// does not call the widget sync callback: the caller lays its widgets out itself.
func (b *UIBridge) RemoveWidget(key string) {
	b.mu.Lock()
	proxy, ok := b.widgets[key]
	delete(b.widgets, key)
	delete(b.widgetOwners, key)
	b.mu.Unlock()
	// Clear outside b.mu: it requests a render through b.Invalidate.
	if ok {
		proxy.Clear()
	}
}

// ResetExtensionUI drops what the extension processes put on screen that Pi's resetExtensionUI resets (interactive-mode.ts), when a
// /reload begins and before a Session replacement: every widget they set (clearExtensionWidgets), and it tells the widget sync
// callback; the statuses, the footer and the header the bridge keeps to show a UI bound later; and their terminal input listeners. The
// UI resets what it draws itself. The connection of a footer or header factory is told that its surface is retired, as Pi disposes the
// component, and a frame the factory renders afterwards is not installed. What an extension sets after the reset is its own.
func (b *UIBridge) ResetExtensionUI() {
	b.headerMu.Lock()
	b.footerMu.Lock()
	b.mu.Lock()
	widgets := make([]*PushProxy, 0, len(b.widgets))
	for key, proxy := range b.widgets {
		widgets = append(widgets, proxy)
		delete(b.widgets, key)
		delete(b.widgetOwners, key)
	}
	clear(b.pendingStatuses)
	retired := maps.Clone(b.surfaceOwners)
	clear(b.surfaceOwners)
	b.pendingFooterSet, b.pendingFooterClear, b.pendingFooter, b.pendingFooterView = false, false, nil, nil
	b.pendingHeaderSet, b.pendingHeaderClear, b.pendingHeader, b.pendingHeaderView = false, false, nil, nil
	if b.footerView != nil {
		b.footerView.close()
		b.footerView, b.footerViewConn = nil, nil
	}
	if b.headerView != nil {
		b.headerView.close()
		b.headerView, b.headerViewConn = nil, nil
	}
	listeners := b.terminalInputSubs
	b.terminalInputSubs = nil
	b.mu.Unlock()
	b.footerMu.Unlock()
	b.headerMu.Unlock()
	for kind, owner := range retired {
		if owner.conn == nil || owner.id == 0 {
			continue
		}
		args, _ := json.Marshal(struct {
			Kind      string `json:"kind"`
			SurfaceID int    `json:"surfaceId"`
		}{kind, owner.id})
		_ = owner.conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: "ui.surface_retired", Args: args}})
	}
	for _, retire := range listeners {
		retire()
	}
	// Clear outside b.mu: it requests a render through b.Invalidate.
	for _, proxy := range widgets {
		proxy.Clear()
	}
	if len(widgets) > 0 {
		b.notifyWidgetSync()
	}
}

// SetWidgetRequestFunc installs a mode-specific serialized-widget observer.
func (b *UIBridge) SetWidgetRequestFunc(fn func(extName, key string, lines []string, opts *extension.ExtensionWidgetOptions)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.widgetRequestFunc = fn
}

// hostCallbacks returns the bound host callbacks, or nil.
func (b *UIBridge) hostCallbacks() *HostCallbacks {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.actions
}

// SetActions sets the agent-loop callbacks. Thread-safe.
// Called after the agent session is fully initialized.
// SetChildSessionDepth records the nesting depth of the session this bridge serves (0 for top-level)
// and the maximum child-session depth allowed under it (<= 0 uses [DefaultMaxChildSessionDepth]).
func (b *UIBridge) SetChildSessionDepth(depth, maxDepth int) {
	b.mu.Lock()
	b.childDepth = depth
	b.maxChildDepth = maxDepth
	b.mu.Unlock()
}

// ChildSessionDepth returns the session nesting depth and the effective maximum child depth.
func (b *UIBridge) ChildSessionDepth() (depth, maxDepth int) {
	b.mu.RLock()
	depth = b.childDepth
	maxDepth = b.maxChildDepth
	b.mu.RUnlock()
	if maxDepth <= 0 {
		maxDepth = DefaultMaxChildSessionDepth
	}
	return depth, maxDepth
}

func (b *UIBridge) SetActions(actions *HostCallbacks) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.actions = actions
	b.modelCatalogEncoder = nil
	b.modelCache.valid = false
	b.commandsCache.version = 0
}

// BindCommandActions binds the non-nil command-context actions to the host
// actions subprocess extensions call, as Runner.BindCommandActions does for
// in-process extensions. A nil action keeps the one already bound.
func (b *UIBridge) BindCommandActions(actions extension.CommandActions) {
	if actions.WaitForIdleBlocks != nil {
		b.mu.Lock()
		b.waitForIdleBlocks = actions.WaitForIdleBlocks
		b.mu.Unlock()
	}
	// Upstream's waitForIdle has no effect to apply before it returns its
	// Promise, so the call is initiated before it waits for the session.
	if actions.WaitForIdleContext != nil {
		b.SetHostAction("waitForIdle", func(ctx context.Context) error {
			extension.CallInitiated(ctx)
			return actions.WaitForIdleContext(ctx)
		})
	} else if actions.WaitForIdle != nil {
		b.SetHostAction("waitForIdle", func(ctx context.Context) error {
			extension.CallInitiated(ctx)
			return actions.WaitForIdle()
		})
	}
	if actions.NewSessionContext != nil {
		b.SetHostAction("newSession", actions.NewSessionContext)
	} else if actions.NewSession != nil {
		b.SetHostAction("newSession", func(ctx context.Context, opts *extension.NewSessionOptions) (extension.CancelledResult, error) {
			result, err := actions.NewSession(opts)
			extension.CallInitiated(ctx)
			return result, err
		})
	}
	if actions.ForkContext != nil {
		b.SetHostAction("fork", actions.ForkContext)
	} else if actions.Fork != nil {
		b.SetHostAction("fork", func(ctx context.Context, entryID string, opts *extension.ForkOptions) (extension.CancelledResult, error) {
			result, err := actions.Fork(entryID, opts)
			extension.CallInitiated(ctx)
			return result, err
		})
	}
	if actions.NavigateTreeContext != nil {
		b.SetHostAction("navigateTree", actions.NavigateTreeContext)
	} else if actions.NavigateTree != nil {
		b.SetHostAction("navigateTree", func(ctx context.Context, targetID string, opts *extension.NavigateTreeOptions) (extension.CancelledResult, error) {
			result, err := actions.NavigateTree(targetID, opts)
			extension.CallInitiated(ctx)
			return result, err
		})
	}
	if actions.SwitchSessionContext != nil {
		b.SetHostAction("switchSession", actions.SwitchSessionContext)
	} else if actions.SwitchSession != nil {
		b.SetHostAction("switchSession", func(ctx context.Context, path string, opts *extension.SwitchSessionOptions) (extension.CancelledResult, error) {
			result, err := actions.SwitchSession(path, opts)
			extension.CallInitiated(ctx)
			return result, err
		})
	}
	if actions.ReloadContext != nil {
		b.SetHostAction("reload", actions.ReloadContext)
	} else if actions.Reload != nil {
		b.SetHostAction("reload", func(ctx context.Context) error {
			err := actions.Reload()
			extension.CallInitiated(ctx)
			return err
		})
	}
}

// RunSignal returns the active run's cancellation, or nil while no run is active or the host bound none.
func (b *UIBridge) RunSignal() context.Context {
	b.mu.Lock()
	var get func() context.Context
	if b.actions != nil {
		get = b.actions.GetSignal
	}
	b.mu.Unlock()
	if get == nil {
		return nil
	}
	return get()
}

// RunSignalChanged tells the Host that a run began or ended, so every runtime learns the new ctx.signal without waiting for its next request.
// Upstream's `ctx.signal` is a getter over `agent.signal` (runner.ts:917-920, agent.ts:336-338), live at every read; the Session or interactive owner reports each change here, after its agent's run state has changed.
func (b *UIBridge) RunSignalChanged() {
	b.mu.Lock()
	changed := b.OnRunSignalChanged
	b.mu.Unlock()
	if changed != nil {
		changed()
	}
}

// HostStateChanged tells the Host that state the runtimes replicate (the model, the thinking level, the session name, the settings, the MCP server list, the theme palette) changed without an extension call or an event to the extension, so every runtime learns it without waiting for its next request.
// Upstream's `ctx.model`, `pi.getSettings()`, `pi.getSessionName()`, `pi.getMcpServers()` and `ctx.ui.theme` read the live Session, the MCP registry and the global theme at every call (runner.ts:906, loader.ts:411-414 and 495-497, interactive-mode.ts:2665); a runtime replicates them, so a timer or thread that reads between two requests sees the host's value only when the host pushes it. The owner of the change reports it here, after the state changed. It returns at once: the push runs on a task the Host joins at Shutdown, because the owner may be the UI loop, which never waits for an extension.
func (b *UIBridge) HostStateChanged() {
	b.mu.RLock()
	changed := b.OnHostStateChanged
	b.mu.RUnlock()
	if changed != nil {
		changed()
	}
}

// HostStateChanging tells the Host that the Session's model, session id, name or file is about to change, and HostStateSettled that the change was reported through [UIBridge.HostStateChanged]. A host call can read the new state before the owner reports it, and its reply must not outrun the push of that state to the runtime that made it, so the Host flushes the state before every reply while a change is in flight. Every HostStateChanging has one HostStateSettled; both return at once.
func (b *UIBridge) HostStateChanging() {
	b.mu.RLock()
	changing := b.OnHostStateChanging
	b.mu.RUnlock()
	if changing != nil {
		changing()
	}
}

// HostStateSettled ends the change HostStateChanging began.
func (b *UIBridge) HostStateSettled() {
	b.mu.RLock()
	settled := b.OnHostStateSettled
	b.mu.RUnlock()
	if settled != nil {
		settled()
	}
}

// SetHostAction sets a single host callback by name. Thread-safe.
// This allows the interactive mode to wire callbacks one-by-one without
// importing the HostCallbacks type (avoiding circular deps).
//
// Accepted function signatures per key:
//   - "getFlag":          func(string, string) any
//   - "getActiveTools":   func() []string
//   - "getAllTools":      func() []ToolInfo
//   - "getSettings":      func() extension.Settings
//   - "getSettingsJSON":  func() json.RawMessage
//   - "getCallableTools": func() []extension.AgentTool
//   - "executeTool":      func(context.Context, string, string, json.RawMessage, extension.ExecuteToolOptions) (extension.AgentToolCallOutcome, error)
//   - "getCommands":      func() []CommandInfo
//   - "getThinkingLevel": func() string
//   - "setThinkingLevel": func(string)
//   - "getContextUsage":  func() *extension.ContextUsage
//   - "getSystemPrompt":  func() string
//   - "getSessionName":   func() string
//   - "getSessionID":     func() string
//   - "getSessionFile":   func() string
//   - "getLeafID":       func() string
//   - "exec":            func(context.Context, string, []string, *extension.ExecOptions) (extension.ExecResult, error)
//     OR func(string, []string, *extension.ExecOptions) (extension.ExecResult, error)
//   - "sendMessage":     func(extension.CustomMessageRef, SendMessageOptions) error
//   - "sendUserMessage": func(any, SendUserMessageOptions) error
//   - "appendEntry":     func(string, any, *DirectEntryAppend) error
//   - "setLabel":        func(string, *string, bool) error
//   - "setActiveTools":  func([]string)
//   - "refreshTools":    func() error
//   - "setModel":        func(context.Context, *ai.Model) (bool, error)
//   - "resolveModel":    func(context.Context, string) (*ai.Model, error)
//   - "isIdle":          func() bool
//   - "getSignal":       func() context.Context
//   - "abort":           func()
//   - "hasPendingMessages": func() bool
//   - "shutdown":        func()
//   - "compact":         func(context.Context, *extension.CompactOptions)
//   - "waitForIdle":     func(context.Context) error
//   - "reload":          func(context.Context) error
//   - "getModelAuth":    func(context.Context, string, string) map[string]any
//   - "complete":        func(context.Context, map[string]any, map[string]any, map[string]any) (map[string]any, error)
//   - "setSessionName":   func(string)
func (b *UIBridge) SetHostAction(key string, fn any) {
	b.mu.Lock()
	if b.actions == nil {
		b.actions = &HostCallbacks{}
	}
	switch key {
	case "getFlag":
		b.actions.GetFlag = fn.(func(string, string) any)
	case "getActiveTools":
		b.actions.GetActiveTools = fn.(func() []string)
	case "getAllTools":
		b.actions.GetAllTools = fn.(func() []ToolInfo)
	case "getSettings":
		b.actions.GetSettings = fn.(func() extension.Settings)
	case "getSettingsJSON":
		b.actions.GetSettingsJSON = fn.(func() json.RawMessage)
	case "getCallableTools":
		b.actions.GetCallableTools = fn.(func() []extension.AgentTool)
	case "executeTool":
		b.actions.ExecuteTool = fn.(func(context.Context, string, string, json.RawMessage, extension.ExecuteToolOptions) (extension.AgentToolCallOutcome, error))
	case "getCommands":
		b.actions.GetCommands = fn.(func() []CommandInfo)
		b.commandsCache.version = 0
	case "getCommandsVersion":
		b.actions.GetCommandsVersion = fn.(func() uint64)
		b.commandsCache.version = 0
	case "getThinkingLevel":
		b.actions.GetThinkingLevel = fn.(func() string)
	case "setThinkingLevel":
		b.actions.SetThinkingLevel = fn.(func(string))
	case "getContextUsage":
		b.actions.GetContextUsage = fn.(func() *extension.ContextUsage)
	case "getSystemPrompt":
		b.actions.GetSystemPrompt = fn.(func() string)
	case "getSystemPromptOptions":
		b.actions.GetSystemPromptOptions = fn.(func() extension.BuildSystemPromptOptions)
		b.optionsCache.valid = false
	case "getSystemPromptOptionsKey":
		b.actions.GetSystemPromptOptionsKey = fn.(func() any)
		b.optionsCache.valid = false
	case "exec":
		switch f := fn.(type) {
		case func(context.Context, string, []string, *extension.ExecOptions) (extension.ExecResult, error):
			b.actions.ExecContext = f
		case func(string, []string, *extension.ExecOptions) (extension.ExecResult, error):
			b.actions.Exec = f
		default:
			b.mu.Unlock()
			panic(fmt.Sprintf("SetHostAction: invalid exec action %T", fn))
		}
	case "sendMessage":
		b.actions.SendMessage = fn.(func(extension.CustomMessageRef, SendMessageOptions) error)
	case "sendUserMessage":
		b.actions.SendUserMessage = fn.(func(any, SendUserMessageOptions) error)
	case "appendEntry":
		b.actions.AppendEntry = fn.(func(string, any, *DirectEntryAppend) error)
	case "appendUsage":
		b.actions.AppendUsage = fn.(func(extension.UsageRecord) error)
	case "setLabel":
		b.actions.SetLabel = fn.(func(string, *string, bool) error)
	case "setActiveTools":
		b.actions.SetActiveTools = fn.(func([]string))
	case "refreshTools":
		b.actions.RefreshTools = fn.(func() error)
	case "setModel":
		b.actions.SetModel = fn.(func(context.Context, *ai.Model) (bool, error))
	case CallResolveModel:
		b.actions.ResolveModel = fn.(func(context.Context, string) (*ai.Model, error))
	case "isIdle":
		b.actions.IsIdle = fn.(func() bool)
	case "getSignal":
		b.actions.GetSignal = fn.(func() context.Context)
	case "isProjectTrusted":
		b.actions.IsProjectTrusted = fn.(func() bool)
	case "getGitBranch":
		b.actions.GetGitBranch = fn.(func() string)
	case "getExtensionStatuses":
		b.actions.GetExtensionStatuses = fn.(func() map[string]string)
	case "getAvailableProviderCount":
		b.actions.GetAvailableProviderCount = fn.(func() int)
	case "abort":
		b.actions.Abort = fn.(func())
	case "hasPendingMessages":
		b.actions.HasPendingMessages = fn.(func() bool)
	case "shutdown":
		b.actions.Shutdown = fn.(func())
	case "compact":
		b.actions.Compact = fn.(func(context.Context, *extension.CompactOptions))
	case "waitForIdle":
		b.actions.WaitForIdle = fn.(func(context.Context) error)
	case "newSession":
		b.actions.NewSession = fn.(func(context.Context, *extension.NewSessionOptions) (extension.CancelledResult, error))
	case "fork":
		b.actions.Fork = fn.(func(context.Context, string, *extension.ForkOptions) (extension.CancelledResult, error))
	case "navigateTree":
		b.actions.NavigateTree = fn.(func(context.Context, string, *extension.NavigateTreeOptions) (extension.CancelledResult, error))
	case "switchSession":
		b.actions.SwitchSession = fn.(func(context.Context, string, *extension.SwitchSessionOptions) (extension.CancelledResult, error))
	case "reload":
		b.actions.Reload = fn.(func(context.Context) error)
	case "getScopedModels":
		b.actions.GetScopedModels = fn.(func() []extension.ScopedModel)
	case "getModelInfo":
		b.actions.GetModelInfo = fn.(func() json.RawMessage)
		b.modelCache.valid = false
	case "getModelKey":
		b.actions.GetModelKey = fn.(func() any)
		b.modelCache.valid = false
	case "getModel":
		b.actions.GetModel = fn.(func(string, string) json.RawMessage)
	case "getModels":
		b.actions.GetModels = fn.(func() []json.RawMessage)
		b.modelCatalogEncoder = nil
	case "getBranch":
		// Deprecated key: kept so a caller that sets it does not panic; nothing reads it.
		b.actions.GetBranch = fn.(func() []json.RawMessage)
	case "getEntries":
		// Deprecated key: kept so a caller that sets it does not panic; nothing reads it.
		b.actions.GetEntries = fn.(func() []json.RawMessage)
	case "getEntriesPage":
		b.actions.GetEntriesPage = fn.(func(int, int) ([]json.RawMessage, int, bool, string))
	case "getMessageEntries":
		b.actions.GetMessageEntries = fn.(func(int) ([]sessionentry.MessageSeq, int))
	case "getSessionID":
		b.actions.GetSessionID = fn.(func() string)
	case "getSessionFile":
		b.actions.GetSessionFile = fn.(func() string)
	case "getLeafID":
		b.actions.GetLeafID = fn.(func() string)
	case "getModelAuth":
		b.actions.GetModelAuth = fn.(func(context.Context, string, string) map[string]any)
	case "complete":
		b.actions.Complete = fn.(func(context.Context, map[string]any, map[string]any, map[string]any) (map[string]any, error))
	case "streamModel":
		b.actions.StreamModel = fn.(func(context.Context, map[string]any, map[string]any) (*ai.AssistantMessageEventStream, error))
	case "getSessionName":
		b.actions.GetSessionName = fn.(func() string)
	case "getModelRegistryState":
		b.actions.GetModelRegistryState = fn.(func() map[string]any)
	case "getProviderAuth":
		b.actions.GetProviderAuth = fn.(func(context.Context, string) (map[string]any, error))
	case "getAvailableOfType":
		b.actions.GetAvailableOfType = fn.(func(context.Context, string, string) ([]json.RawMessage, error))
	case "classify":
		b.actions.Classify = fn.(func(context.Context, map[string]any, json.RawMessage, map[string]any) (json.RawMessage, error))
	case "generateImages":
		b.actions.GenerateImages = fn.(func(context.Context, map[string]any, json.RawMessage, map[string]any) (json.RawMessage, error))
	case "refreshModelRegistry":
		b.actions.RefreshModelRegistry = fn.(func(context.Context, *bool, []string, *bool) (map[string]any, error))
	case "createChildSession":
		b.actions.CreateChildSession = fn.(ChildSessionFactory)
	case "sessionRead":
		b.actions.SessionRead = fn.(func(string, json.RawMessage) (any, error))
	case "setSessionName":
		b.actions.SetSessionName = fn.(func(string) error)
	default:
		b.mu.Unlock()
		// Every key is a literal in pig's own startup wiring, so an unknown one
		// is a typo that would otherwise leave the action unbound and the
		// capability silently missing from every extension.
		panic(fmt.Sprintf("SetHostAction: unknown action %q", key))
	}
	b.mu.Unlock()
	if key == "getModels" || key == "getModelRegistryState" {
		b.PublishModelCatalog()
	}
}

// HandleCall processes an extension→host call message and returns the result.
// This is the main dispatch point for ALL extension API methods:
//
//   - UI methods: ui.notify, ui.setStatus, ui.select, ui.confirm, ui.input,
//     ui.setWidget, ui.setWorkingIndicator, ui.setWorkingMessage,
//     ui.setHiddenThinkingLabel, ui.setFooter, ui.setHeader, ui.setTitle,
//     ui.custom, ui.pasteToEditor, ui.setEditorText, ui.getEditorText,
//     ui.editor, ui.setEditorComponent, ui.addAutocompleteProvider,
//     ui.onTerminalInput, ui.theme, ui.getAllThemes, ui.getTheme,
//     ui.setTheme, ui.getToolsExpanded, ui.setToolsExpanded
//   - Action methods: sendMessage, sendUserMessage, appendEntry,
//     getSessionName, setSessionName, setLabel, getActiveTools,
//     getAllTools, setActiveTools, refreshTools, getCommands,
//     setModel, getThinkingLevel, setThinkingLevel
func (b *UIBridge) HandleCall(extName string, call *CallPayload) (*CallResultPayload, error) {
	return b.handleCall(context.Background(), extName, nil, call)
}

func (b *UIBridge) HandleCallFrom(extName string, owner *Conn, call *CallPayload) (*CallResultPayload, error) {
	return b.handleCall(context.Background(), extName, owner, call)
}

// reportsDialogInitiation reports whether ui marks a dialog call's initiation
// itself once the dialog is installed.
func reportsDialogInitiation(ui extension.UIContext, method string) bool {
	if method == CallUICustom || !takesInteractiveFocus(method) {
		return false
	}
	reporter, ok := ui.(extension.DialogInitiationReporter)
	return ok && reporter.ReportsDialogInitiation()
}

// gatesOtherLanes reports whether a call's initiation orders the calls of
// other lanes. ui.custom initiates on the TUI main loop, which may be waiting
// for a terminal-input handler's reply, so gating on it could stall until the
// liveness bound.
func gatesOtherLanes(method string) bool {
	return method != CallUICustom && takesInteractiveFocus(method)
}

func takesInteractiveFocus(method string) bool {
	switch method {
	case "ui.select", "ui.confirm", "ui.input", "ui.editor", CallUICustom:
		return true
	default:
		return false
	}
}

func (b *UIBridge) handleCall(ctx context.Context, extName string, owner *Conn, call *CallPayload) (*CallResultPayload, error) {
	if call == nil {
		return nil, errors.New("nil extension host call")
	}
	// A blocking dialog opens its ui_prompt scope now and closes it on return.
	defer b.awaitUIPromptEvents(ctx, call)
	defer b.beginUIPrompt(call)()
	// The Node runtime applies the palette of the ui.theme reply it fetches after ui.setTheme, so a theme change reaches it outside a state_update too.
	if (call.Method == "setThinkingLevel" || call.Method == "ui.setTheme" || call.Method == "ui.theme") && b.onRuntimeStateMutated != nil {
		b.onRuntimeStateMutated(extName)
	}
	// Snapshot UI context and actions under lock.
	b.mu.RLock()
	ui := b.uiCtx
	actions := b.actions
	b.mu.RUnlock()
	// Upstream runner.ts:noOpUIContext ignores mutations without retaining
	// factories, subscriptions, or state for a later UI binding.
	if ui == extension.NoopUIContext {
		switch call.Method {
		case "ui.notify", "ui.setStatus", "ui.setWorkingIndicator", "ui.setWorkingMessage",
			"ui.setWorkingVisible", "ui.setHiddenThinkingLabel", "ui.setWidget", "ui.setFooter",
			"ui.setHeader", "ui.setTitle", "ui.setEditorComponent", "ui.pasteToEditor",
			"ui.setEditorText", "ui.setToolsExpanded", "ui.addAutocompleteProvider",
			"ui.onTerminalInput", "ui.offTerminalInput", CallUIBell:
			return &CallResultPayload{}, nil
		case CallUICustom:
			extension.CallInitiated(ctx)
			return &CallResultPayload{}, nil
		}
	}
	// A UI implementation that cannot report dialog installation has no
	// earlier initiation boundary. Production interactive UI contexts report
	// from inside Select/Confirm/Input/Editor after queuing the dialog. Custom
	// overlays report from their bind callback below.
	if call.Method != CallUICustom && takesInteractiveFocus(call.Method) && !reportsDialogInitiation(ui, call.Method) {
		extension.CallInitiated(ctx)
	}

	if isViewCall(call.Method) {
		return b.handleViewCall(extName, owner, call)
	}

	switch call.Method {
	// ── Category 1: Notifications & Status ───────────────────────────────
	case "ui.notify":
		return b.handleNotify(ui, call.Args)
	case "ui.setStatus":
		return b.handleSetStatus(call.Args)
	case "ui.setWorkingIndicator":
		return b.handleSetWorkingIndicator(ui, call.Args)
	case "ui.setWorkingMessage":
		return b.handleSetWorkingMessage(ui, call.Args)
	case "ui.setWorkingVisible":
		return b.handleSetWorkingVisible(ui, call.Args)
	case "ui.setHiddenThinkingLabel":
		return b.handleSetHiddenThinkingLabel(ui, call.Args)
	case "ui.setWidget":
		return b.handleSetWidget(extName, owner, call.Args)
	// pig additive (D19): a Pi extension rings the terminal bell by writing BEL to process.stdout, which a subprocess extension cannot reach.
	case CallUIBell:
		if beller, ok := ui.(extension.TerminalBeller); ok {
			beller.Bell()
		}
		return &CallResultPayload{}, nil

	// ── Category 2: User Interaction (blocking) ──────────────────────────
	case "ui.select":
		return b.handleSelect(ctx, ui, call.Args)
	case "ui.confirm":
		return b.handleConfirm(ctx, ui, call.Args)
	case "ui.input":
		return b.handleInput(ctx, ui, call.Args)
	case CallUIFormDialog:
		return b.handleFormDialog(ctx, ui, call.Args)
	case CallUICustomControl:
		return b.handleCustomControl(ctx, extName, owner, call.Args)
	case CallTuiAlt:
		return b.callTuiAlt(owner, call.ParentRequestID, call.Args)
	case CallUICustomShowOverlay:
		return b.handleCustomShowOverlay(ctx, extName, owner, ui, call.Args)
	case CallUICustomHideOverlay:
		return b.handleCustomHideOverlay(ctx, extName, owner, ui)
	case CallUICustomSetFocus:
		return b.handleCustomSetFocus(ctx, extName, owner, ui, call.Args)
	case CallUICustom:
		return b.handleCustom(ctx, extName, owner, ui, call.Args)
	case "ui.editor":
		return b.handleEditor(ctx, ui, call.Args)

	// ── Category 3: Component Factories ──────────────────────────────────
	case "ui.setFooter":
		return b.handleSetFooter(extName, owner, call.Args)
	case "ui.setHeader":
		return b.handleSetHeader(extName, owner, call.Args)
	case CallUISetLogin:
		return b.handleSetLogin(extName, owner, call.Args)
	// pig divergence (D2): an extension adds a sprite to /sprite; Pi has no sprites.
	case CallUIRegisterSprite:
		return b.handleRegisterSprite(extName, call.Args)
	case "ui.setTitle":
		return b.handleSetTitle(ui, call.Args)
	case "ui.setEditorComponent":
		return b.handleSetEditorComponent(ui, call.Args)
	case "ui.editor.base":
		return b.handleEditorBase(ctx, extName, owner, call.Args)

	// ── Category 4: Editor Access ────────────────────────────────────────
	case "ui.pasteToEditor":
		return b.handlePasteToEditor(ui, call.Args)
	case "ui.setEditorText":
		return b.handleSetEditorText(ui, call.Args)
	case "ui.getEditorText":
		return b.handleGetEditorText(ui)
	case "ui.getEditorComponent":
		return b.handleGetEditorComponent(ui)

	// ── Category 5: Theme ────────────────────────────────────────────────
	case "ui.theme":
		return b.handleTheme(ui)
	case "ui.getAllThemes":
		return b.handleGetAllThemes(ui)
	case "ui.getTheme":
		return b.handleGetTheme(ui, call.Args)
	case "ui.setTheme":
		return b.handleSetTheme(ui, call.Args)

	// ── Category 6: Tool expansion ───────────────────────────────────────
	case "ui.getToolsExpanded":
		return b.handleGetToolsExpanded(ui)
	case "ui.setToolsExpanded":
		return b.handleSetToolsExpanded(ui, call.Args)

	// ── Category 7: Advanced UI (streaming/callback) ─────────────────────
	case "ui.addAutocompleteProvider":
		return b.handleAddAutocompleteProvider(ctx, extName, owner, ui, call.Args)
	case "ui.autocomplete.invoke":
		return b.handleAutocompleteInvoke(ctx, owner, call.ParentRequestID, call.Args)
	case "ui.autocomplete.cancel":
		return b.handleAutocompleteCancel(owner, call.Args)
	case "ui.autocomplete.current":
		return b.handleAutocompleteCurrent(ctx, extName, owner, ui)
	case "ui.onTerminalInput":
		return b.handleOnTerminalInput(extName, call.Args)
	case "ui.offTerminalInput":
		return b.handleOffTerminalInput(extName, call.Args)

	// ── Category 8: Agent Actions (ExtensionActions) ─────────────────────
	case "sendMessage":
		return b.handleSendMessage(owner, call, actions)
	case "sendUserMessage":
		return b.handleSendUserMessage(owner, call, actions)
	case "appendEntry":
		return b.handleAppendEntry(actions, call.Args)
	case "appendUsage":
		return b.handleAppendUsage(actions, call.Args)
	case "exec":
		return b.handleExec(ctx, actions, call.Args)
	case "getFlag":
		return b.handleGetFlag(extName, actions, call.Args)
	case "getSessionName":
		return b.handleGetSessionName(actions)
	case "getSessionID":
		return b.handleGetSessionID(actions)
	case "getSessionFile":
		return b.handleGetSessionFile(actions)
	case "getLeafID":
		return b.handleGetLeafID(actions)
	case "watchSessionLog":
		return b.handleWatchSessionLog(extName, call.Args)
	case "setSessionName":
		return b.handleSetSessionName(actions, call.Args)
	case "setLabel":
		return b.handleSetLabel(actions, call.Args)
	case "getActiveTools":
		return b.handleGetActiveTools(actions)
	case "getAllTools":
		return b.handleGetAllTools(actions)
	case CallGetCallableTools:
		return b.handleGetCallableTools(actions)
	case CallToolReachesTools:
		return b.handleToolReachesTools(actions, call.Args)
	case "setActiveTools":
		return b.handleSetActiveTools(actions, call.Args)
	case "refreshTools":
		return b.handleRefreshTools(actions)
	case "getCommands":
		return b.handleGetCommands(actions)
	case CallSetModel:
		return b.handleSetModel(ctx, actions, call.Args)
	case CallResolveModel:
		return b.handleResolveModel(ctx, actions, call.Args)
	case "getThinkingLevel":
		return b.handleGetThinkingLevel(actions)
	case "setThinkingLevel":
		return b.handleSetThinkingLevel(actions, call.Args)
	case "getContextUsage":
		return b.handleGetContextUsage(actions)
	case "getSystemPrompt":
		return b.handleGetSystemPrompt(actions)
	case "renderSystemPrompt":
		return renderSystemPromptCall(call.Args)
	case "getSystemPromptOptions":
		return b.handleGetSystemPromptOptions(actions)
	case "getScopedModels":
		var models []extension.ScopedModel
		if actions != nil && actions.GetScopedModels != nil {
			models = actions.GetScopedModels()
		}
		data, err := json.Marshal(snapshotScopedModels(models))
		return &CallResultPayload{Result: data}, err
	case "getModelInfo":
		return b.handleGetModelInfo(actions)
	case "getModel":
		return b.handleGetModel(actions, call.Args)
	case "getModelAuth":
		return b.handleGetModelAuth(ctx, actions, call.Args)
	case "getModelRegistryState":
		return b.handleGetModelRegistryState()
	case "getProviderAuth":
		return b.handleGetProviderAuth(ctx, actions, call.Args)
	case "getAvailableOfType":
		return b.handleGetAvailableOfType(ctx, actions, call.Args)
	case "classify":
		return b.handleClassify(ctx, actions, call.Args)
	case "generateImages":
		return b.handleGenerateImages(ctx, actions, call.Args)
	case "refreshModelRegistry":
		return b.handleRefreshModelRegistry(ctx, actions, extName, owner, call.Args)
	case "sessionRead":
		return b.handleSessionRead(actions, call.Args)
	case "complete":
		return b.handleComplete(ctx, actions, call.Args)
	case "modelStream":
		return b.handleModelStream(ctx, owner, actions, call.Args)
	case "cancelModelStream":
		return b.handleCancelModelStream(owner, call.Args)

	// Agent control.
	case "isIdle":
		return b.handleIsIdle(actions)
	case "isProjectTrusted":
		return b.handleIsProjectTrusted(actions)
	case "abort":
		return b.handleAbort(actions)
	case "hasPendingMessages":
		return b.handleHasPendingMessages(actions)
	case "shutdown":
		return b.handleShutdown(actions)
	case "compact":
		return b.handleCompact(ctx, actions, call.Args)

	// Session control.
	case "waitForIdle":
		return b.handleWaitForIdle(ctx, owner, call.ParentRequestID, actions)
	case "newSession":
		return b.handleNewSession(ctx, extName, owner, actions, call.Args)
	case "fork":
		return b.handleFork(ctx, extName, owner, actions, call.Args)
	case "navigateTree":
		return b.handleNavigateTree(ctx, actions, call.Args)
	case "switchSession":
		return b.handleSwitchSession(ctx, extName, owner, actions, call.Args)
	case "reload":
		return b.handleReload(ctx, actions)

	default:
		return &CallResultPayload{
			Error: &ErrorInfo{
				Code:    "unknown_method",
				Message: fmt.Sprintf("unknown call method: %s", call.Method),
			},
		}, nil
	}
}

// HandleWidgetPush processes a widget_push message from conn. A push with a
// width is a frame a component rendered at that width. A push without one is
// a string list widget (the Go, Rust and Python SDKs' setWidget(key,
// string[])), which the host lays out at its own width as Pi's
// setExtensionWidget does. A push with a view (D107) is drawn from it.
func (b *UIBridge) HandleWidgetPush(extName string, conn *Conn, push *WidgetPushPayload) {
	if hasView(push.View) {
		b.updateWidgetView(extName, conn, push.Key, push.View, push.Lines, push.Width, "")
		return
	}
	placement := ""
	if push.Width == 0 {
		placement = "aboveEditor"
	}
	b.updateWidget(extName, conn, push.Key, push.Lines, push.Width, placement)
}

// widgetOwner is the extension that set a widget and the connection it set it through. A reload runs the extension again over a new
// connection: the widget the generation before it set goes with that generation (clearExtension), and the same key set through the new
// connection is a new widget, as Pi clears every widget when a reload begins and the reloaded extension sets its own.
type widgetOwner struct {
	name string
	conn *Conn
}

// replacedLocked reports whether conn is the connection of a generation of extName that a reload replaced: the extension registered
// another connection since. Such a generation draws no widget: what it set now would replace its successor's widget under the key and
// go when it is stopped. b.mu is held.
func (b *UIBridge) replacedLocked(extName string, conn *Conn) bool {
	current := b.extConns[extName]
	return conn != nil && current != nil && current != conn
}

// hasView reports a carrier's view field that holds a view.
func hasView(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// updateWidgetView draws a widget from a view (D107), keeping its proxy and
// view surface across frames so the host-owned state survives. An empty
// placement keeps the widget's slot ("aboveEditor" for a new one).
func (b *UIBridge) updateWidgetView(extName string, conn *Conn, widgetKey string, raw json.RawMessage, lines []string, width int, placement string) {
	key := widgetKey
	b.mu.Lock()
	if b.uiCtx == extension.NoopUIContext {
		b.mu.Unlock()
		return
	}
	if b.replacedLocked(extName, conn) {
		b.mu.Unlock()
		return
	}
	proxy, exists := b.widgets[key]
	// Another extension's widget under the same key is replaced, as Pi's setExtensionWidget removes whatever the key held; so is the
	// widget of the extension's generation before a reload, whose view surface is its connection's.
	var displaced *PushProxy
	owner := widgetOwner{name: extName, conn: conn}
	if exists && b.widgetOwners[key] != owner {
		displaced, exists = proxy, false
	}
	if !exists {
		proxy = NewPushProxy(b.Invalidate)
		b.widgets[key] = proxy
	}
	b.widgetOwners[key] = owner
	proxy.mu.Lock()
	moved := placement != "" && placement != proxy.placement
	if !exists || moved {
		b.widgetOrder++
		proxy.order = b.widgetOrder
	}
	if placement != "" {
		proxy.placement = placement
	}
	proxy.mu.Unlock()
	b.mu.Unlock()
	if displaced != nil {
		displaced.Clear()
	}

	view := proxy.viewSurface(conn)
	if acceptView(view, "widget "+widgetKey, raw, lines) {
		linesWidth := 0
		if lines != nil {
			linesWidth = width
		}
		proxy.UpdateView(view, linesWidth)
	}
	if !exists || moved {
		b.notifyWidgetSync()
	}
}

// updateWidget replaces string-list widgets and updates component frames. An empty placement keeps a frame's current slot.
func (b *UIBridge) updateWidget(extName string, conn *Conn, widgetKey string, lines []string, width int, placement string) {
	key := widgetKey

	b.mu.Lock()
	if b.uiCtx == extension.NoopUIContext {
		b.mu.Unlock()
		return
	}
	if b.replacedLocked(extName, conn) {
		b.mu.Unlock()
		return
	}
	proxy, exists := b.widgets[key]
	var displaced *PushProxy
	owner := widgetOwner{name: extName, conn: conn}
	if exists && b.widgetOwners[key] != owner {
		displaced, exists = proxy, false
	}
	replaced := !exists || width == 0
	if replaced {
		proxy = NewPushProxy(b.Invalidate)
		b.widgets[key] = proxy
	}
	b.widgetOwners[key] = owner
	proxy.mu.Lock()
	moved := placement != "" && placement != proxy.placement
	if replaced || moved {
		b.widgetOrder++
		proxy.order = b.widgetOrder
	}
	if placement != "" {
		proxy.placement = placement
	}
	proxy.mu.Unlock()
	b.mu.Unlock()
	if displaced != nil {
		displaced.Clear()
	}

	if width == 0 {
		proxy.UpdateContent(lines)
	} else {
		proxy.UpdateLinesAt(lines, width)
	}
	if replaced || moved {
		b.notifyWidgetSync()
	}
}

// notifyWidgetSync calls the widgetSyncFunc callback with the current set
// of widget proxies. Thread-safe: reads widgetSyncFunc under lock, then
// calls AllWidgets (which also takes the lock).
func (b *UIBridge) notifyWidgetSync() {
	b.mu.RLock()
	fn := b.widgetSyncFunc
	b.mu.RUnlock()
	if fn != nil {
		fn(b.AllWidgets())
	}
}

// GetWidget returns the PushProxy extName set under key, or nil when the key is unset or another extension's.
func (b *UIBridge) GetWidget(extName, key string) *PushProxy {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.widgetOwners[key].name != extName {
		return nil
	}
	return b.widgets[key]
}

// AllWidgets returns all widget proxies (for rendering).
func (b *UIBridge) AllWidgets() map[string]*PushProxy {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make(map[string]*PushProxy, len(b.widgets))
	maps.Copy(out, b.widgets)
	return out
}

// ClearExtension removes all widgets for a given extension (on crash/shutdown).
func (b *UIBridge) ClearExtension(extName string) {
	b.clearExtension(extName, nil, false, false)
}

func (b *UIBridge) ClearExtensionConn(extName string, owner *Conn) {
	b.clearExtension(extName, owner, true, false)
}

// RetireExtensionConn takes off the screen what the generation on owner put there, as ClearExtensionConn does, for a generation whose process lives on after a reload
// replaced or removed it: Pi's resetExtensionUI removes the extension overlays and leaves their promises pending (interactive-mode.ts:2592-2598), so a ui.custom call
// that command awaits stays pending, and its component's own done still settles it. The call ends with the connection, as every pending call does.
func (b *UIBridge) RetireExtensionConn(extName string, owner *Conn) {
	b.clearExtension(extName, owner, true, true)
}

func (b *UIBridge) clearExtension(extName string, owner *Conn, ownerOnly, retire bool) {
	b.mu.RLock()
	endsOwner := !ownerOnly || b.extConns[extName] == owner
	b.mu.RUnlock()
	if endsOwner {
		b.views.Break(extName, uiview.ReasonOwnerGone)
	}
	prefix := extName + ":"
	var widgets []*PushProxy
	var overlays []extension.RemoteOverlayHandle
	b.mu.Lock()
	currentOwner := b.extConns[extName] == owner
	for key, query := range b.autocompleteQueries {
		if key.owner == owner || (!ownerOnly && key.owner == b.extConns[extName]) {
			query.cancel()
			delete(b.autocompleteQueries, key)
		}
	}
	for k, proxy := range b.widgets {
		// A widget goes with the connection that set it: the generation a reload replaced is cleared after its successor registered, when the
		// bridge no longer names its connection, and its widget would stay drawn, with its view surface and that connection, until the
		// extension set the key again. The extension's every widget goes when the extension does.
		if set := b.widgetOwners[k]; set.name == extName && (!ownerOnly || currentOwner || set.conn == owner) {
			widgets = append(widgets, proxy)
			delete(b.widgets, k)
			delete(b.widgetOwners, k)
		}
	}
	for k, handle := range b.customOverlays {
		if strings.HasPrefix(k, customOverlayOwnerPrefix(extName, owner)) || (!ownerOnly && strings.HasPrefix(k, prefix)) {
			overlays = append(overlays, handle)
			// A retired overlay stays registered: its call is still waiting, and the component's own close settles it.
			if !retire {
				delete(b.customOverlays, k)
			}
		}
	}
	for id, ref := range b.autocompleteReferences {
		if (ownerOnly && ref.owner == owner) || (!ownerOnly && ref.name == extName) {
			delete(b.autocompleteReferences, id)
		}
	}
	for provider, origin := range b.autocompleteOrigins {
		if origin.owner == owner || (!ownerOnly && origin.owner == b.extConns[extName]) {
			delete(b.autocompleteOrigins, provider)
		}
	}
	delete(b.viewSuperseded, owner)
	if !ownerOnly {
		delete(b.viewSuperseded, b.extConns[extName])
	}
	ownerGone := !ownerOnly || currentOwner
	if ownerGone {
		delete(b.extConns, extName)
	}
	b.mu.Unlock()
	if ownerGone {
		b.dropSprites(extName)
	}
	for _, proxy := range widgets {
		proxy.Clear()
	}
	if len(widgets) > 0 {
		b.notifyWidgetSync()
	}
	for _, handle := range overlays {
		if !retire {
			handle.Close(nil)
		} else if retirer, ok := handle.(extension.RemoteOverlayRetirer); ok {
			retirer.Retire()
		}
	}
	b.clearEditorConn(extName, owner, ownerOnly)
	b.clearTuiAlt(extName, owner, ownerOnly)
}

// SetModelCatalog installs equivalent value and JSON projections atomically. Publication uses the encoder without changing the value getter or its notification boundary. Replacing the getter through SetHostAction or SetActions clears the encoder.
// pig additive (D19): subprocess snapshot encoding reuses the same current model data without changing the extension API.
func (b *UIBridge) SetModelCatalog(getModels func() []json.RawMessage, encodeModels func() (json.RawMessage, error)) {
	b.mu.Lock()
	if b.actions == nil {
		b.actions = &HostCallbacks{}
	}
	b.actions.GetModels = getModels
	b.modelCatalogEncoder = encodeModels
	b.mu.Unlock()
	b.PublishModelCatalog()
}

func (b *UIBridge) ModelCatalog() []json.RawMessage {
	b.mu.RLock()
	actions := b.actions
	b.mu.RUnlock()
	if actions == nil || actions.GetModels == nil {
		return nil
	}
	return actions.GetModels()
}

// PublishModelCatalog sends the current registry snapshot to every connected
// extension that replicates the model registry (RegisterPayload.WantsModelRegistry).
// With no such connection it builds nothing: a later one receives its own
// snapshot from RegisterExtConn.
func (b *UIBridge) PublishModelCatalog() { b.publishModelCatalog(true) }

// PublishModelCatalogChange is PublishModelCatalog for a publisher that knows the registry committed something, not that anything differs: a
// refresh notifies once it reloaded models.json and once its catalog refresh ended, changed or not. A replica whose last catalog frame holds the
// same bytes is sent nothing: its reads answer the same either way, and it is spared decoding and applying the whole catalog once per step.
// A publication that answers an extension's own registry write stays a PublishModelCatalog: the replica keeps that write over the snapshot until
// a frame shows it (runtime.mjs applyModelRegistryState), whatever bytes the frame holds.
// pig additive (D19): Pi's extensions read its ModelRegistry in process, so a refresh sends them nothing.
func (b *UIBridge) PublishModelCatalogChange() { b.publishModelCatalog(false) }

func (b *UIBridge) publishModelCatalog(all bool) {
	b.mu.Lock()
	if b.modelCatalogBatches > 0 {
		b.modelCatalogPending = true
		b.modelCatalogPendingAll = b.modelCatalogPendingAll || all
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	b.mu.RLock()
	connections := make([]*Conn, 0, len(b.extConns))
	for _, connection := range b.extConns {
		// pig additive (D19): a runtime that reads getModelRegistryState on use gets no snapshot it would discard.
		if connection.modelRegistry {
			connections = append(connections, connection)
		}
	}
	b.mu.RUnlock()
	if len(connections) == 0 {
		return
	}
	state, err := b.modelRegistryState(true)
	if err != nil {
		return
	}
	update, err := newModelRegistryUpdate(state)
	if err != nil {
		return
	}
	digest := update.digest()
	var message encodedEnvelope
	for _, connection := range connections {
		connection.modelCatalogMu.Lock()
		if all || connection.modelCatalogAlways || !connection.modelCatalogSentSet || connection.modelCatalogSent != digest {
			if message == nil {
				message = update.encode()
			}
			// A frame that was not queued says nothing about the replica.
			connection.modelCatalogSentSet = connection.sendEncoded(message) == nil
			connection.modelCatalogSent = digest
		}
		connection.modelCatalogMu.Unlock()
	}
}

// BatchModelCatalogPublication defers every PublishModelCatalog, including the ones SetModelCatalog and binding getModels or
// getModelRegistryState make, until the returned function runs; that function then publishes once if any publication was deferred, as a
// PublishModelCatalogChange when every deferred one was.
// Binding the model operations together so sends each replica one snapshot of the finished binding instead of one per step: an
// extension idle until session_start would otherwise decode the whole catalog several times on the startup path.
// pig additive (D19): Pi's extensions read its ModelRegistry in process, so no snapshot crosses a process boundary there.
func (b *UIBridge) BatchModelCatalogPublication() func() {
	b.mu.Lock()
	b.modelCatalogBatches++
	b.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.modelCatalogBatches--
			publish, all := b.modelCatalogBatches == 0 && b.modelCatalogPending, b.modelCatalogPendingAll
			if publish {
				b.modelCatalogPending, b.modelCatalogPendingAll = false, false
			}
			b.mu.Unlock()
			if publish {
				b.publishModelCatalog(all)
			}
		})
	}
}

func (b *UIBridge) modelCatalogUpdate() encodedEnvelope {
	state, err := b.modelRegistryState(true)
	if err != nil {
		return nil
	}
	data, err := encodeModelRegistryUpdate(state)
	if err != nil {
		return nil
	}
	return data
}

// encodeModelRegistryUpdate writes the model_registry_update frame for state into one buffer of the exact size: the bytes json.Marshal of the envelope gives,
// members in sorted key order. The catalog members (models, typedModels) are json.RawMessage encoder output, compact and escaped as json.Marshal writes them,
// and are copied once. Marshaling the whole state would run the catalog through a pooled encode buffer that grows by doubling, so a publication's allocation
// would depend on the capacity the pool happened to hand out: one publication cost from one to several catalog sizes.
func encodeModelRegistryUpdate(state map[string]any) (encodedEnvelope, error) {
	update, err := newModelRegistryUpdate(state)
	if err != nil {
		return nil, err
	}
	return update.encode(), nil
}

// modelCatalogDigest identifies the bytes of a model_registry_update frame.
type modelCatalogDigest [sha256.Size]byte

// modelRegistryUpdate is a model_registry_update frame before its bytes are put together: the members of the registry state in sorted key order,
// each name and value encoded, and the size of the frame.
type modelRegistryUpdate struct {
	members [][2][]byte
	size    int
}

var (
	modelRegistryUpdatePrefix = []byte(`{"type":"notify","notify":{"method":"model_registry_update","args":{`)
	modelRegistryUpdateSuffix = []byte("}}}")
	modelRegistryUpdateComma  = []byte(",")
	modelRegistryUpdateColon  = []byte(":")
)

func newModelRegistryUpdate(state map[string]any) (modelRegistryUpdate, error) {
	keys := slices.Sorted(maps.Keys(state))
	update := modelRegistryUpdate{
		members: make([][2][]byte, len(keys)),
		size:    len(modelRegistryUpdatePrefix) + len(modelRegistryUpdateSuffix) + max(len(keys)-1, 0),
	}
	for i, key := range keys {
		name, err := json.Marshal(key)
		if err != nil {
			return modelRegistryUpdate{}, err
		}
		var value []byte
		switch raw, isRaw := state[key].(json.RawMessage); {
		case isRaw && raw == nil:
			value = []byte("null")
		case isRaw:
			if !json.Valid(raw) {
				return modelRegistryUpdate{}, fmt.Errorf("model registry state %s is not JSON", key)
			}
			value = raw
		default:
			if value, err = json.Marshal(state[key]); err != nil {
				return modelRegistryUpdate{}, err
			}
		}
		update.members[i] = [2][]byte{name, value}
		update.size += len(name) + 1 + len(value)
	}
	return update, nil
}

// encode puts the frame together in one buffer of its exact size.
func (u modelRegistryUpdate) encode() encodedEnvelope {
	data := make(encodedEnvelope, 0, u.size)
	data = append(data, modelRegistryUpdatePrefix...)
	for i, member := range u.members {
		if i > 0 {
			data = append(data, modelRegistryUpdateComma...)
		}
		data = append(append(append(data, member[0]...), modelRegistryUpdateColon...), member[1]...)
	}
	return append(data, modelRegistryUpdateSuffix...)
}

// digest hashes the bytes encode writes without putting them together: a publication that repeats the frame a replica holds builds no frame.
func (u modelRegistryUpdate) digest() (sum modelCatalogDigest) {
	hash := sha256.New()
	hash.Write(modelRegistryUpdatePrefix)
	for i, member := range u.members {
		if i > 0 {
			hash.Write(modelRegistryUpdateComma)
		}
		hash.Write(member[0])
		hash.Write(modelRegistryUpdateColon)
		hash.Write(member[1])
	}
	hash.Write(modelRegistryUpdateSuffix)
	hash.Sum(sum[:0])
	return sum
}

// ModelRegistryState is the registry snapshot an extension's synchronous
// ctx.modelRegistry reads answer from: the host's registry state (the catalog
// under "models", availability, provider auth and the registry error) and the
// provider configs extensions registered, in registration order. Upstream
// ModelRegistry reads the same state in process.
func (b *UIBridge) ModelRegistryState() map[string]any {
	state, _ := b.modelRegistryState(false)
	return state
}

func (b *UIBridge) modelRegistryState(encodedModels bool) (map[string]any, error) {
	b.mu.RLock()
	actions := b.actions
	encodeModels := b.modelCatalogEncoder
	registered := make([]map[string]any, 0, len(b.registeredProviderOrder))
	for _, name := range b.registeredProviderOrder {
		if native, ok := b.registeredNativeProviders[name]; ok {
			registered = append(registered, map[string]any{"name": name, "native": native})
		} else {
			registered = append(registered, map[string]any{"name": name, "config": b.registeredProviderConfigs[name]})
		}
	}
	b.mu.RUnlock()
	state := map[string]any{}
	if actions != nil && actions.GetModelRegistryState != nil {
		maps.Copy(state, actions.GetModelRegistryState())
	}
	if _, ok := state["models"]; !ok {
		if encodedModels && encodeModels != nil {
			models, err := encodeModels()
			if err != nil {
				return nil, err
			}
			state["models"] = models
		} else {
			state["models"] = b.ModelCatalog()
		}
	}
	state["registered"] = registered
	return state, nil
}

// RecordNativeProviderRegistration publishes native ownership metadata.
func (b *UIBridge) RecordNativeProviderRegistration(name string, native NativeProviderDeclaration) {
	b.recordNativeProviderRegistration(name, native)
	b.PublishModelCatalog()
}

func (b *UIBridge) recordNativeProviderRegistration(name string, native NativeProviderDeclaration) {
	b.mu.Lock()
	if b.registeredNativeProviders == nil {
		b.registeredNativeProviders = map[string]NativeProviderDeclaration{}
	}
	delete(b.registeredProviderConfigs, name)
	delete(b.providerContributions, name)
	b.registeredNativeProviders[name] = native
	if !slices.Contains(b.registeredProviderOrder, name) {
		b.registeredProviderOrder = append(b.registeredProviderOrder, name)
	}
	b.mu.Unlock()
}

// RecordProviderRegistration records a provider config an extension
// registered. A re-registration merges its defined top-level values over the
// previous config and keeps the provider's place, as upstream
// ModelRuntime.registerProvider does with its extensionProviders map.
//
// The returned function withdraws this registration again, as when the registry
// the host binds later refuses it: the config is rebuilt from the registrations
// that remain, and the provider disappears when none does. It does nothing once
// the provider was forgotten or replaced by a Provider object.
func (b *UIBridge) RecordProviderRegistration(name string, config json.RawMessage) (withdraw func()) {
	var incoming map[string]json.RawMessage
	if err := json.Unmarshal(config, &incoming); err != nil || incoming == nil {
		incoming = map[string]json.RawMessage{}
	}
	b.mu.Lock()
	if b.registeredProviderConfigs == nil {
		b.registeredProviderConfigs = make(map[string]map[string]json.RawMessage)
	}
	if b.providerContributions == nil {
		b.providerContributions = make(map[string][]providerContribution)
	}
	previous, exists := b.registeredProviderConfigs[name]
	delete(b.registeredNativeProviders, name)
	exists = exists || slices.Contains(b.registeredProviderOrder, name)
	merged := make(map[string]json.RawMessage, len(previous)+len(incoming))
	maps.Copy(merged, previous)
	maps.Copy(merged, incoming)
	b.registeredProviderConfigs[name] = merged
	if !exists {
		b.registeredProviderOrder = append(b.registeredProviderOrder, name)
	}
	b.nextContributionID++
	id := b.nextContributionID
	b.providerContributions[name] = append(b.providerContributions[name], providerContribution{id: id, config: incoming})
	b.mu.Unlock()
	b.PublishModelCatalog()
	return func() { b.withdrawProviderContribution(name, id) }
}

type providerContribution struct {
	id     uint64
	config map[string]json.RawMessage
}

func (b *UIBridge) withdrawProviderContribution(name string, id uint64) {
	b.mu.Lock()
	contributions := b.providerContributions[name]
	index := slices.IndexFunc(contributions, func(c providerContribution) bool { return c.id == id })
	if index < 0 {
		b.mu.Unlock()
		return
	}
	contributions = slices.Delete(slices.Clone(contributions), index, index+1)
	if len(contributions) == 0 {
		delete(b.providerContributions, name)
		delete(b.registeredProviderConfigs, name)
		b.registeredProviderOrder = slices.DeleteFunc(b.registeredProviderOrder, func(existing string) bool { return existing == name })
	} else {
		b.providerContributions[name] = contributions
		merged := map[string]json.RawMessage{}
		for _, contribution := range contributions {
			maps.Copy(merged, contribution.config)
		}
		b.registeredProviderConfigs[name] = merged
	}
	b.mu.Unlock()
	b.PublishModelCatalog()
}

// ForgetProviderRegistration drops a registered provider config. Upstream
// ModelRuntime.unregisterProvider.
func (b *UIBridge) ForgetProviderRegistration(name string) {
	b.mu.Lock()
	_, exists := b.registeredProviderConfigs[name]
	exists = exists || slices.Contains(b.registeredProviderOrder, name)
	delete(b.registeredNativeProviders, name)
	delete(b.providerContributions, name)
	if exists {
		delete(b.registeredProviderConfigs, name)
		b.registeredProviderOrder = slices.DeleteFunc(b.registeredProviderOrder, func(existing string) bool { return existing == name })
	}
	b.mu.Unlock()
	if exists {
		b.PublishModelCatalog()
	}
}

// RegisterExtConn associates an extension's socket connection with the
// bridge so input notifications generated by overlay surfaces can be
// forwarded back to the extension subprocess. A connection whose runtime
// declared RegisterPayload.WantsModelRegistry receives the current registry
// snapshot now and every later publication.
//
// pig-specific: no upstream equivalent.
func (b *UIBridge) RegisterExtConn(extName string, conn *Conn, wantsModelRegistry bool) {
	b.mu.Lock()
	b.extConns[extName] = conn
	conn.modelRegistry = wantsModelRegistry
	b.mu.Unlock()
	if !wantsModelRegistry {
		return
	}
	message := b.modelCatalogUpdate()
	// The runtime applies the ready frame's catalog (ReadyPayload.Models, read before this registration) after this frame, so the frame is not
	// recorded as what the replica holds: the first publication reaches the connection whatever it carries.
	conn.modelCatalogMu.Lock()
	conn.modelCatalogSentSet = false
	if message != nil {
		_ = conn.sendEncoded(message)
	}
	conn.modelCatalogMu.Unlock()
}

// HandleNotify routes a Node→Go fire-and-forget notification. Currently
// the only routed notifications are remote-overlay render/close events,
// but the surface is the natural extension point for future
// notification-only host APIs.
//
// pig-specific: no upstream equivalent.
func (b *UIBridge) HandleNotify(extName string, n *NotifyPayload) {
	b.HandleNotifyFrom(extName, nil, n)
}

func (b *UIBridge) HandleNotifyFrom(extName string, owner *Conn, n *NotifyPayload) {
	if n == nil {
		return
	}
	if b.handleEditorNotify(extName, owner, n) {
		return
	}
	switch n.Method {
	case "ui.notify":
		// The Go, Python and Rust editor components report a failed component method as a notify, because their editor session cannot wait for a call result.
		b.mu.RLock()
		ui := b.uiCtx
		b.mu.RUnlock()
		// A malformed notify has no caller to answer, as with the overlay frames below.
		_, _ = b.handleNotify(ui, n.Args)
	case NotifyUICustomRender:
		var p RemoteOverlayRenderPayload
		if err := json.Unmarshal(n.Args, &p); err != nil {
			return
		}
		b.mu.RLock()
		width := b.currentWidth
		handle, ok := b.customOverlays[customOverlayOwnerPrefix(extName, owner)+p.Key]
		b.mu.RUnlock()
		if !ok {
			return
		}
		proxy := handle.(*overlayProxy)
		proxy.mouse.Store(p.Mouse)
		proxy.capturesViewportInput.Store(p.CapturesViewportInput)
		if len(p.View) > 0 && string(p.View) != "null" {
			proxy.UpdateViewFrame(owner, p.Key, p.View, p.Lines, p.Width, p.Seq, width)
			return
		}
		proxy.UpdateFrame(p.Lines, p.Width, p.Seq, width)
	case NotifyUICustomClose:
		var p RemoteOverlayClosePayload
		if err := json.Unmarshal(n.Args, &p); err != nil {
			return
		}
		b.mu.RLock()
		handle, ok := b.customOverlays[customOverlayOwnerPrefix(extName, owner)+p.Key]
		b.mu.RUnlock()
		if !ok {
			return
		}
		h := handle.(*overlayProxy)
		if p.Error != "" {
			h.Close(remoteOverlayError{message: p.Error})
			return
		}
		var v any
		if len(p.Result) > 0 {
			_ = json.Unmarshal(p.Result, &v)
		}
		h.Close(v)
	}
}

type remoteOverlayError struct {
	message string
}

// reserveCustomOverlay installs the frame target before the call handler starts.
// The connection delivers call and notify frames in order, but host calls run on
// separate goroutines. Reserving on the serial incoming loop prevents an initial
// frame from racing ahead of the ui.custom handler without allowing late frames
// to recreate a completed overlay.
func (b *UIBridge) reserveCustomOverlay(extName string, owner *Conn, args json.RawMessage) {
	b.mu.RLock()
	hasUI := b.uiCtx != extension.NoopUIContext
	b.mu.RUnlock()
	if !hasUI {
		return
	}
	var payload RemoteOverlayOpenPayload
	if json.Unmarshal(args, &payload) != nil || payload.Key == "" {
		return
	}
	b.customOverlayProxyFor(extName, owner, payload.Key)
}

// customOverlayProxy creates a buffering proxy for direct bridge callers.
// Production reserves the proxy on the serial host input loop before it
// dispatches the blocking call.
func (b *UIBridge) customOverlayProxy(extName, key string) *overlayProxy {
	return b.customOverlayProxyFor(extName, nil, key)
}

func (b *UIBridge) customOverlayProxyFor(extName string, owner *Conn, key string) *overlayProxy {
	fullKey := customOverlayOwnerPrefix(extName, owner) + key
	b.mu.Lock()
	defer b.mu.Unlock()
	if existing, ok := b.customOverlays[fullKey].(*overlayProxy); ok {
		return existing
	}
	proxy := newOverlayProxy()
	b.customOverlays[fullKey] = proxy
	return proxy
}

func customOverlayOwnerPrefix(extName string, owner *Conn) string {
	return fmt.Sprintf("%s:%p:", extName, owner)
}

func (b *UIBridge) unregisterCustomOverlay(extName string, owner *Conn, key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.customOverlays, customOverlayOwnerPrefix(extName, owner)+key)
}

func (b *UIBridge) sendCustomInput(ctx context.Context, extName string, conn *Conn, key, data string) {
	b.mu.RLock()
	handle, ok := b.customOverlays[customOverlayOwnerPrefix(extName, conn)+key]
	b.mu.RUnlock()
	if !ok {
		return
	}
	proxy := handle.(*overlayProxy)
	if conn == nil {
		proxy.Close(remoteOverlayError{message: "extension connection is unavailable"})
		return
	}
	// A key the view's focused list binds stays on the host (D107, §4.3).
	proxy.mu.Lock()
	view := proxy.view
	proxy.mu.Unlock()
	if view != nil && view.HandleViewInput(data) {
		return
	}
	payload := RemoteOverlayInputPayload{Key: key, Data: data}
	if state, err := proxy.Control(ctx, "", false, nil); err == nil {
		payload.State = &state
	}
	args, _ := json.Marshal(payload)
	if err := conn.Send(&Envelope{
		Type: MsgNotify,
		Notify: &NotifyPayload{
			Method: NotifyUICustomInput,
			Args:   args,
		},
	}); err != nil {
		proxy.Close(remoteOverlayError{message: "deliver focused input: " + err.Error()})
	}
}

// sendCustomMouse hands a mouse event to the focused component: first to
// its view's components, then, when the component takes the mouse, to the
// extension. It reports what the view's components did,
// Handled also when the extension took the event.
func (b *UIBridge) sendCustomMouse(extName string, conn *Conn, key string, event extension.RemoteMouseEvent) extension.ViewMouseResult {
	b.mu.RLock()
	handle, ok := b.customOverlays[customOverlayOwnerPrefix(extName, conn)+key]
	b.mu.RUnlock()
	if !ok || conn == nil {
		return extension.ViewMouseResult{}
	}
	proxy := handle.(*overlayProxy)
	proxy.mu.Lock()
	view, closed := proxy.view, proxy.closed
	proxy.mu.Unlock()
	if closed {
		return extension.ViewMouseResult{}
	}
	if view != nil {
		if result := view.HandleViewMouse(event); result.Handled {
			return result
		}
	}
	if !proxy.mouse.Load() {
		return extension.ViewMouseResult{}
	}
	args, _ := json.Marshal(RemoteOverlayMousePayload{Key: key, Event: event})
	if err := conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: NotifyUICustomMouse, Args: args}}); err != nil {
		proxy.Close(remoteOverlayError{message: "deliver focused mouse: " + err.Error()})
	}
	return extension.ViewMouseResult{Handled: true}
}

// sendCustomFocus tells the extension that its mounted component lost or regained TUI focus ([NotifyUICustomFocus]).
func (b *UIBridge) sendCustomFocus(extName string, conn *Conn, key string, focused bool) {
	b.mu.RLock()
	handle, ok := b.customOverlays[customOverlayOwnerPrefix(extName, conn)+key]
	b.mu.RUnlock()
	if !ok || conn == nil {
		return
	}
	proxy := handle.(*overlayProxy)
	args, _ := json.Marshal(RemoteOverlayFocusPayload{Key: key, Focused: focused})
	if err := conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: NotifyUICustomFocus, Args: args}}); err != nil {
		proxy.Close(remoteOverlayError{message: "deliver focus: " + err.Error()})
	}
}

// ═══════════════════════════════════════════════════════════════════════════════
// Category 1: Notifications & Status
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handleNotify(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Message string `json:"message"`
		Level   string `json:"level"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse notify args: %w", err)
	}
	// An empty level is Pi's omitted type: every UI context shows it as info, and RPC writes no notifyType.
	// Prefer the direct notifyFunc (renders in chat area) over the
	// extension.UIContext.Notify (which may be noop if SetUIContext
	// hasn't been called with a full TUI adapter).
	b.mu.RLock()
	fn := b.notifyFunc
	b.mu.RUnlock()
	if fn != nil {
		fn(p.Message, p.Level)
	} else {
		ui.Notify(p.Message, p.Level)
	}
	return &CallResultPayload{}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Agent control
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handleIsIdle(actions *HostCallbacks) (*CallResultPayload, error) {
	idle := true
	if actions != nil && actions.IsIdle != nil {
		idle = actions.IsIdle()
	}
	result, _ := json.Marshal(map[string]any{"idle": idle})
	return &CallResultPayload{Result: result}, nil
}

// handleIsProjectTrusted answers the same question the state push carries, so
// SDKs without a replicated state cache can ask directly. Unbound defaults to
// trusted, matching the upstream runner (runner.ts:280).
func (b *UIBridge) handleIsProjectTrusted(actions *HostCallbacks) (*CallResultPayload, error) {
	trusted := true
	if actions != nil && actions.IsProjectTrusted != nil {
		trusted = actions.IsProjectTrusted()
	}
	result, _ := json.Marshal(map[string]any{"trusted": trusted})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleAbort(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions != nil && actions.Abort != nil {
		actions.Abort()
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleHasPendingMessages(actions *HostCallbacks) (*CallResultPayload, error) {
	pending := false
	if actions != nil && actions.HasPendingMessages != nil {
		pending = actions.HasPendingMessages()
	}
	result, _ := json.Marshal(map[string]any{"pending": pending})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleShutdown(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions != nil && actions.Shutdown != nil {
		actions.Shutdown()
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleCompact(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var opts extension.CompactOptions
	var mode struct {
		// AwaitCompletion asks for the call to answer when compaction
		// finishes, with the result or the error: the SDK runs upstream's
		// onComplete/onError from that answer.
		AwaitCompletion bool `json:"awaitCompletion"`
	}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &opts)
		_ = json.Unmarshal(args, &mode)
	}
	if actions == nil || actions.Compact == nil {
		extension.CallInitiated(ctx)
		if mode.AwaitCompletion {
			return &CallResultPayload{Error: &ErrorInfo{Message: "compaction is not available"}}, nil
		}
		return &CallResultPayload{}, nil
	}
	if !mode.AwaitCompletion {
		actions.Compact(ctx, &opts)
		return &CallResultPayload{}, nil
	}
	type outcome struct {
		result extension.CompactionResult
		err    error
	}
	// Upstream settles once: the first outcome answers the call.
	done := make(chan outcome, 1)
	var settle sync.Once
	opts.OnComplete = func(result extension.CompactionResult) {
		settle.Do(func() { done <- outcome{result: result} })
	}
	opts.OnError = func(err error) {
		settle.Do(func() { done <- outcome{err: err} })
	}
	actions.Compact(ctx, &opts)
	select {
	case out := <-done:
		if out.err != nil {
			return &CallResultPayload{Error: &ErrorInfo{Message: out.err.Error()}}, nil
		}
		raw, err := json.Marshal(out.result)
		if err != nil {
			return nil, err
		}
		return &CallResultPayload{Result: raw}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ═══════════════════════════════════════════════════════════════════════════════
// Command-only session control
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handleWaitForIdle(ctx context.Context, owner *Conn, parentRequestID string, actions *HostCallbacks) (*CallResultPayload, error) {
	if owner != nil {
		// Pi's waitForIdle returns at once while the Session is idle (agent-session.ts), which includes a run that its own command sent and that has not begun: the handler is not suspended then.
		b.mu.RLock()
		blocks := b.waitForIdleBlocks
		b.mu.RUnlock()
		owner.settleBlockedCall(parentRequestID, blocks == nil || blocks())
	}
	if actions == nil || actions.WaitForIdle == nil {
		extension.CallInitiated(ctx)
		return &CallResultPayload{}, nil
	}
	if err := actions.WaitForIdle(ctx); err != nil {
		return &CallResultPayload{Error: &ErrorInfo{Code: "wait_error", Message: err.Error()}}, nil
	}
	return &CallResultPayload{}, nil
}

// replacementCallback returns the WithSession option for the callback handle a newSession, fork or switchSession call names in its withSession field, or nil for none.
func (b *UIBridge) replacementCallback(ctx context.Context, extName string, owner *Conn, args json.RawMessage) func(*extension.ReplacedSessionContext) error {
	var p struct {
		WithSession string `json:"withSession"`
	}
	if len(args) == 0 || json.Unmarshal(args, &p) != nil || p.WithSession == "" || owner == nil || b.withSession == nil {
		return nil
	}
	return b.withSession(ctx, extName, owner, p.WithSession)
}

func (b *UIBridge) handleNewSession(ctx context.Context, extName string, owner *Conn, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	if actions == nil || actions.NewSession == nil {
		// runner.ts:383-386: a command context whose actions are not bound answers { cancelled: false }.
		extension.CallInitiated(ctx)
		result, _ := json.Marshal(extension.CancelledResult{})
		return &CallResultPayload{Result: result}, nil
	}
	var p struct {
		ParentSession string `json:"parentSession"`
		Setup         string `json:"setup"`
	}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &p)
	}
	opts := extension.NewSessionOptions{ParentSession: p.ParentSession, WithSession: b.replacementCallback(ctx, extName, owner, args)}
	if p.Setup != "" && owner != nil && b.setup != nil {
		setup := b.setup(ctx, extName, owner, p.Setup)
		opts.Setup = func(manager extension.SessionManager) error { return setup(manager) }
	}
	res, err := actions.NewSession(ctx, &opts)
	if err != nil {
		return &CallResultPayload{Error: &ErrorInfo{Code: "session_error", Message: err.Error()}}, nil
	}
	if !res.Cancelled {
		b.ViewsSessionReplaced()
	}
	result, _ := json.Marshal(res)
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleFork(ctx context.Context, extName string, owner *Conn, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	if actions == nil || actions.Fork == nil {
		// runner.ts:383-386: a command context whose actions are not bound answers { cancelled: false }.
		extension.CallInitiated(ctx)
		result, _ := json.Marshal(extension.CancelledResult{})
		return &CallResultPayload{Result: result}, nil
	}
	var p struct {
		EntryID  string `json:"entryId"`
		Position string `json:"position,omitempty"`
	}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &p)
	}
	opts := &extension.ForkOptions{Position: p.Position, WithSession: b.replacementCallback(ctx, extName, owner, args)}
	res, err := actions.Fork(ctx, p.EntryID, opts)
	if err != nil {
		return &CallResultPayload{Error: &ErrorInfo{Code: "fork_error", Message: err.Error()}}, nil
	}
	if !res.Cancelled {
		b.ViewsSessionReplaced()
	}
	result, _ := json.Marshal(res)
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleNavigateTree(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	if actions == nil || actions.NavigateTree == nil {
		// runner.ts:383-386: a command context whose actions are not bound answers { cancelled: false }.
		extension.CallInitiated(ctx)
		result, _ := json.Marshal(extension.CancelledResult{})
		return &CallResultPayload{Result: result}, nil
	}
	var p struct {
		TargetID            string `json:"targetId"`
		Summarize           bool   `json:"summarize,omitempty"`
		CustomInstructions  string `json:"customInstructions,omitempty"`
		ReplaceInstructions bool   `json:"replaceInstructions,omitempty"`
		Label               string `json:"label,omitempty"`
	}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &p)
	}
	opts := &extension.NavigateTreeOptions{
		Summarize:           p.Summarize,
		CustomInstructions:  p.CustomInstructions,
		ReplaceInstructions: p.ReplaceInstructions,
		Label:               p.Label,
	}
	res, err := actions.NavigateTree(ctx, p.TargetID, opts)
	if err != nil {
		return &CallResultPayload{Error: &ErrorInfo{Code: "navigate_error", Message: err.Error()}}, nil
	}
	result, _ := json.Marshal(res)
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleSwitchSession(ctx context.Context, extName string, owner *Conn, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	if actions == nil || actions.SwitchSession == nil {
		// runner.ts:383-386: a command context whose actions are not bound answers { cancelled: false }.
		extension.CallInitiated(ctx)
		result, _ := json.Marshal(extension.CancelledResult{})
		return &CallResultPayload{Result: result}, nil
	}
	var p struct {
		SessionPath string `json:"sessionPath"`
	}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &p)
	}
	res, err := actions.SwitchSession(ctx, p.SessionPath, &extension.SwitchSessionOptions{WithSession: b.replacementCallback(ctx, extName, owner, args)})
	if err != nil {
		return &CallResultPayload{Error: &ErrorInfo{Code: "session_error", Message: err.Error()}}, nil
	}
	if !res.Cancelled {
		b.ViewsSessionReplaced()
	}
	result, _ := json.Marshal(res)
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleReload(ctx context.Context, actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.Reload == nil {
		// runner.ts:386-387,561: an unbound reload handler is `async () => {}`.
		extension.CallInitiated(ctx)
		return &CallResultPayload{}, nil
	}
	if err := actions.Reload(ctx); err != nil {
		// session.reload() rejects with the Error it threw (agent-session.ts:3575-3625), so the extension sees its own message.
		return &CallResultPayload{Error: &ErrorInfo{Message: err.Error()}}, nil
	}
	return &CallResultPayload{}, nil
}

func stringOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// setStatus applies a status to ui: text nil is the extension's setStatus(key, undefined), which a UIContext with a [extension.StatusClearer] receives as ClearStatus and
// any other as the empty text.
func setStatus(ui extension.UIContext, key string, text *string) {
	if text != nil {
		ui.SetStatus(key, *text)
		return
	}
	if clearer, ok := ui.(extension.StatusClearer); ok {
		clearer.ClearStatus(key)
		return
	}
	ui.SetStatus(key, "")
}

func (b *UIBridge) handleSetStatus(args json.RawMessage) (*CallResultPayload, error) {
	// An absent or null text is Pi's undefined; an empty string is a text (rpc-mode.ts setStatus writes it).
	var p struct {
		Key  string  `json:"key"`
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setStatus args: %w", err)
	}
	b.mu.Lock()
	b.pendingStatuses[p.Key] = p.Text
	ui := b.uiCtx
	onStateChanged := b.OnStateChanged
	b.mu.Unlock()
	setStatus(ui, p.Key, p.Text)
	// Push the updated status to every connected extension so a footer or
	// header factory reading footerData.getExtensionStatuses() sees it on
	// its next render, matching upstream's synchronous requestRender.
	if onStateChanged != nil {
		onStateChanged()
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleSetWorkingIndicator(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var opts extension.WorkingIndicatorOptions
	if err := json.Unmarshal(args, &opts); err != nil {
		return nil, fmt.Errorf("parse setWorkingIndicator args: %w", err)
	}
	ui.SetWorkingIndicator(opts)
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleSetWorkingMessage(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	// An absent or null message restores the default label; an empty string is a message (Pi's `message ?? default`).
	var p struct {
		Message *string `json:"message"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setWorkingMessage args: %w", err)
	}
	if p.Message == nil {
		if clearer, ok := ui.(extension.WorkingMessageClearer); ok {
			clearer.ClearWorkingMessage()
			return &CallResultPayload{}, nil
		}
		ui.SetWorkingMessage("")
		return &CallResultPayload{}, nil
	}
	ui.SetWorkingMessage(*p.Message)
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleSetWorkingVisible(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Visible bool `json:"visible"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setWorkingVisible args: %w", err)
	}
	ui.SetWorkingVisible(p.Visible)
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleSetHiddenThinkingLabel(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	// An absent or null label restores the default; an empty string is a label (Pi's `label ?? default`).
	var p struct {
		Label *string `json:"label"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setHiddenThinkingLabel args: %w", err)
	}
	if p.Label == nil {
		if clearer, ok := ui.(extension.HiddenThinkingLabelClearer); ok {
			clearer.ClearHiddenThinkingLabel()
			return &CallResultPayload{}, nil
		}
		ui.SetHiddenThinkingLabel("")
		return &CallResultPayload{}, nil
	}
	ui.SetHiddenThinkingLabel(*p.Label)
	return &CallResultPayload{}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Category 2: User Interaction (blocking)
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handleSelect(ctx context.Context, ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Title   string                             `json:"title"`
		Options []string                           `json:"options"`
		Opts    extension.ExtensionUIDialogOptions `json:"opts"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse select args: %w", err)
	}
	if ui == extension.NoopUIContext {
		result, _ := json.Marshal(map[string]any{"selected": "", "ok": false})
		return &CallResultPayload{Result: result}, nil
	}
	var selected json.RawMessage
	var err error
	if values, ok := ui.(extension.DialogValueUIContext); ok {
		selected, err = values.SelectValue(ctx, p.Title, p.Options, p.Opts)
	} else {
		selected, err = stringDialogValue(ui.Select(ctx, p.Title, p.Options, p.Opts))
	}
	return dialogValueResult("selected", selected, err)
}

func (b *UIBridge) handleConfirm(ctx context.Context, ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Title   string                             `json:"title"`
		Message string                             `json:"message"`
		Opts    extension.ExtensionUIDialogOptions `json:"opts"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse confirm args: %w", err)
	}
	if ui == extension.NoopUIContext {
		result, _ := json.Marshal(map[string]any{"confirmed": false})
		return &CallResultPayload{Result: result}, nil
	}
	var confirmed json.RawMessage
	var err error
	if values, ok := ui.(extension.DialogValueUIContext); ok {
		confirmed, err = values.ConfirmValue(ctx, p.Title, p.Message, p.Opts)
	} else {
		var answer bool
		answer, err = ui.Confirm(ctx, p.Title, p.Message, p.Opts)
		confirmed = json.RawMessage(strconv.FormatBool(answer))
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			return &CallResultPayload{Error: &ErrorInfo{Code: "ui_error", Message: err.Error()}}, nil
		}
		confirmed = json.RawMessage("false")
	}
	//portlint:allow mapkeyorder host-runtime IPC reply the Go, Rust, Python and Node SDKs read by member name, not Pi output; it has one member
	result, _ := json.Marshal(map[string]json.RawMessage{"confirmed": confirmed})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleInput(ctx context.Context, ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Title       string                             `json:"title"`
		Placeholder *string                            `json:"placeholder"`
		Opts        extension.ExtensionUIDialogOptions `json:"opts"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse input args: %w", err)
	}
	if ui == extension.NoopUIContext {
		result, _ := json.Marshal(map[string]any{"text": "", "ok": false})
		return &CallResultPayload{Result: result}, nil
	}
	var text json.RawMessage
	var err error
	if values, ok := ui.(extension.DialogValueUIContext); ok {
		text, err = values.InputValue(ctx, p.Title, p.Placeholder, p.Opts)
	} else if omitter, ok := ui.(extension.PlaceholderOmitter); ok && p.Placeholder == nil {
		// An absent or null placeholder is Pi's undefined (the member is omitted from RPC's request); an empty string is a placeholder.
		text, err = stringDialogValue(omitter.InputWithoutPlaceholder(ctx, p.Title, p.Opts))
	} else {
		text, err = stringDialogValue(ui.Input(ctx, p.Title, stringOrEmpty(p.Placeholder), p.Opts))
	}
	return dialogValueResult("text", text, err)
}

func (b *UIBridge) handleFormDialog(ctx context.Context, ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var req extension.FormDialogRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, fmt.Errorf("parse formDialog args: %w", err)
	}
	if ui == nil || ui == extension.NoopUIContext {
		result, err := json.Marshal(extension.FormDialogResponse{Submitted: false})
		return &CallResultPayload{Result: result}, err
	}
	formUI, ok := ui.(extension.FormDialogUI)
	if !ok {
		result, err := json.Marshal(extension.FormDialogResponse{Submitted: false})
		return &CallResultPayload{Result: result}, err
	}
	resp, err := formUI.FormDialog(ctx, req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			resp = extension.FormDialogResponse{Submitted: false, TimedOut: errors.Is(err, context.DeadlineExceeded)}
		} else {
			return nil, err
		}
	}
	result, err := json.Marshal(resp)
	return &CallResultPayload{Result: result}, err
}

func (b *UIBridge) handleCustom(ctx context.Context, extName string, owner *Conn, ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	// Subprocess ui.custom: the TS shim runtime sends a unique key
	// plus serialisable overlay options, then streams render frames
	// and a final close event via Node→Go notifications. The bridge
	// opens an overlay on the real UI, registers the handle so the
	// notification path can route into it, and forwards every input
	// chunk back to the extension subprocess.
	var p RemoteOverlayOpenPayload
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse custom args: %w", err)
	}
	if p.Key == "" {
		// Subprocess Go/Rust SDK extensions that pass no key are
		// expecting upstream's in-process Custom() semantics: that
		// path requires a live factory closure and is unsupported
		// across a process boundary. The TS shim runtime always
		// generates a key when invoking ui.custom, so this path is
		// purely the SDK back-compat surface.
		return &CallResultPayload{
			Error: &ErrorInfo{
				Code:    "unsupported",
				Message: "ui.custom requires in-process extensions (component factories cannot be serialized)",
			},
		}, nil
	}

	// Pre-register a buffering proxy synchronously so render/close
	// notifications that arrive before the UI-side overlay has been
	// constructed are not dropped. The host reserves this proxy before
	// dispatching the call; direct bridge callers create it here.
	proxy := b.customOverlayProxyFor(extName, owner, p.Key)
	defer b.unregisterCustomOverlay(extName, owner, p.Key)

	// A custom component never waits for another: Pi's showExtensionCustom has no cross-call mutex (interactive-mode.ts:2966-3043), so
	// a second component opens over the first and the UI's focus stack decides which one reads the terminal.
	if err := ctx.Err(); err != nil {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "cancelled", Message: err.Error()},
		}, nil
	}
	stopCancel := context.AfterFunc(ctx, func() { proxy.Close(nil) })
	defer stopCancel()

	host := &customOverlayHost{ctx: ctx, bridge: b, extName: extName, owner: owner, key: p.Key, ui: ui}
	value, ok := ui.RunRemoteOverlay(
		extension.RemoteOverlayOptions{
			Title:          p.Title,
			WidthFraction:  p.WidthFraction,
			HeightFraction: p.HeightFraction,
			Overlay:        p.Overlay,
			Layout:         p.OverlayOptions,
			Blocked:        p.Blocked,
		},
		host,
		func(h extension.RemoteOverlayHandle) {
			proxy.SetTarget(h)
			extension.CallInitiated(ctx)
			if p.HasHandle && p.Overlay && owner != nil {
				if err := sendCustomOpened(ctx, owner, p.Key, proxy); err != nil {
					proxy.Close(remoteOverlayError{message: err.Error()})
				}
			}
		},
	)
	if !ok {
		// rpc-mode.ts custom(): a UI without overlays resolves custom UI to undefined.
		//portlint:allow mapkeyorder single-key map
		result, _ := json.Marshal(map[string]any{"ok": false})
		return &CallResultPayload{Result: result}, nil
	}
	if overlayErr, ok := value.(remoteOverlayError); ok {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "ui_error", Message: overlayErr.message},
		}, nil
	}
	result, _ := json.Marshal(map[string]any{"result": value, "ok": true})
	return &CallResultPayload{Result: result}, nil
}

// customOverlayHost forwards every input chunk from the Go-side
// overlay back to the Node-side extension over the bridge connection.
type customOverlayHost struct {
	ctx     context.Context
	bridge  *UIBridge
	extName string
	owner   *Conn
	key     string
	// ui is the context whose theme OnInvalidate reads; sentPalette is the palette it last sent, read and written only by the
	// goroutine that delivers the component's input.
	ui          extension.UIContext
	sentPalette string
}

func (h *customOverlayHost) OnInput(data string) {
	h.bridge.sendCustomInput(h.ctx, h.extName, h.owner, h.key, data)
}

// OnMouse hands a mouse event to the component; see
// [extension.RemoteOverlayMouseHost].
func (h *customOverlayHost) OnMouse(event extension.RemoteMouseEvent) extension.ViewMouseResult {
	return h.bridge.sendCustomMouse(h.extName, h.owner, h.key, event)
}

// CapturesViewportInput is the component's capturesViewportInput as its latest frame reported it; see [extension.RemoteOverlayViewportHost].
func (h *customOverlayHost) CapturesViewportInput() bool {
	h.bridge.mu.RLock()
	handle, ok := h.bridge.customOverlays[customOverlayOwnerPrefix(h.extName, h.owner)+h.key]
	h.bridge.mu.RUnlock()
	if !ok {
		return false
	}
	return handle.(*overlayProxy).capturesViewportInput.Load()
}

// OnFocus publishes a change of the component's focus; see [extension.RemoteOverlayFocusHost].
func (h *customOverlayHost) OnFocus(focused bool) {
	h.bridge.sendCustomFocus(h.extName, h.owner, h.key, focused)
}

// OnInvalidate publishes one invalidation of the host's TUI ([NotifyUICustomInvalidate]); see
// [extension.RemoteOverlayInvalidateHost]. A theme_change with the active palette goes first when it differs from the one this
// component was last sent, so the component builds its rows from the new colors. Both are notifies on the owner's own connection.
func (h *customOverlayHost) OnInvalidate(count int) {
	if h.owner == nil || count < 1 {
		return
	}
	if h.ui != nil {
		if theme := h.ui.Theme(); theme != nil {
			//portlint:allow jsonescape host-runtime IPC frame argument, not Pi output: the runtime reads it with JSON.parse (runtime-node/runtime.mjs theme_change), and the string is only the equality key of the palette last sent
			if palette, err := json.Marshal(theme); err == nil && string(palette) != h.sentPalette {
				h.sentPalette = string(palette)
				if h.owner.SendContext(h.ctx, &Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: "theme_change", Args: palette}}) != nil {
					// Not queued (the component's context ended or the connection closed): the palette counts as not sent.
					h.sentPalette = ""
					return
				}
			}
		}
	}
	args, _ := json.Marshal(RemoteOverlayInvalidatePayload{Key: h.key, Count: count})
	_ = h.owner.SendContext(h.ctx, &Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: NotifyUICustomInvalidate, Args: args}})
}

// overlayProxy is the buffering RemoteOverlayHandle registered
// synchronously when handleCustom starts. It absorbs UpdateLines/Close
// calls that arrive before the UI-side overlay constructor binds the
// real handle, then transparently forwards once a target is set.
//
// pig-specific: no upstream equivalent.
type overlayProxy struct {
	mu       sync.Mutex
	target   extension.RemoteOverlayHandle
	buffered []string
	width    int
	hasBuf   bool
	closed   bool
	retired  bool
	closeVal any
	lastSeq  uint64
	// view is the overlay's view surface once a frame carries a view
	// (D107); hasView buffers it until the target binds.
	view      *viewSurface
	viewWidth int
	hasView   bool
	// mouse reports that the latest frame's component takes the mouse.
	mouse atomic.Bool
	// capturesViewportInput is the capturesViewportInput the latest frame carried.
	capturesViewportInput atomic.Bool
}

func newOverlayProxy() *overlayProxy {
	return &overlayProxy{}
}

func (p *overlayProxy) UpdateLines(lines []string) {
	p.UpdateFrame(lines, 0, 0, 0)
}

func (p *overlayProxy) UpdateFrame(lines []string, width int, seq uint64, currentWidth int) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if width > 0 && currentWidth > 0 && width != currentWidth {
		p.mu.Unlock()
		return
	}
	if seq > 0 && seq <= p.lastSeq {
		p.mu.Unlock()
		return
	}
	if seq > 0 {
		p.lastSeq = seq
	}
	if p.view != nil {
		// A frame without a view ends the view and its host-owned state.
		p.view.close()
		p.view = nil
	}
	if p.target != nil {
		target := p.target
		p.mu.Unlock()
		updateOverlayLines(target, lines, width)
		return
	}
	p.buffered = append([]string(nil), lines...)
	p.width = width
	p.hasBuf = true
	p.hasView = false
	p.mu.Unlock()
}

// UpdateViewFrame accepts a ui.custom frame carrying a view (D107), under
// the same stale-width and seq rules as a lines frame.
func (p *overlayProxy) UpdateViewFrame(conn *Conn, key string, raw json.RawMessage, lines []string, width int, seq uint64, currentWidth int) {
	p.mu.Lock()
	if p.closed || (width > 0 && currentWidth > 0 && width != currentWidth) || (seq > 0 && seq <= p.lastSeq) {
		p.mu.Unlock()
		return
	}
	if seq > 0 {
		p.lastSeq = seq
	}
	if p.view == nil {
		p.view = newConnViewSurface(conn, key)
		p.view.repaint = p.repaintView
	}
	view := p.view
	p.mu.Unlock()
	if !acceptView(view, "ui.custom "+key, raw, lines) {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.viewWidth = width
	target := p.target
	if target == nil {
		p.hasView, p.hasBuf = true, false
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	updateOverlayView(target, view, width)
}

// repaintView draws again after a change the view made on its own.
func (p *overlayProxy) repaintView() {
	p.mu.Lock()
	target, view, width, closed := p.target, p.view, p.viewWidth, p.closed
	p.mu.Unlock()
	if target != nil && !closed {
		updateOverlayView(target, view, width)
	}
}

func (p *overlayProxy) Close(result any) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.closeVal = result
	if p.view != nil {
		p.view.close()
	}
	if p.target != nil {
		target := p.target
		p.mu.Unlock()
		target.Close(result)
		return
	}
	p.mu.Unlock()
}

// Retire takes the overlay off the screen and leaves the ui.custom call waiting (extension.RemoteOverlayRetirer). A retire before the target binds is applied
// when it does.
func (p *overlayProxy) Retire() {
	p.mu.Lock()
	p.retired = true
	target := p.target
	p.mu.Unlock()
	if target != nil {
		retireOverlayTarget(target)
	}
}

func retireOverlayTarget(target extension.RemoteOverlayHandle) {
	if retirer, ok := target.(extension.RemoteOverlayRetirer); ok {
		retirer.Retire()
	}
}

// SetTarget binds the real overlay handle. Any buffered lines or close
// signal collected before binding is drained into the target.
func (p *overlayProxy) SetTarget(target extension.RemoteOverlayHandle) {
	if target == nil {
		return
	}
	p.mu.Lock()
	if p.target != nil {
		p.mu.Unlock()
		target.Close(remoteOverlayError{message: "focused overlay target is already bound"})
		return
	}
	p.target = target
	hasBuf := p.hasBuf
	lines := p.buffered
	width := p.width
	hasView, view, viewWidth := p.hasView, p.view, p.viewWidth
	closed, retired := p.closed, p.retired
	closeVal := p.closeVal
	p.buffered = nil
	p.hasBuf = false
	p.hasView = false
	p.mu.Unlock()
	if hasBuf {
		updateOverlayLines(target, lines, width)
	}
	if hasView {
		updateOverlayView(target, view, viewWidth)
	}
	if closed {
		target.Close(closeVal)
	}
	if retired {
		retireOverlayTarget(target)
	}
}

// A width-aware target checks the terminal geometry again at paint time, since
// a cached frame can become stale after the bridge accepts it.
func updateOverlayLines(target extension.RemoteOverlayHandle, lines []string, width int) {
	if framed, ok := target.(interface{ UpdateLinesAt([]string, int) }); ok {
		framed.UpdateLinesAt(lines, width)
		return
	}
	target.UpdateLines(lines)
}

// updateOverlayView hands a view surface to a target that draws views, and
// its lines at the frame's width to one that does not.
func updateOverlayView(target extension.RemoteOverlayHandle, view *viewSurface, width int) {
	if v, ok := target.(extension.ViewTarget); ok {
		v.UpdateViewAt(view, width)
		return
	}
	updateOverlayLines(target, view.Render(width), width)
}

func (b *UIBridge) handleEditor(ctx context.Context, ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Title   string  `json:"title"`
		Prefill *string `json:"prefill"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse editor args: %w", err)
	}
	if ui == extension.NoopUIContext {
		result, _ := json.Marshal(map[string]any{"text": "", "ok": false})
		return &CallResultPayload{Result: result}, nil
	}
	var text json.RawMessage
	var err error
	if values, ok := ui.(extension.DialogValueUIContext); ok {
		text, err = values.EditorValue(ctx, p.Title, p.Prefill)
	} else if omitter, ok := ui.(extension.PrefillOmitter); ok && p.Prefill == nil {
		// An absent or null prefill is Pi's undefined (the member is omitted from RPC's request); an empty string is a prefill.
		text, err = stringDialogValue(omitter.EditorWithoutPrefill(ctx, p.Title))
	} else {
		text, err = stringDialogValue(ui.Editor(ctx, p.Title, stringOrEmpty(p.Prefill)))
	}
	return dialogValueResult("text", text, err)
}

// stringDialogValue is the JSON of a string-typed dialog result, for a bound UI that does not implement [extension.DialogValueUIContext].
func stringDialogValue(text string, err error) (json.RawMessage, error) {
	if err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(text)
	return encoded, nil
}

// dialogValueResult is the ui.select, ui.input and ui.editor reply: member carries the dialog's JSON result as the user's client sent it (rpc-mode.ts resolves
// `"value" in r ? r.value : undefined`), so it can be any JSON value, `null` included. An undefined result (context.Canceled) is {member: "", ok: false}.
func dialogValueResult(member string, value json.RawMessage, err error) (*CallResultPayload, error) {
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			return &CallResultPayload{Error: &ErrorInfo{Code: "ui_error", Message: err.Error()}}, nil
		}
		//portlint:allow mapkeyorder host-runtime IPC reply the Go, Rust, Python and Node SDKs read by member name, not Pi output
		result, _ := json.Marshal(map[string]any{member: "", "ok": false})
		return &CallResultPayload{Result: result}, nil
	}
	//portlint:allow mapkeyorder host-runtime IPC reply the Go, Rust, Python and Node SDKs read by member name, not Pi output
	result, _ := json.Marshal(map[string]any{member: value, "ok": true})
	return &CallResultPayload{Result: result}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Category 3: Component Factories
// ═══════════════════════════════════════════════════════════════════════════════

type surfaceOwner struct {
	extName string
	conn    *Conn
	id      int
}

// admitSurface fences frame updates by the installed factory's identity. Callers hold the slot's application lock.
func (b *UIBridge) admitSurface(kind string, owner surfaceOwner, updateOnly bool) bool {
	b.mu.Lock()
	previous, exists := b.surfaceOwners[kind]
	if updateOnly {
		b.mu.Unlock()
		return exists && previous == owner
	}
	b.surfaceOwners[kind] = owner
	b.mu.Unlock()
	if previous != owner && previous.conn != nil && previous.id != 0 {
		args, _ := json.Marshal(map[string]any{"kind": kind, "surfaceId": previous.id})
		_ = previous.conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: "ui.surface_retired", Args: args}})
	}
	return true
}

func (b *UIBridge) handleSetFooter(extName string, conn *Conn, args json.RawMessage) (*CallResultPayload, error) {
	b.footerMu.Lock()
	defer b.footerMu.Unlock()
	var p struct {
		Clear      bool            `json:"clear"`
		Lines      []string        `json:"lines"`
		Width      int             `json:"width"`
		SurfaceID  int             `json:"surfaceId"`
		UpdateOnly bool            `json:"updateOnly"`
		View       json.RawMessage `json:"view"`
	}
	_ = json.Unmarshal(args, &p)
	if !b.admitSurface("footer", surfaceOwner{extName: extName, conn: conn, id: p.SurfaceID}, p.UpdateOnly) {
		return &CallResultPayload{}, nil
	}
	cleared := p.Clear || len(args) == 0 || string(args) == "null"
	var factory extension.FooterFactory
	var view *extension.FramedView
	if !cleared {
		factory = extension.FrameFooter(p.Lines, p.Width)
		if hasView(p.View) {
			var ok bool
			if view, ok = b.slotView("footer", conn, p.View, p.Lines, p.Width); !ok {
				return &CallResultPayload{}, nil
			}
			factory = extension.ViewFooter(*view)
		}
	}
	b.mu.Lock()
	if view == nil && b.footerView != nil {
		b.footerView.close()
		b.footerView, b.footerViewConn = nil, nil
	}
	b.pendingFooterSet = true
	b.pendingFooterClear = cleared
	b.pendingFooterView = view
	if cleared {
		b.pendingFooter = nil
	} else {
		b.pendingFooter = append([]string(nil), p.Lines...)
		b.pendingFooterW = p.Width
	}
	ui := b.uiCtx
	b.mu.Unlock()
	ui.SetFooter(factory)
	return &CallResultPayload{}, nil
}

// slotView accepts a header or footer frame carrying a view (D107) on the
// slot's view surface, made anew when another connection sets the slot. It
// reports false for a rejected frame, which leaves the slot as it is.
func (b *UIBridge) slotView(kind string, conn *Conn, raw json.RawMessage, lines []string, width int) (*extension.FramedView, bool) {
	b.mu.Lock()
	surface, surfaceConn := &b.footerView, &b.footerViewConn
	if kind == "header" {
		surface, surfaceConn = &b.headerView, &b.headerViewConn
	}
	if *surface == nil || *surfaceConn != conn {
		if *surface != nil {
			(*surface).close()
		}
		*surface = newConnViewSurface(conn, "")
		(*surface).repaint = b.Invalidate
		*surfaceConn = conn
	}
	view := *surface
	b.mu.Unlock()
	if !acceptView(view, kind, raw, lines) {
		return nil, false
	}
	framedWidth := 0
	if lines != nil {
		framedWidth = width
	}
	return &extension.FramedView{View: view, Width: framedWidth}, true
}

func (b *UIBridge) handleSetHeader(extName string, conn *Conn, args json.RawMessage) (*CallResultPayload, error) {
	b.headerMu.Lock()
	defer b.headerMu.Unlock()
	var p struct {
		Clear      bool            `json:"clear"`
		Lines      []string        `json:"lines"`
		Width      int             `json:"width"`
		SurfaceID  int             `json:"surfaceId"`
		UpdateOnly bool            `json:"updateOnly"`
		View       json.RawMessage `json:"view"`
	}
	_ = json.Unmarshal(args, &p)
	if !b.admitSurface("header", surfaceOwner{extName: extName, conn: conn, id: p.SurfaceID}, p.UpdateOnly) {
		return &CallResultPayload{}, nil
	}
	cleared := p.Clear || len(args) == 0 || string(args) == "null"
	var factory extension.HeaderFactory
	var view *extension.FramedView
	if !cleared {
		factory = extension.FrameHeader(p.Lines, p.Width)
		if hasView(p.View) {
			var ok bool
			if view, ok = b.slotView("header", conn, p.View, p.Lines, p.Width); !ok {
				return &CallResultPayload{}, nil
			}
			factory = extension.ViewHeader(*view)
		}
	}
	b.mu.Lock()
	if view == nil && b.headerView != nil {
		b.headerView.close()
		b.headerView, b.headerViewConn = nil, nil
	}
	b.pendingHeaderSet = true
	b.pendingHeaderClear = cleared
	b.pendingHeaderView = view
	b.pendingLogin = nil
	if cleared {
		b.pendingHeader = nil
	} else {
		b.pendingHeader = append([]string(nil), p.Lines...)
		b.pendingHeaderW = p.Width
	}
	ui := b.uiCtx
	b.mu.Unlock()
	ui.SetHeader(factory)
	return &CallResultPayload{}, nil
}

// pig additive (D60): apply the typed native login call while preserving the
// shared header slot and the latest pending operation before UI binding.
func (b *UIBridge) handleSetLogin(extName string, conn *Conn, args json.RawMessage) (*CallResultPayload, error) {
	if _, err := extension.DecodeLoginDefinitionJSON(args); err != nil {
		return &CallResultPayload{Error: &ErrorInfo{Code: "invalid_login", Message: err.Error()}}, nil
	}
	var definition extension.LoginDefinition
	if err := json.Unmarshal(args, &definition); err != nil {
		return &CallResultPayload{Error: &ErrorInfo{Code: "invalid_login", Message: "decode login definition: " + err.Error()}}, nil
	}
	definition = *cloneLoginDefinition(&definition)

	b.headerMu.Lock()
	defer b.headerMu.Unlock()
	b.mu.RLock()
	ui, ready := b.uiCtx, b.uiReady
	b.mu.RUnlock()
	if ready {
		if err := ui.SetLogin(definition); err != nil {
			// A rejected login installs no replacement and leaves the header slot as it was.
			return &CallResultPayload{Error: &ErrorInfo{Code: "ui_error", Message: "set login: " + err.Error()}}, nil
		}
	}

	b.admitSurface("header", surfaceOwner{extName: extName, conn: conn}, false)
	b.mu.Lock()
	b.pendingHeaderSet = false
	b.pendingHeader = nil
	b.pendingHeaderView = nil
	if ready {
		b.pendingLogin = nil
	} else {
		b.pendingLogin = cloneLoginDefinition(&definition)
	}
	b.mu.Unlock()
	return &CallResultPayload{}, nil
}

// pig divergence (D2): register an extension's sprite with the UI's sprite catalogue. The bridge keeps it, so a UI bound
// later receives it, and drops it with its extension.
func (b *UIBridge) handleRegisterSprite(extName string, args json.RawMessage) (*CallResultPayload, error) {
	definition, err := extension.DecodeSpriteDefinitionJSON(args)
	if err != nil {
		return &CallResultPayload{Error: &ErrorInfo{Code: "invalid_sprite", Message: err.Error()}}, nil
	}
	b.spritesMu.Lock()
	defer b.spritesMu.Unlock()
	b.mu.RLock()
	ui, ready := b.uiCtx, b.uiReady
	b.mu.RUnlock()
	if registrar, ok := ui.(extension.SpriteRegistrar); ok && ready {
		if err := registrar.RegisterSprite(extName, definition); err != nil {
			return &CallResultPayload{Error: &ErrorInfo{Code: "ui_error", Message: "register sprite: " + err.Error()}}, nil
		}
	}
	if b.sprites == nil {
		b.sprites = map[string][]extension.ValidatedSpriteDefinition{}
	}
	owned := b.sprites[extName]
	if i := slices.IndexFunc(owned, func(d extension.ValidatedSpriteDefinition) bool { return d.ID() == definition.ID() }); i >= 0 {
		owned[i] = definition
	} else {
		b.sprites[extName] = append(owned, definition)
	}
	return &CallResultPayload{}, nil
}

// dropSprites forgets the sprites extName registered and takes them out of the UI's catalogue.
func (b *UIBridge) dropSprites(extName string) {
	b.spritesMu.Lock()
	defer b.spritesMu.Unlock()
	if _, ok := b.sprites[extName]; !ok {
		return
	}
	delete(b.sprites, extName)
	b.mu.RLock()
	ui := b.uiCtx
	b.mu.RUnlock()
	if registrar, ok := ui.(extension.SpriteRegistrar); ok {
		registrar.UnregisterSprites(extName)
	}
}

func cloneLoginDefinition(definition *extension.LoginDefinition) *extension.LoginDefinition {
	if definition == nil {
		return nil
	}
	clone := *definition
	clone.Brand = append([]string(nil), definition.Brand...)
	clone.Hero = append([]string(nil), definition.Hero...)
	clone.Mascot = append([]string(nil), definition.Mascot...)
	clone.Palette = maps.Clone(definition.Palette)
	return &clone
}

func (b *UIBridge) handleSetTitle(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setTitle args: %w", err)
	}
	ui.SetTitle(p.Title)
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleSetEditorComponent(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	// An SDK extension's setEditorComponent(undefined): restore the host's
	// editor, whichever extension installed the current one. A Node
	// extension's editor component runs in its own process and installs
	// through the ui.editor.* notifies (editor_proxy.go).
	var p struct {
		Clear bool `json:"clear"`
	}
	_ = json.Unmarshal(args, &p)
	if !p.Clear {
		return &CallResultPayload{}, nil
	}
	b.mu.Lock()
	current := b.editor
	b.editor = nil
	b.mu.Unlock()
	if current != nil {
		current.Close()
	}
	ui.SetEditorComponent(nil)
	return &CallResultPayload{}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Category 4: Editor Access
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handlePasteToEditor(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse pasteToEditor args: %w", err)
	}
	ui.PasteToEditor(p.Text)
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleSetEditorText(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setEditorText args: %w", err)
	}
	ui.SetEditorText(p.Text)
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleGetEditorText(ui extension.UIContext) (*CallResultPayload, error) {
	text := ui.GetEditorText()
	result, _ := json.Marshal(map[string]any{"text": text})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetEditorComponent(ui extension.UIContext) (*CallResultPayload, error) {
	// The factory is a function of the host process; an extension process keeps its own factory (runtime.mjs getEditorComponent), so the wire
	// carries whether the host has one installed.
	var installed any
	if ui.GetEditorComponent() != nil {
		installed = true
	}
	result, _ := json.Marshal(map[string]any{"component": installed})
	return &CallResultPayload{Result: result}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Category 5: Theme
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handleTheme(ui extension.UIContext) (*CallResultPayload, error) {
	theme := ui.Theme()
	if ui == extension.NoopUIContext {
		// Upstream runner.ts:noOpUIContext still exposes the active theme.
		b.mu.RLock()
		activeTheme := b.theme
		b.mu.RUnlock()
		if activeTheme != nil {
			theme = activeTheme()
		}
	}
	result, err := json.Marshal(map[string]any{"theme": theme})
	if err != nil {
		return nil, fmt.Errorf("serialize theme: %w", err)
	}
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetAllThemes(ui extension.UIContext) (*CallResultPayload, error) {
	themes := ui.GetAllThemes()
	if themes == nil {
		themes = []extension.ThemeMeta{}
	}
	result, _ := json.Marshal(map[string]any{"themes": themes})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetTheme(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse getTheme args: %w", err)
	}
	theme, err := ui.GetTheme(p.Name)
	if err != nil {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "not_found", Message: err.Error()},
		}, nil
	}
	result, err := json.Marshal(map[string]any{"theme": theme})
	if err != nil {
		return nil, fmt.Errorf("serialize theme %q: %w", p.Name, err)
	}
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleSetTheme(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Theme string `json:"theme"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setTheme args: %w", err)
	}
	res := ui.SetTheme(extension.ThemeName(p.Theme))
	result, _ := json.Marshal(res)
	return &CallResultPayload{Result: result}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Category 6: Tool expansion
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handleGetToolsExpanded(ui extension.UIContext) (*CallResultPayload, error) {
	expanded := ui.GetToolsExpanded()
	result, _ := json.Marshal(map[string]any{"expanded": expanded})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleSetToolsExpanded(ui extension.UIContext, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Expanded bool `json:"expanded"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setToolsExpanded args: %w", err)
	}
	ui.SetToolsExpanded(p.Expanded)
	return &CallResultPayload{}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Category 7: Advanced UI (streaming/callback: protocol stubs)
// ═══════════════════════════════════════════════════════════════════════════════

// handleOnTerminalInput subscribes a subprocess extension to raw terminal
// input through the UI's remote listener registration.
//
// Upstream's handler is synchronous: input waits for its verdict before it is
// handled, and the verdict's `data` replaces the chunk. The registered handler
// therefore asks the extension and waits with no deadline, like upstream's
// awaited listener; the UI calls it off its input loop. An extension whose
// dispatcher stops answering fails its D56 heartbeat, which ends the wait and
// reports the extension unresponsive; the chunk is then delivered unchanged.
func (b *UIBridge) handleOnTerminalInput(extName string, _ json.RawMessage) (*CallResultPayload, error) {
	b.mu.Lock()
	ui := b.uiCtx
	conn := b.extConns[extName]
	b.mu.Unlock()
	if ui == nil || conn == nil {
		return &CallResultPayload{Error: &ErrorInfo{
			Code:    "unsupported",
			Message: "onTerminalInput requires an interactive UI and a connected extension",
		}}, nil
	}

	unsubscribe := ui.OnRemoteTerminalInput(extName, func(ctx context.Context, data string) extension.TerminalInputResult {
		state, ok := ctx.Value(terminalInputStateKey{}).(terminalInputState)
		if !ok {
			state = terminalInputState{editorText: ui.GetEditorText(), toolsExpanded: ui.GetToolsExpanded()}
		}
		args, err := json.Marshal(TerminalInputArgs{Data: data, EditorText: state.editorText, ToolsExpanded: state.toolsExpanded})
		if err != nil {
			return extension.TerminalInputResult{}
		}
		if b.onRuntimeStateMutated != nil {
			b.onRuntimeStateMutated(extName)
		}
		resp, err := conn.Request(ctx, &Envelope{
			Type:    MsgRequest,
			Request: &RequestPayload{Method: "terminal_input", Args: args},
		})
		if err != nil || resp.Response == nil || resp.Response.Error != nil || resp.Response.Result == nil {
			return extension.TerminalInputResult{}
		}
		var out struct {
			Consume bool    `json:"consume"`
			Data    *string `json:"data"`
		}
		if err := json.Unmarshal(resp.Response.Result, &out); err != nil {
			return extension.TerminalInputResult{}
		}
		return extension.TerminalInputResult{Consume: out.Consume, Data: out.Data}
	})

	var once sync.Once
	retire := func() { once.Do(unsubscribe) }
	b.mu.Lock()
	if b.terminalInputSubs == nil {
		b.terminalInputSubs = map[string]func(){}
	}
	// A restarted extension subscribes again on its new connection; the
	// listener bound to the old connection leaves the input path.
	previous := b.terminalInputSubs[extName]
	b.terminalInputSubs[extName] = retire
	b.mu.Unlock()
	if previous != nil {
		previous()
	}

	return &CallResultPayload{}, nil
}

// handleOffTerminalInput releases the extension's raw-input subscription.
func (b *UIBridge) handleOffTerminalInput(extName string, _ json.RawMessage) (*CallResultPayload, error) {
	b.mu.Lock()
	retire := b.terminalInputSubs[extName]
	delete(b.terminalInputSubs, extName)
	b.mu.Unlock()
	if retire != nil {
		retire()
	}
	return &CallResultPayload{}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Category 8: Agent Actions (ExtensionActions)
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handleSendMessage(owner *Conn, call *CallPayload, actions *HostCallbacks) (*CallResultPayload, error) {
	var p struct {
		Message    extension.CustomMessageRef `json:"message"`
		Options    SendMessageOptions         `json:"options"`
		YieldToken string                     `json:"yield_token"`
	}
	if err := json.Unmarshal(call.Args, &p); err != nil {
		return nil, fmt.Errorf("parse sendMessage args: %w", err)
	}
	// A message that starts or joins a run is the one whose Session method can reject (agent-session.ts:2339-2344). The runtime reports no yield for a send
	// made while the agent_settled handlers run, which the Session holds back (holdAfterSend), so nothing would end its run.
	if p.Options.TriggerTurn != nil && *p.Options.TriggerTurn && p.Options.DeliverAs != string(extension.DeliverAsNextTurn) && b.afterRun != nil && owner != nil && !inAgentSettled(owner, call.ParentRequestID) {
		p.Options.AfterRun = b.afterRun(owner, call.ParentRequestID, p.YieldToken)
	}
	if actions == nil || actions.SendMessage == nil {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "not_ready", Message: "agent session not initialized"},
		}, nil
	}
	if err := actions.SendMessage(p.Message, p.Options); err != nil {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "send_failed", Message: err.Error()},
		}, nil
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleSendUserMessage(owner *Conn, call *CallPayload, actions *HostCallbacks) (*CallResultPayload, error) {
	var p struct {
		Content any                    `json:"content"`
		Options SendUserMessageOptions `json:"options"`
		// YieldToken names the send for NotifyHandlerYielded; a runtime with an event loop sends it when the message names no delivery, the only send Pi can refuse.
		YieldToken string `json:"yield_token"`
	}
	if err := json.Unmarshal(call.Args, &p); err != nil {
		return nil, fmt.Errorf("parse sendUserMessage args: %w", err)
	}
	// Only a send that names no delivery can be refused (agent-session.ts:2240-2244), so a queued one pays for no report.
	if p.Options.DeliverAs == "" && b.afterRun != nil && owner != nil {
		p.Options.AfterRun = b.afterRun(owner, call.ParentRequestID, p.YieldToken)
	}
	if actions == nil || actions.SendUserMessage == nil {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "not_ready", Message: "agent session not initialized"},
		}, nil
	}
	if err := actions.SendUserMessage(p.Content, p.Options); err != nil {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "send_failed", Message: err.Error()},
		}, nil
	}
	return &CallResultPayload{}, nil
}

// DirectEntryAppend is a custom entry ctx.sessionManager.appendCustomEntry
// appended in the extension process: upstream's SessionManager returns the
// entry's id synchronously, so the extension generates the id and timestamp
// and the host writes the entry with them.
type DirectEntryAppend struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	// Event marks pi.appendEntry, which the Node runtime also appends in its own process: the mode emits entry_appended for it as for a host-assigned pi.appendEntry (agent-session.ts:3406-3411). ctx.sessionManager.appendCustomEntry leaves it false and only writes the log.
	Event bool `json:"event,omitempty"`
}

func (b *UIBridge) handleAppendEntry(actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		CustomType string             `json:"customType"`
		Data       any                `json:"data"`
		Direct     *DirectEntryAppend `json:"direct"`
	}
	// `data` is the object the extension wrote; it keeps the member order JSON.stringify gave it.
	if err := orderedjson.UnmarshalFields(args, &p, "data"); err != nil {
		return nil, fmt.Errorf("parse appendEntry args: %w", err)
	}
	if actions == nil || actions.AppendEntry == nil {
		return &CallResultPayload{}, nil
	}
	if err := actions.AppendEntry(p.CustomType, p.Data, p.Direct); err != nil {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "append_failed", Message: err.Error()},
		}, nil
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleAppendUsage(actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var record extension.UsageRecord
	if err := json.Unmarshal(args, &record); err != nil {
		return nil, fmt.Errorf("parse appendUsage args: %w", err)
	}
	if actions == nil || actions.AppendUsage == nil {
		return &CallResultPayload{}, nil
	}
	if err := actions.AppendUsage(record); err != nil {
		return &CallResultPayload{
			Error: &ErrorInfo{Code: "append_failed", Message: err.Error()},
		}, nil
	}
	return &CallResultPayload{}, nil
}

// hasExecAction reports whether a session bound the exec action.
func (b *UIBridge) hasExecAction() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.actions != nil && (b.actions.ExecContext != nil || b.actions.Exec != nil)
}

func (b *UIBridge) handleExec(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p ExecArgs
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse exec args: %w", err)
	}
	if actions == nil || (actions.ExecContext == nil && actions.Exec == nil) {
		extension.CallInitiated(ctx)
		result, _ := json.Marshal(extension.ExecResult{Code: 127, Stderr: "exec not available"})
		return &CallResultPayload{Result: result}, nil
	}
	var (
		res extension.ExecResult
		err error
	)
	if actions.ExecContext != nil {
		res, err = actions.ExecContext(ctx, p.Command, p.Args, p.Options)
	} else {
		res, err = actions.Exec(p.Command, p.Args, p.Options)
		// A legacy callback has no initiation reporter. Its return is the first
		// point at which the bridge knows the callback actually ran.
		extension.CallInitiated(ctx)
	}
	if err != nil {
		return nil, err
	}
	result, _ := json.Marshal(res)
	return &CallResultPayload{Result: result}, nil
}

// extensionPathOf is the path extName was selected from, or extName itself when the bridge has no host.
func (b *UIBridge) extensionPathOf(extName string) string {
	if b.extensionPath != nil {
		return b.extensionPath(extName)
	}
	return extName
}

func (b *UIBridge) flagValue(actions *HostCallbacks, extName, name string) any {
	var value any
	if actions != nil && actions.GetFlag != nil {
		value = actions.GetFlag(extName, name)
	}
	if b.resolveFlag != nil {
		value = b.resolveFlag(extName, name, value)
	}
	return value
}

func (b *UIBridge) handleGetFlag(extName string, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse getFlag args: %w", err)
	}
	value := b.flagValue(actions, extName, p.Name)
	result, _ := json.Marshal(map[string]any{"value": value})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetSessionName(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.GetSessionName == nil {
		result, _ := json.Marshal(map[string]any{"name": ""})
		return &CallResultPayload{Result: result}, nil
	}
	name := actions.GetSessionName()
	result, _ := json.Marshal(map[string]any{"name": name})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetSessionID(actions *HostCallbacks) (*CallResultPayload, error) {
	id := ""
	if actions != nil && actions.GetSessionID != nil {
		id = actions.GetSessionID()
	}
	result, _ := json.Marshal(map[string]any{"sessionId": id})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetSessionFile(actions *HostCallbacks) (*CallResultPayload, error) {
	file := ""
	if actions != nil && actions.GetSessionFile != nil {
		file = actions.GetSessionFile()
	}
	result, _ := json.Marshal(map[string]any{"sessionFile": file})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetLeafID(actions *HostCallbacks) (*CallResultPayload, error) {
	leafID := ""
	if actions != nil && actions.GetLeafID != nil {
		leafID = actions.GetLeafID()
	}
	result, _ := json.Marshal(map[string]any{"leafId": leafID})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleSetSessionName(actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setSessionName args: %w", err)
	}
	if actions != nil && actions.SetSessionName != nil {
		if err := actions.SetSessionName(p.Name); err != nil {
			return nil, err
		}
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleSetLabel(actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	// The label as the extension gave it: a string, null, or no member for a call without a label (JSON.stringify leaves an undefined argument out).
	var p struct {
		EntryID string  `json:"entryId"`
		Label   *string `json:"label"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setLabel args: %w", err)
	}
	if actions != nil && actions.SetLabel != nil {
		if err := actions.SetLabel(p.EntryID, p.Label, p.Label == nil && orderedjson.IsNullMember(args, "label")); err != nil {
			return nil, err
		}
	}
	return &CallResultPayload{}, nil
}

// nonNilNames keeps "narrowed to no tools" distinct from an absent value on the wire: a nil slice marshals to null, which
// every SDK rejects as a missing field, while an empty one marshals to [].
func nonNilNames(names []string) []string {
	if names == nil {
		return []string{}
	}
	return names
}

func (b *UIBridge) handleGetActiveTools(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.GetActiveTools == nil {
		result, _ := json.Marshal(map[string]any{"tools": []string{}})
		return &CallResultPayload{Result: result}, nil
	}
	tools := nonNilNames(actions.GetActiveTools())
	result, _ := json.Marshal(map[string]any{"tools": tools})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetAllTools(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.GetAllTools == nil {
		result, _ := json.Marshal(map[string]any{"tools": []ToolInfo{}})
		return &CallResultPayload{Result: result}, nil
	}
	tools := actions.GetAllTools()
	type sdkToolInfo struct {
		ToolInfo
		// Deprecated field of the Go, Rust and Python SDK ToolInfo.
		Source string `json:"source,omitempty"`
	}
	out := make([]sdkToolInfo, len(tools))
	for i, tool := range tools {
		out[i] = sdkToolInfo{ToolInfo: tool, Source: tool.Source}
	}
	result, _ := json.Marshal(map[string]any{"tools": out})
	return &CallResultPayload{Result: result}, nil
}

// handleToolReachesTools runs the reachesTools of the tool getAllTools lists under the name, as upstream's extension calls the
// function its ToolInfo carries. The hook is synchronous and has no call context; a hook that throws (a panic, which is how a
// subprocess extension's failed answer surfaces) fails the call with its error.
//
// upstream: types.ts:621 (reachesTools), agent-session.ts:1507 (getAllTools)
func (b *UIBridge) handleToolReachesTools(actions *HostCallbacks, args json.RawMessage) (result *CallResultPayload, failure error) {
	var p ToolReachesToolsArgs
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse %s args: %w", CallToolReachesTools, err)
	}
	var reaches ToolInfoReachesTools
	if actions != nil && actions.GetAllTools != nil {
		for _, tool := range actions.GetAllTools() {
			if tool.Name == p.Tool {
				reaches = tool.ReachesTools
				break
			}
		}
	}
	if reaches == nil {
		return nil, fmt.Errorf("tool %s has no reachesTools", p.Tool)
	}
	input := p.Input
	if len(input) == 0 || string(input) == "null" {
		input = json.RawMessage(`{}`)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			result = nil
			if err, ok := recovered.(error); ok {
				failure = err
			} else {
				failure = fmt.Errorf("%v", recovered)
			}
		}
	}()
	reach := reaches(input)
	var answer any = "all"
	if !reach.All {
		answer = nonNilNames(reach.Words)
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	return &CallResultPayload{Result: encoded}, nil
}

// handleGetCallableTools answers ctx.tools with the tools the session lists when the call runs, never a copy taken earlier: Pi's getter calls getCallableToolsFn each time it is read (runner.ts:958-961). Without the action the list is empty (runner.ts:379).
func (b *UIBridge) handleGetCallableTools(actions *HostCallbacks) (*CallResultPayload, error) {
	tools := []extension.AgentTool{}
	if actions != nil && actions.GetCallableTools != nil {
		if listed := actions.GetCallableTools(); listed != nil {
			tools = listed
		}
	}
	result, err := json.Marshal(CallableToolsResult{Tools: tools})
	if err != nil {
		return nil, err
	}
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleSetActiveTools(actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Tools []string `json:"tools"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setActiveTools args: %w", err)
	}
	if actions != nil && actions.SetActiveTools != nil {
		actions.SetActiveTools(p.Tools)
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleRefreshTools(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions != nil && actions.RefreshTools != nil {
		if err := actions.RefreshTools(); err != nil {
			return nil, err
		}
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleGetCommands(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.GetCommands == nil {
		result, _ := json.Marshal(map[string]any{"commands": []CommandInfo{}})
		return &CallResultPayload{Result: result}, nil
	}
	commands := actions.GetCommands()
	result, _ := json.Marshal(map[string]any{"commands": commands})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleSetModel(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p SetModelArgs
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setModel args: %w", err)
	}
	model, err := decodeSetModelObject(p.Model)
	if err != nil {
		return nil, err
	}
	if actions == nil || actions.SetModel == nil {
		extension.CallInitiated(ctx)
		result, _ := json.Marshal(SetModelResult{Error: "not ready"})
		return &CallResultPayload{Result: result}, nil
	}
	ok, err := actions.SetModel(ctx, model)
	if err != nil {
		result, _ := json.Marshal(SetModelResult{Error: err.Error()})
		return &CallResultPayload{Result: result}, nil
	}
	result, _ := json.Marshal(SetModelResult{Success: ok})
	return &CallResultPayload{Result: result}, nil
}

// decodeSetModelObject reads the model object of a setModel call. The wire has one shape for a model, the object: a `provider/id` string, which an
// extension built with an SDK older than the object form sends, is rejected rather than looked up.
func decodeSetModelObject(raw json.RawMessage) (*ai.Model, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, errors.New("setModel: model must be a model object")
	}
	decoded, known, err := ai.DecodeStoredModel(raw)
	if err != nil {
		return nil, fmt.Errorf("setModel: %w", err)
	}
	model, chat := decoded.(*ai.Model)
	if !known || !chat || model == nil {
		return nil, errors.New("setModel: model must be a chat model object")
	}
	if model.ID == "" {
		return nil, errors.New("setModel: model has no id")
	}
	return model, nil
}

// handleResolveModel answers CallResolveModel. An error of the build is the result's error, which the SDK's string form reports as the error of its
// set-model without sending one.
func (b *UIBridge) handleResolveModel(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p ResolveModelArgs
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse resolveModel args: %w", err)
	}
	reply := func(result ResolveModelResult) (*CallResultPayload, error) {
		encoded, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		return &CallResultPayload{Result: encoded}, nil
	}
	if actions == nil || actions.ResolveModel == nil {
		extension.CallInitiated(ctx)
		return reply(ResolveModelResult{Error: "not ready"})
	}
	model, err := actions.ResolveModel(ctx, p.Spec)
	if err != nil {
		return reply(ResolveModelResult{Error: err.Error()})
	}
	object, err := extension.ModelObject(model)
	if err != nil {
		return reply(ResolveModelResult{Error: err.Error()})
	}
	if object == nil {
		return reply(ResolveModelResult{Error: "model not found: " + p.Spec})
	}
	return reply(ResolveModelResult{Model: object})
}

func (b *UIBridge) handleGetThinkingLevel(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.GetThinkingLevel == nil {
		result, _ := json.Marshal(map[string]any{"level": ""})
		return &CallResultPayload{Result: result}, nil
	}
	level := actions.GetThinkingLevel()
	result, _ := json.Marshal(map[string]any{"level": level})
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleSetThinkingLevel(actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Level string `json:"level"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setThinkingLevel args: %w", err)
	}
	if actions != nil && actions.SetThinkingLevel != nil {
		actions.SetThinkingLevel(p.Level)
	}
	return &CallResultPayload{}, nil
}

func (b *UIBridge) handleGetContextUsage(actions *HostCallbacks) (*CallResultPayload, error) {
	var usage *extension.ContextUsage
	if actions != nil && actions.GetContextUsage != nil {
		usage = actions.GetContextUsage()
	}
	result, _ := json.Marshal(usage)
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetSystemPrompt(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.GetSystemPrompt == nil {
		result, _ := json.Marshal(map[string]any{"prompt": ""})
		return &CallResultPayload{Result: result}, nil
	}
	prompt := actions.GetSystemPrompt()
	result, _ := json.Marshal(map[string]any{"prompt": prompt})
	return &CallResultPayload{Result: result}, nil
}

// handleGetSystemPromptOptions returns the base system-prompt inputs as
// the BuildSystemPromptOptions wire shape (same keys as before_agent_start
// event.systemPromptOptions). Defaults to an empty object when unwired.
// upstream: runner.ts:653 (getSystemPromptOptions)
func (b *UIBridge) handleGetSystemPromptOptions(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.GetSystemPromptOptions == nil {
		result, _ := json.Marshal(extension.BuildSystemPromptOptions{})
		return &CallResultPayload{Result: result}, nil
	}
	result, _ := json.Marshal(actions.GetSystemPromptOptions())
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetModelInfo(actions *HostCallbacks) (*CallResultPayload, error) {
	if actions == nil || actions.GetModelInfo == nil {
		result, _ := json.Marshal(map[string]any{})
		return &CallResultPayload{Result: result}, nil
	}
	info := actions.GetModelInfo()
	if info == nil {
		result, _ := json.Marshal(map[string]any{})
		return &CallResultPayload{Result: result}, nil
	}
	return &CallResultPayload{Result: info}, nil
}

func (b *UIBridge) handleGetModel(actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var request struct {
		Provider string `json:"provider"`
		ModelID  string `json:"modelId"`
	}
	if err := json.Unmarshal(args, &request); err != nil {
		return nil, fmt.Errorf("parse getModel args: %w", err)
	}
	// An unbound lookup is a failure, not "no such model": Pi's registry always answers find, and undefined means the model is absent.
	if actions == nil || actions.GetModel == nil {
		return nil, errors.New("model lookup is not bound")
	}
	result := actions.GetModel(request.Provider, request.ModelID)
	if result == nil {
		result = json.RawMessage("null")
	}
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetModelAuth(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Provider string `json:"provider"`
		ModelID  string `json:"modelId"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse getModelAuth args: %w", err)
	}
	if actions == nil || actions.GetModelAuth == nil {
		extension.CallInitiated(ctx)
		result, _ := json.Marshal(map[string]any{"ok": false, "error": "model auth not available"})
		return &CallResultPayload{Result: result}, nil
	}
	result, _ := json.Marshal(actions.GetModelAuth(ctx, p.Provider, p.ModelID))
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetModelRegistryState() (*CallResultPayload, error) {
	result, err := json.Marshal(b.ModelRegistryState())
	if err != nil {
		return nil, err
	}
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleGetProviderAuth(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse getProviderAuth args: %w", err)
	}
	extension.CallInitiated(ctx)
	if actions == nil || actions.GetProviderAuth == nil {
		return &CallResultPayload{Result: json.RawMessage("null")}, nil
	}
	auth, err := actions.GetProviderAuth(ctx, p.Provider)
	if err != nil {
		return nil, err
	}
	result, err := json.Marshal(auth)
	if err != nil {
		return nil, err
	}
	return &CallResultPayload{Result: result}, nil
}

// handleGetAvailableOfType answers ctx.modelRegistry.getAvailableOfType (model-registry.ts:135-143). A host without a Session has no available model of any type.
func (b *UIBridge) handleGetAvailableOfType(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Type     string `json:"type"`
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse getAvailableOfType args: %w", err)
	}
	extension.CallInitiated(ctx)
	var models []json.RawMessage
	if actions != nil && actions.GetAvailableOfType != nil {
		var err error
		if models, err = actions.GetAvailableOfType(ctx, p.Type, p.Provider); err != nil {
			return nil, err
		}
	}
	// The model objects are joined as they are, so no member is escaped again.
	result := []byte{'['}
	for i, model := range models {
		if i > 0 {
			result = append(result, ',')
		}
		result = append(result, model...)
	}
	result = append(result, ']')
	return &CallResultPayload{Result: result}, nil
}

// handleClassify answers ctx.modelRegistry.classify (model-registry.ts:170-177). The context and the result cross as raw JSON so the order of questions and answers is the caller's and the service's. A classification never fails the call: a host that cannot classify answers with an error result naming the model, as classifierErrorResult does.
func (b *UIBridge) handleClassify(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Model   map[string]any  `json:"model"`
		Context json.RawMessage `json:"context"`
		Options map[string]any  `json:"options"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse classify args: %w", err)
	}
	extension.CallInitiated(ctx)
	if actions == nil || actions.Classify == nil {
		api, _ := p.Model["api"].(string)
		provider, _ := p.Model["provider"].(string)
		id, _ := p.Model["id"].(string)
		result, err := json.Marshal(ai.ClassifierErrorResult(&ai.ClassifierModel{ID: id, API: ai.ClassifierAPI(api), Provider: provider}, errors.New("classification is not available"), false))
		return &CallResultPayload{Result: result}, err
	}
	result, err := actions.Classify(ctx, p.Model, p.Context, p.Options)
	if err != nil {
		return nil, err
	}
	return &CallResultPayload{Result: result}, nil
}

// handleGenerateImages answers ctx.modelRegistry.generateImages (model-registry.ts:181-188). The context and the result cross as raw JSON. Image generation never fails the call: a host that cannot generate images answers with an error result naming the model, as imageErrorResult does.
func (b *UIBridge) handleGenerateImages(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Model   map[string]any  `json:"model"`
		Context json.RawMessage `json:"context"`
		Options map[string]any  `json:"options"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse generateImages args: %w", err)
	}
	extension.CallInitiated(ctx)
	if actions == nil || actions.GenerateImages == nil {
		api, _ := p.Model["api"].(string)
		provider, _ := p.Model["provider"].(string)
		id, _ := p.Model["id"].(string)
		result, err := json.Marshal(ai.ImageErrorResult(&ai.ImageModel{ID: id, API: ai.ImageAPI(api), Provider: provider}, errors.New("image generation is not available"), false))
		return &CallResultPayload{Result: result}, err
	}
	result, err := actions.GenerateImages(ctx, p.Model, p.Context, p.Options)
	if err != nil {
		return nil, err
	}
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleRefreshModelRegistry(ctx context.Context, actions *HostCallbacks, extName string, owner *Conn, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		AllowNetwork *bool    `json:"allowNetwork"`
		Providers    []string `json:"providers"`
		Force        *bool    `json:"force"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &p); err != nil {
			return nil, fmt.Errorf("parse refreshModelRegistry args: %w", err)
		}
	}
	extension.CallInitiated(ctx)
	refreshed := map[string]any{"aborted": false, "errors": map[string]string{}}
	if actions != nil && actions.RefreshModelRegistry != nil {
		var err error
		if refreshed, err = actions.RefreshModelRegistry(ctx, p.AllowNetwork, p.Providers, p.Force); err != nil {
			return nil, err
		}
	}
	// The caller's synchronous reads after `await refresh()` see the
	// refreshed registry, so the result carries the state it applies.
	refreshed["state"] = b.ModelRegistryState()
	// The replica applies that state in place of its last catalog frame, and the host cannot tell where among the frames: from here on it is sent
	// every publication (Conn.modelCatalogAlways).
	if owner == nil {
		b.mu.RLock()
		owner = b.extConns[extName]
		b.mu.RUnlock()
	}
	if owner != nil {
		owner.modelCatalogMu.Lock()
		owner.modelCatalogAlways = true
		owner.modelCatalogMu.Unlock()
	}
	result, err := json.Marshal(refreshed)
	if err != nil {
		return nil, err
	}
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleSessionRead(actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Method string          `json:"method"`
		Args   json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse sessionRead args: %w", err)
	}
	// An unbound read is a failure, not an empty session: Pi's ReadonlySessionManager always exists, and a null here would be believed as "no entry" or as a list-typed read with nothing in it.
	if actions == nil || actions.SessionRead == nil {
		return nil, errors.New("session reads are not bound")
	}
	value, err := actions.SessionRead(p.Method, p.Args)
	if err != nil {
		return nil, err
	}
	result, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &CallResultPayload{Result: result}, nil
}

func (b *UIBridge) handleComplete(ctx context.Context, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Model   map[string]any  `json:"model"`
		Request json.RawMessage `json:"request"`
		Auth    map[string]any  `json:"auth"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse complete args: %w", err)
	}
	var request map[string]any
	if len(p.Request) > 0 {
		if err := json.Unmarshal(p.Request, &request); err != nil {
			return nil, fmt.Errorf("parse complete args: %w", err)
		}
		var fields struct {
			RequestMetadata json.RawMessage `json:"requestMetadata"`
			SamplingParams  json.RawMessage `json:"samplingParams"`
			ToolChoice      json.RawMessage `json:"toolChoice"`
		}
		if json.Unmarshal(p.Request, &fields) == nil {
			orderRequestMetadata(request, fields.RequestMetadata)
			orderSamplingParams(request, fields.SamplingParams)
			keepToolChoiceText(request, fields.ToolChoice)
		}
	}
	if actions == nil || actions.Complete == nil {
		extension.CallInitiated(ctx)
		result, _ := json.Marshal(map[string]any{"stopReason": "error", "content": []any{}, "error": "complete not available"})
		return &CallResultPayload{Result: result}, nil
	}
	res, err := actions.Complete(ctx, p.Model, request, p.Auth)
	if err != nil {
		return nil, err
	}
	result, _ := json.Marshal(res)
	return &CallResultPayload{Result: result}, nil
}

// orderRequestMetadata replaces a requestMetadata object with its *orderedjson.Object, so the provider keeps the extension's key order
// (Bedrock writes requestMetadata in the object's order).
func orderRequestMetadata(request map[string]any, raw json.RawMessage) {
	if request == nil || len(raw) == 0 {
		return
	}
	if object, err := orderedjson.Parse(raw); err == nil {
		request["requestMetadata"] = object
	}
}

// orderSamplingParams replaces a samplingParams object whose members are not in sorted order with its *orderedjson.Object, so the provider
// sends them in the extension's order (Pi assigns the caller's object to the request: openai-completions.ts:994-997). A sorted object stays
// the decoded map, which is written sorted.
func orderSamplingParams(request map[string]any, raw json.RawMessage) {
	if request == nil || !orderedjson.IsObject(raw) {
		return
	}
	if object, err := orderedjson.Parse(raw); err == nil && !slices.IsSorted(object.Keys()) {
		request["samplingParams"] = object
	}
}

// keepToolChoiceText replaces a toolChoice object with the JSON text the extension sent. Pi hands the caller's object to the provider, which
// writes its members in the caller's order (anthropic-messages.ts:1587-1593), and a Go map has no order. A name or null stays as decoded.
func keepToolChoiceText(request map[string]any, raw json.RawMessage) {
	if request != nil && orderedjson.IsObject(raw) {
		request["toolChoice"] = raw
	}
}

func decodeModelStreamRequest(raw json.RawMessage) (map[string]any, error) {
	var request map[string]any
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	orderRequestMetadata(request, fields["requestMetadata"])
	orderSamplingParams(request, fields["samplingParams"])
	keepToolChoiceText(request, fields["toolChoice"])
	var rawMessages []json.RawMessage
	if messages, exists := fields["messages"]; exists {
		if err := json.Unmarshal(messages, &rawMessages); err != nil {
			return nil, fmt.Errorf("messages: %w", err)
		}
	}
	messages, _ := request["messages"].([]any)
	for index, rawMessage := range rawMessages {
		if index >= len(messages) {
			break
		}
		var messageFields map[string]json.RawMessage
		if err := json.Unmarshal(rawMessage, &messageFields); err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", index, err)
		}
		var role string
		if err := json.Unmarshal(messageFields["role"], &role); err != nil || role != "system" {
			continue
		}
		rawSections, exists := messageFields["sections"]
		if !exists {
			continue
		}
		var sections ai.OrderedSections
		if err := json.Unmarshal(rawSections, &sections); err != nil {
			return nil, fmt.Errorf("messages[%d].sections: %w", index, err)
		}
		message, ok := messages[index].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("messages[%d] must be an object", index)
		}
		message["sections"] = sections
	}
	return request, nil
}

func (b *UIBridge) handleModelStream(ctx context.Context, owner *Conn, actions *HostCallbacks, args json.RawMessage) (*CallResultPayload, error) {
	var request ModelStreamCall
	if err := json.Unmarshal(args, &request); err != nil {
		return nil, fmt.Errorf("parse modelStream args: %w", err)
	}
	if request.StreamID == "" {
		return nil, errors.New("modelStream requires streamId")
	}
	if owner == nil {
		return nil, errors.New("modelStream requires a live extension connection")
	}
	var streamModel func(context.Context, map[string]any, map[string]any) (*ai.AssistantMessageEventStream, error)
	switch {
	case request.Runtime != "":
		streamer, err := graphStreamerOf(ctx, request.Runtime)
		if err != nil {
			return nil, err
		}
		streamModel = streamer.StreamModel
	case actions == nil || actions.StreamModel == nil:
		return nil, errors.New("model streaming is not available")
	default:
		streamModel = actions.StreamModel
	}
	decodedRequest, err := decodeModelStreamRequest(request.Request)
	if err != nil {
		return nil, fmt.Errorf("parse modelStream request: %w", err)
	}
	// Cancellation reaches the provider request only; delivery below keeps the
	// call's context so the provider's terminal aborted event still arrives.
	providerCtx, cancel := context.WithCancel(extension.WithProviderStreamSimple(ctx, request.Simple))
	defer cancel()
	providerCtx = extension.WithModelStreamRequest(providerCtx, modelStreamCallbacks(providerCtx, owner, request))
	key := modelStreamKey{owner: owner, streamID: request.StreamID}
	b.modelStreamMu.Lock()
	b.modelStreams[key] = cancel
	b.modelStreamMu.Unlock()
	defer func() {
		b.modelStreamMu.Lock()
		delete(b.modelStreams, key)
		b.modelStreamMu.Unlock()
	}()
	// The extension's `streamSimple(...)` and `for await` run in one synchronous prefix in Pi, before any response I/O can complete, so the start event carries the pending, empty partial the provider built. A goroutine that attached after the stream was created could run after the provider had published the whole response and forward a start event holding the finished message. The creation and the iteration run in one stream continuation, as the Agent does (agent/agent_loop.go requestStream).
	streamCtx := ai.WithStreamContinuations(providerCtx)
	var stream *ai.AssistantMessageEventStream
	if err := ai.RunStreamContinuation(streamCtx, func(observation *ai.StreamObservation) error {
		var err error
		if stream, err = streamModel(streamCtx, request.Model, decodedRequest); err != nil {
			return err
		}
		// Stream creation is the synchronous prefix. Event delivery and final
		// result collection complete independently of later calls in the lane.
		extension.CallInitiated(ctx)
		eventsCtx := observation.Context(ctx)
		streamattachhook.Attach(eventsCtx, stream)
		for event := range stream.Events(eventsCtx) {
			notifyArgs, err := json.Marshal(map[string]any{"streamId": request.StreamID, "event": event})
			if err != nil {
				return fmt.Errorf("marshal model stream event: %w", err)
			}
			if err := owner.sendAndWait(ctx, &Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: "model_stream_event", Args: notifyArgs}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	result, err := json.Marshal(stream.Result())
	if err != nil {
		return nil, fmt.Errorf("marshal model stream result: %w", err)
	}
	return &CallResultPayload{Result: result}, nil
}

type modelStreamKey struct {
	owner    *Conn
	streamID string
}

// handleCancelModelStream cancels the caller's in-flight modelStream call, as
// an aborted upstream options.signal cancels the provider request. The stream
// then ends the way the provider ends a cancelled request. An unknown or
// finished stream is a no-op.
func (b *UIBridge) handleCancelModelStream(owner *Conn, args json.RawMessage) (*CallResultPayload, error) {
	var request struct {
		StreamID string `json:"streamId"`
	}
	if err := json.Unmarshal(args, &request); err != nil {
		return nil, fmt.Errorf("parse cancelModelStream args: %w", err)
	}
	b.modelStreamMu.Lock()
	cancel := b.modelStreams[modelStreamKey{owner: owner, streamID: request.StreamID}]
	b.modelStreamMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return &CallResultPayload{}, nil
}

// ═══════════════════════════════════════════════════════════════════════════════
// Widget management
// ═══════════════════════════════════════════════════════════════════════════════

func (b *UIBridge) handleSetWidget(extName string, owner *Conn, args json.RawMessage) (*CallResultPayload, error) {
	var p struct {
		Key     string                            `json:"key"`
		Lines   []string                          `json:"lines"` // legacy/current fast path
		Content []string                          `json:"content"`
		Width   int                               `json:"width"`
		Options *extension.ExtensionWidgetOptions `json:"options"`
		View    json.RawMessage                   `json:"view"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, fmt.Errorf("parse setWidget args: %w", err)
	}
	lines := p.Lines
	if lines == nil {
		lines = p.Content
	}
	b.mu.RLock()
	request := b.widgetRequestFunc
	b.mu.RUnlock()
	if request != nil {
		// A width marks a frame a component rendered, and a view is a native SDK's
		// component widget: Pi's non-interactive modes forward neither (rpc-mode.ts
		// setWidget sends undefined and string arrays only). A clear and a string list
		// still reach them.
		if p.Width == 0 && (lines != nil || !hasView(p.View)) || lines == nil && !hasView(p.View) {
			request(extName, p.Key, lines, p.Options)
		}
		return &CallResultPayload{}, nil
	}
	if hasView(p.View) {
		placement := "aboveEditor"
		if p.Options != nil && p.Options.Placement == extension.WidgetPlacementBelowEditor {
			placement = "belowEditor"
		}
		b.updateWidgetView(extName, owner, p.Key, p.View, lines, p.Width, placement)
		return &CallResultPayload{}, nil
	}
	if lines == nil {
		// Clear the widget under the key, whichever extension set it (Pi's setExtensionWidget with undefined content).
		key := p.Key
		b.mu.Lock()
		proxy, ok := b.widgets[key]
		delete(b.widgets, key)
		delete(b.widgetOwners, key)
		b.mu.Unlock()
		// Clear outside b.mu: it requests a render through b.Invalidate.
		if ok {
			proxy.Clear()
			b.notifyWidgetSync()
		} else {
			b.mu.RLock()
			clearHost := b.widgetClearFunc
			b.mu.RUnlock()
			if clearHost != nil {
				clearHost(key)
			}
		}
	} else {
		// A list with no width is a string[] widget: content the host lays out
		// at its own width, as Pi's setExtensionWidget does. A list with a width
		// is a frame a Node component rendered at that width.
		placement := string(extension.WidgetPlacementAboveEditor)
		if p.Options != nil && p.Options.Placement == extension.WidgetPlacementBelowEditor {
			placement = string(extension.WidgetPlacementBelowEditor)
		}
		b.updateWidget(extName, owner, p.Key, lines, p.Width, placement)
	}

	return &CallResultPayload{}, nil
}

// handleWatchSessionLog enrolls the calling extension in session-log
// replication and returns the backlog it has not seen. An extension is
// enrolled by its first read of the log, so one that never reads it never pays
// for a copy.
func (b *UIBridge) handleWatchSessionLog(extName string, args json.RawMessage) (*CallResultPayload, error) {
	b.mu.RLock()
	watch := b.WatchSessionLog
	b.mu.RUnlock()
	var request struct {
		Cursor   int  `json:"cursor"`
		Complete bool `json:"complete"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &request); err != nil {
			return nil, fmt.Errorf("parse watchSessionLog args: %w", err)
		}
	}
	var entries []json.RawMessage
	next := request.Cursor
	more := false
	leafID := ""
	if watch != nil {
		entries, next, more, leafID = watch(extName, request.Cursor, request.Complete)
	}
	result, err := json.Marshal(map[string]any{"entries": entries, "entryCount": next, "hasMore": more, "leafId": leafID})
	if err != nil {
		return nil, fmt.Errorf("marshal session log: %w", err)
	}
	return &CallResultPayload{Result: result}, nil
}

// modelWire is the active model's object for a state push, built once for a model when the host names the model's identity and it has not changed since the last push.
func (b *UIBridge) modelWire(actions *HostCallbacks) any {
	if actions.GetModelKey == nil {
		if info := actions.GetModelInfo(); info != nil {
			return info
		}
		return json.RawMessage("null")
	}
	key := actions.GetModelKey()
	b.mu.Lock()
	if b.modelCache.valid && b.modelCache.key == key {
		encoded := b.modelCache.encoded
		b.mu.Unlock()
		return encoded
	}
	b.mu.Unlock()
	encoded := actions.GetModelInfo()
	if encoded == nil {
		encoded = json.RawMessage("null")
	}
	// The Session can switch models between the two reads; an encoding is kept only for a key that held across them.
	if actions.GetModelKey() != key {
		return encoded
	}
	b.mu.Lock()
	b.modelCache.key, b.modelCache.encoded, b.modelCache.valid = key, encoded, true
	b.mu.Unlock()
	return encoded
}

// commandsWire is the encoded command catalog for a state push: built once per version the host reports, or on every push when it reports none.
func (b *UIBridge) commandsWire(actions *HostCallbacks) (json.RawMessage, bool) {
	if actions.GetCommandsVersion == nil {
		//portlint:allow nilslicenull the runtime's applyState reads null commands as [] (runtime-node/runtime.mjs:2934), so getCommands still returns [] as Pi's does (agent-session.ts:3386-3408)
		encoded, err := json.Marshal(actions.GetCommands())
		return encoded, err == nil
	}
	version := actions.GetCommandsVersion()
	b.mu.Lock()
	if version != 0 && b.commandsCache.version == version {
		encoded := b.commandsCache.encoded
		b.mu.Unlock()
		return encoded, true
	}
	b.mu.Unlock()
	//portlint:allow nilslicenull the runtime's applyState reads null commands as [] (runtime-node/runtime.mjs:2934), so getCommands still returns [] as Pi's does (agent-session.ts:3386-3408)
	encoded, err := json.Marshal(actions.GetCommands())
	if err != nil {
		return nil, false
	}
	b.mu.Lock()
	b.commandsCache.version, b.commandsCache.encoded = version, encoded
	b.mu.Unlock()
	return encoded, true
}
