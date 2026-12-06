package codingagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/MichaelKinsy/PiG/internal/lazyregexp"

	"golang.org/x/term"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
	"github.com/MichaelKinsy/PiG/coding/extension/host/subprocess"
	"github.com/MichaelKinsy/PiG/extensions/sdk/frontend"
	"github.com/MichaelKinsy/PiG/internal/codingagent/prompts"
	"github.com/MichaelKinsy/PiG/internal/codingagent/tools"
	"github.com/MichaelKinsy/PiG/internal/installchange"
	"github.com/MichaelKinsy/PiG/internal/viewendpoint"
	"github.com/MichaelKinsy/PiG/tui"
)

// SubprocessUIBridge is the interface satisfied by *subprocess.UIBridge
// for wiring subprocess extension UI after TUI creation.
//
// pig-specific: no upstream equivalent.
type SubprocessUIBridge interface {
	SetInvalidate(fn func())
	SetNotifyFunc(fn func(message, level string))
	SetUIContext(ctx extension.UIContext)
	// SetUIPromptScope binds the runner that reports subprocess ui_prompt_start
	// and ui_prompt_end events.
	SetUIPromptScope(scope subprocess.UIPromptScope)
	// SetHostAction sets a named host callback. Known keys:
	// "getFlag", "getActiveTools", "getAllTools", "getCommands", "getThinkingLevel",
	// "setThinkingLevel", "getContextUsage", "getSystemPrompt", "isIdle",
	// "abort", "hasPendingMessages", "shutdown", "waitForIdle", "reload",
	// "sendUserMessage", "getSessionName", "setSessionName", "setLabel".
	SetHostAction(key string, fn any)
	PublishModelCatalog()
	// SetWidgetSyncFunc sets a callback invoked whenever an extension sets
	// or clears a widget. The callback receives all current widget proxies
	// as *subprocess.PushProxy values keyed by the widget key: one namespace
	// for every extension, the host-process ones included (Pi's setExtensionWidget).
	SetWidgetSyncFunc(fn func(widgets map[string]*subprocess.PushProxy))
	// SetWidgetClearFunc sets a callback for an extension process clearing a widget key it does not hold, so the host-process widget
	// under that key goes.
	SetWidgetClearFunc(fn func(key string))
	// RemoveWidget drops the extension processes' widget under key, which a host-process extension replaced.
	RemoveWidget(key string)
	// ResetExtensionUI drops what the extension processes put on screen that Pi's resetExtensionUI resets, when a /reload begins and
	// before a Session replacement.
	ResetExtensionUI()
	// SetFrontend tells extensions whether a frontend session draws
	// (StatePayload.frontend, D107).
	SetFrontend(on bool)
}

// SubprocessHost is the interface for managing subprocess extension lifecycle
// during reload. Satisfied by *subprocess.Host.
//
// pig-specific: no upstream equivalent.
type SubprocessHost interface {
	Reload(ctx context.Context) ([]extension.Extension, error)
	ExtensionCount() int
	LastReloadReport() *subprocess.ReloadReport
	LoadErrors() []string
	SetWidthFunc(fn func() int)
	SetHeightFunc(fn func() int)
	NotifyWidth(width int)
	NotifyHeight(height int)
	SetCrashHandler(fn func(name string, delay time.Duration, disabled bool, reason string))
	IsShuttingDown() bool
}

// extensionDialog is one entry of the editor-slot dialog stack (interactive-mode.ts extensionDialogs). The owner loop
// pushes and removes entries; the last one is shown and focused.
type extensionDialog struct {
	component tui.Component
	// handle receives the keys of a select, confirm, input or editor dialog. It is nil for a custom component, which
	// takes its keys through terminal focus.
	handle func(data string)
	// dispose stops the dialog's countdown or disposes the custom component (nil for none), as Pi calls the component's
	// dispose when it resets the extension UI.
	dispose func()
	// blocked is what the program reports while the entry is shown; nil reports none.
	blocked *BlockedStatus
}

type expandableCustomMessageComponent interface {
	tui.Component
	SetExpanded(bool)
}

// pendingToolArg is the identity of the streaming tool call at one content index; its arguments are read from each message_update.
type pendingToolArg struct {
	id   string
	name string
}

type compactionQueueMode string

const (
	compactionQueueSteer    compactionQueueMode = "steer"
	compactionQueueFollowUp compactionQueueMode = "followUp"
)

type compactionQueuedMessage struct {
	text   string
	images []ai.ImageContent
	mode   compactionQueueMode
}

// InteractiveMode runs the full interactive TUI session.
type InteractiveMode struct {
	// toolCards are the tool cards by tool name and call, which a later tool renderer resolution draws again (D89).
	// toolCardRecords counts them; recordToolCard sweeps collected cards when it passes toolCardSweepAt.
	toolCards       map[string]map[string]toolCardRecord
	toolCardRecords int
	toolCardSweepAt int
	opts            InteractiveModeOptions
	// runtimeHost is the constructor's runtime host; nil when the mode replaces its Session in place.
	runtimeHost InteractiveRuntime
	tuiInst     tui.TUI
	// programStatus reports working, blocked, done and error states to terminals that support OSC 7501 (interactive-mode.ts:551).
	programStatus *ProgramStatusReporter
	// programResume reports how to resume the session to terminals that support OSC 7577 (interactive-mode.ts programResume). Nil without a token.
	programResume *ProgramResumeReporter
	newRunner     *inproc.Runner
	// detachModelRegistry detaches the model operations wired to the current build's bridge.
	detachModelRegistry func()
	// runEnded records that Stop finished and the owner loop no longer runs, and releases a post that waits for the loop to take it (see postToMain).
	runEnded loopLife
	// isInitialized is upstream's isInitialized: Init completed and Stop has not run since.
	isInitialized bool
	// teardowns are the releases Stop runs, last registered first; stopMu guards them.
	stopMu    sync.Mutex
	teardowns []func() error
	// thinkingTail closes when the latest thinking-level request has run; the next request waits for it.
	thinkingTail chan struct{}
	// exitOutputOverride is the fullscreenExitOutput argument of the Stop that is running.
	exitOutputOverride *FullscreenExitOutput
	extCtx             *ExtensionContext // shared state for slash commands
	agent              *agent.Agent
	// extensionAgent is the agent the extension host reads from its own goroutines; setAgent publishes it with agent. stopRunSignalReports ends the report of its runs to the host and belongs to the main loop.
	extensionAgent       atomic.Pointer[agent.Agent]
	stopRunSignalReports func()
	// The live session is owned by the SessionHandle (coding.Session.inner) and
	// is the single source of truth. Read it via m.currentSession() so display
	// (/session, /tree, /compact) and persistence (the agent's OnMessagePersist
	// hook, which also reads coding.Session.inner) can never diverge across a
	// /new, /clone, or /resume swap: a swap goes through SessionHandle.ReplaceInner
	// and is visible everywhere at once.
	// resourceSourceInfo annotates loaded prompts/skills/extensions/themes
	// with their package/top-level origin. Populated via the callback in
	// InteractiveModeOptions and refreshed on /reload.
	resourceSourceInfo map[string]ResourceSourceInfo

	// UI components
	chatContainer *tui.Container
	extHeader     *specialLinesComponent
	extFooter     *specialLinesComponent
	// extHeaderComponent and extFooterComponent are the components the extension's factories built, disposed when the surface is replaced
	// or restored (interactive-mode.ts customHeader, customFooter). extComponentMu guards them.
	extHeaderComponent, extFooterComponent extension.DisposableComponent
	extComponentMu                         sync.Mutex
	// editorFactory is the factory of the installed extension editor, nil with the default editor (interactive-mode.ts editorComponentFactory); extComponentMu guards it.
	editorFactory   extension.EditorFactory
	widgetContainer *tui.Container
	// widgetMu guards the widget state below: the extension processes' widgets (bridgeWidgets) and the host-process ones (inprocessWidgets).
	widgetMu      sync.Mutex
	bridgeWidgets map[string]*subprocess.PushProxy
	// viewMounts is the plugin mounts the terminal view client draws (D614), in mount order; widgetMu guards it. It is empty unless a Piglet selected the client and an extension mounted a view.
	viewMounts []*viewMount
	// viewTabRow is the tab row the view client draws above the panel mounts, nil while it draws none; widgetMu guards it.
	viewTabRow *viewTabs
	// viewWaitRow is the row that stands for the dialogs while none holds the keyboard, nil while the view client draws
	// none; widgetMu guards it.
	viewWaitRow *viewWaiting
	// viewClient is the terminal's attachment to the bound build's view registry, nil unless a Piglet selected it.
	viewClient atomic.Pointer[viewClient]
	// viewEndpoint is the socket that serves the bound build's view registry to clients outside the process, nil unless a Piglet selected it.
	viewEndpoint     atomic.Pointer[viewendpoint.Endpoint]
	inprocessWidgets []inprocessWidget
	// widgetSeq counts widget sets across both hosts; bridgeWidgetSeqs is the sequence each extension-process widget got when it was set, by its
	// bridge insertion order, so the layout interleaves the hosts in the order Pi's one Map per side keeps.
	widgetSeq            uint64
	bridgeWidgetSeqs     map[*subprocess.PushProxy]bridgeWidgetSeq
	widgetContainerBelow *tui.Container
	// queueCopyTip is the one-time line under the editor after Up recalled history while a message was queued (D228), nil when not shown; widgetMu guards it. queueCopyTipShown is set once it was shown in this process run and only the input loop touches it.
	queueCopyTip      tui.Component
	queueCopyTipShown bool
	editor            *tui.Editor
	// customEditor is Pi's CustomEditor over editor, with the app handlers bound; inputCtx and inputErr carry the key being handled to those handlers.
	customEditor        *CustomEditor
	inputCtx            context.Context
	inputErr            error
	editorSnapshotOwner *tui.Editor
	editorSnapshot      atomic.Pointer[string]
	statusLine          *FooterComponent

	// loadedResourcesContainer holds the loaded-resources listing between the
	// header and the transcript, so clearing the transcript keeps it.
	loadedResourcesContainer *tui.Container
	// loadedResourceSections are the listing's sections, which Ctrl+O
	// expands and collapses with tool output. Owned by the UI loop.
	loadedResourceSections []*expandableText

	// State
	isIdle bool
	// turnActive is true from the synchronous commit of a turn in runPromptTurn
	// until that turn's goroutine returns. Unlike isIdle (reset via a queued
	// runOnMain, so it can read stale-false right after a turn ends) and unlike
	// Agent.IsStreaming() (false during the pre-stream window: goroutine
	// dispatch, before_agent_start hook, pre-prompt auto-compaction), it marks
	// exactly the interval in which a run goroutine exists to drain the steering
	// queue. hasActiveAgentTurn uses it so a submit in the pre-stream window
	// steers instead of starting a second concurrent turn. Mirrors upstream
	// _isAgentRunActive (agent-session.ts:874). Set on the main loop, cleared on
	// the turn goroutine; read from both, hence atomic.
	turnActive atomic.Bool
	// queueMu serializes the decision to queue input into the active run
	// (turnActive set) against settleTurn clearing turnActive, so input is
	// never queued into a run that has already made its last queue check.
	queueMu sync.Mutex
	// runGen counts runs started on the owner loop; a run's queued UI
	// cleanup applies only while it is still the latest run. Owner loop only.
	runGen uint64
	// turnSettled is closed when the active run settles; waitForIdle waits
	// on it. Guarded by queueMu; nil while no run is active.
	turnSettled chan struct{}
	// turnEnded is closed when the goroutine of the run that turnSettled belongs to has returned, which is after the run's agent_settled handlers. The quit by keys joins it only for a run still active when the quit begins (settleRunAtQuit); a quit in the settle tail does not. Guarded by queueMu.
	turnEnded chan struct{}
	// promptCommand is closed when the extension command the prompt loop submitted returns: Pi's run() awaits `session.prompt(text)`, and prompt()
	// awaits an extension command's handler, so the loop takes no further prompt until then. Guarded by queueMu; nil until the loop submits a command.
	promptCommand <-chan struct{}
	// startedCommand is closed when the extension command that startExtensionCommand started last returns; the caller that awaits the command takes it
	// (takeStartedCommand). Guarded by queueMu.
	startedCommand chan struct{}

	// agent_settled handlers finish as one awaited dispatch before an action
	// they start may begin another run. The mutex covers subprocess host-call
	// goroutines racing the settlement goroutine.
	settledMu              sync.Mutex
	emittingAgentSettled   bool
	deferredSettledActions []func()

	// ownerGoroutine is the id of the goroutine running the input loop, or 0 when no loop runs. See onOwnerLoop.
	ownerGoroutine atomic.Uint64
	// ownerOverflow holds, in order, the tasks the owner loop posted to its own full uiTaskCh; one background forwarder hands them to the loop. ownerOverflowActive is set while it is non-empty. See postFromOwner.
	ownerOverflowMu     sync.Mutex
	ownerOverflow       []ownerPost
	ownerOverflowActive atomic.Bool
	// ownerForwarder joins the overflow forwarder alone, so a caller can wait for ownerOverflowActive to clear without waiting on the session's long-lived background tasks.
	ownerForwarder sync.WaitGroup
	// shutdownRequested records an extension's ctx.shutdown() while a run streams; agent_settled then ends the session (interactive-mode.ts shutdownRequested).
	shutdownRequested atomic.Bool
	// entriesRenderedByBoundaryCompaction holds the ids of entries after a boundary compaction that its rebuild of the transcript already drew.
	entriesRenderedByBoundaryCompaction map[string]struct{}
	// exitingTui marks the renderer stops of the process exit (stopInteractiveTui), which write terminal.stop()'s mode resets; a renderer swap does not.
	exitingTui   bool
	requestExit  atomic.Bool // /quit / /exit sets this; input loop notices and returns. Atomic: extension shutdown may set it off the owner loop.
	fatalRuntime atomic.Bool // fatal session replacement errors exit 1 after the input loop restores the terminal.

	// suspended is true while the session is parked by SIGTSTP. SIGINT is
	// ignored then, mirroring upstream's ignoreSigint listener.
	suspended atomic.Bool

	// Shutdown paths share an emission guard and join in-flight cleanup before owner-loop terminal teardown.
	signalShutdownDone atomic.Bool
	shutdownMu         sync.Mutex
	// quitEntered closes when the owner loop enters finishInteractiveShutdown, before it takes shutdownMu: from then on it serves no posted task while it waits for that lock, which a signal's dispose may hold while it waits for the loop (resetExtensionUIForReplacement).
	quitEntered          chan struct{}
	quitEnteredOnce      sync.Once
	quitEnteredCloseOnce sync.Once
	// servingOwnerLoop is true while serveOwnerLoopUntil temporarily drains uiTaskCh after markQuitEntered (e.g. settleRunAtQuit).
	servingOwnerLoop atomic.Bool
	// signalDisposing is set while a signal's shutdown emits and disposes; the hook's wait for the owner loop is then bounded.
	signalDisposing atomic.Bool
	// reloadIssues collects extension/tool reload failures from the most recent
	// /reload so ReloadDiagnostics can surface them in-session as "Extension
	// issues" instead of dropping them to a TUI-clobbered stderr. Reset at the
	// start of each Reload. Written and read on the main loop.
	reloadIssues []string
	// autoTrustOnReloadCwd is upstream autoTrustOnReloadCwd: cleared once a decision is saved or found.
	autoTrustOnReloadCwd string
	// reloadSavedProjectTrust carries maybeSaveImplicitProjectTrustAfterReload's result to the /reload status.
	reloadSavedProjectTrust bool
	abortCtx                context.Context
	abortFn                 context.CancelFunc
	// runCtx is the root context passed to Run. Stored so goroutines that must
	// start a turn outside the input loop (e.g. flushing the compaction queue
	// from the agent-event handler) have a live parent context.
	runCtx context.Context
	// resumeStatus is the status the last /resume replacement earned, read once by the resume handler on the owner loop.
	resumeStatus     string
	backgroundCtx    context.Context
	backgroundCancel context.CancelFunc
	backgroundTasks  backgroundGroup
	arminComponents  []*ArminComponent
	markdownQueue    tui.MarkdownTransformQueue
	markdownBlocks   []tui.Disposable
	// markdownTheme is the theme markdownThemeWithSettings last built, valid while the code-block indent still equals markdownThemeIndent.
	markdownTheme       *tui.MarkdownTheme
	markdownThemeIndent string
	// markdownTransformerList is the list markdownTransformers last built, valid while the active theme and the extension runner still equal markdownTransformerTheme and markdownTransformerRunner. markdownTransformerMu guards the three: Markdown renders may run on more than one goroutine.
	markdownTransformerMu sync.Mutex
	// mermaidFoldScanned counts the bytes the Mermaid pre-check of this mode's transformers has read (containsFoldMermaid).
	mermaidFoldScanned        atomic.Int64
	markdownTransformerList   []extension.MarkdownTransformer
	markdownTransformerTheme  *tui.Theme
	markdownTransformerRunner *inproc.Runner
	clipboardCtx              context.Context
	clipboardReads            *sync.WaitGroup
	// openURL opens a URL in the default browser for OSC 8 hyperlink activation.
	// Injected so a test can supply a capturing opener; nil falls back to
	// openBrowser. Mirrors upstream passing openBrowser to the fullscreen renderer.
	openURL func(url string) error
	// copyClipboard writes user-requested text to the host clipboard.
	// Injected for deterministic tests; nil uses the platform helper.
	copyClipboard func(text string) error
	// rendererOut, when non-nil, is the fixed-size output the interactive renderer
	// writes to instead of the process terminal (both regular and fullscreen). It
	// lets a test drive the real render/input path: including a live tui-mode
	// switch: hermetically; production leaves it nil.
	rendererOut io.Writer
	// currentTuiCleanup tears down the currently-installed renderer's owner-scoped
	// background work (the fullscreen auto-scroll tick context). InteractiveMode
	// owns it across renderer swaps so teardown always runs the current cleanup,
	// not an initially captured closure.
	currentTuiCleanup func()
	// rendererMu guards m.tuiInst/m.altScreen across a live tui-mode switch. The
	// invalidation closures that resolve m.tuiInst dynamically can fire from
	// subprocess/extension goroutines; switchTuiMode holds the write lock across
	// stop+swap so no invalidation lands on a renderer after its preserve-screen
	// stop. Owner-loop reads before any switch are safe without it (goroutine
	// start happens-before), so only the dynamic invalidation paths take RLock.
	//
	// INVARIANT: this is a plain (non-reentrant) sync.RWMutex. No code reachable
	// while switchTuiMode holds the write lock: teardownCurrentTui,
	// createInteractiveTui, mountInteractiveTui, and the re-apply wiring: may call
	// renderNow, requestRender, invalidate, or TUIUIContext.withRenderer, because
	// those take RLock and would self-deadlock on the same goroutine. In
	// particular, do not push extension header/footer lines via
	// specialLinesComponent.SetLines under the write lock: its invalidate callback
	// is m.repaintSpecialLines. Paint under the write lock only via the raw m.tuiInst.Render()
	// call switchTuiMode makes at the end. TestSwitchTuiModeMountDoesNotReenterRendererLock
	// fails fast if a future edit violates this.
	rendererMu sync.RWMutex
	// mainScreenRenderState persists the regular renderer's captured render state
	// across switch calls so a fullscreen round trip restores scrollback position.
	// Mirrors upstream InteractiveMode.mainScreenRenderState.
	mainScreenRenderState *tui.TuiMainScreenRenderState
	// surface is the frontend renderer while a Piglet frontend draws this run;
	// m.tuiInst is the same object then. nil otherwise.
	surface *tui.TuiSurface
	// frontendTookInput reports that the session took the last sequence the
	// input loop dispatched. Owner loop only.
	frontendTookInput bool
	// frontendStartupWarning reports a frontend that failed to open.
	frontendStartupWarning string
	// frontendCloseErr is reported once cooked output returns.
	frontendCloseErr error
	// frontendMark is the mark the frontend surface last read. Owner loop
	// only.
	frontendMark frontendMarkCache
	// frontendInputRunning is set once the session is told the input loop
	// runs; the editor is sendable only from then on.
	frontendInputRunning bool
	// frontendActions runs the session's editor actions on the owner loop.
	frontendActions remoteEventQueue
	// frontendActs feeds the session's selector actions through the input
	// path as the keys they stand for.
	frontendActs                   frontendActFeed
	workingMessage                 *string // nil: the default label
	workingVisible                 bool
	statusContainer                *tui.Container // standalone fallback when the editor does not embed status
	pendingMessagesContainer       *tui.Container // queued steering/follow-up display (between chat and status)
	activeStatusIndicator          *tui.StatusIndicator
	activeWorkingIndicatorEmbedded bool
	workingIndicatorOptions        *extension.WorkingIndicatorOptions
	statusLastFrame                time.Time
	// pig divergence (D652): compactionStartedAt, compactionLabel, compactionHint and compactionShown* are the compaction line's state: the compaction's start and the label and hint around the elapsed time and streamed size, which the status tick rewrites when the seconds, the size or the room for the line changed.
	compactionStartedAt   time.Time
	compactionLabel       string
	compactionHint        string
	compactionShownSecs   int
	compactionShownTokens int
	compactionShownRoom   int
	spinnerIntervalCh     chan time.Duration
	// spinnerTickQueued is set while a spinner tick waits in uiTaskCh.
	spinnerTickQueued atomic.Bool
	// spinnerWakeCh resumes a parked spinner ticker; spinnerWakeGen counts
	// wakes so a park request posted before a wake is ignored.
	spinnerWakeCh  chan struct{}
	spinnerWakeGen atomic.Uint64
	// spinnerParkCh carries an idle tick's request to park the ticker.
	spinnerParkCh chan spinnerPark
	// idleCollectArmed is set at run end and by busy ticks; while it is set, an
	// idle park starts the idle heap collection's wait. The collection clears it.
	idleCollectArmed atomic.Bool
	// idleCollectPending is set while that wait runs; typed input restarts it.
	idleCollectPending atomic.Bool
	idleCollector      idleHeapCollector
	// switchHeapRelease is set while a heap release after a Session replacement or tree navigation is queued or running.
	switchHeapRelease atomic.Bool
	// switchHeapReleases counts the releases requested after a Session replacement or tree navigation, coalesced ones included.
	switchHeapReleases atomic.Int64

	branchSummaryCancel context.CancelFunc
	// frameHold is true while a tree navigation holds the frames its selection requested (holdFrames). Owner loop only.
	frameHold bool
	// eventRegionOpen is true between the Session's markers that open and close a task of Pi's event loop (eventRegionMarker), and eventRegion holds, in order, the events that arrived meanwhile: they are applied together when the task closes. eventRegionUpdate says which part of the message the message_update collected last reports (collectEvent), and is eventRegionNoUpdate whenever eventRegion is empty. Owner loop only.
	eventRegionOpen   bool
	eventRegion       []agent.AgentEvent
	eventRegionUpdate int
	// framePacingInstalled is whether the renderer has the adaptive frame pacing policy (installFramePacing); framePacingAllowed is the policy's gate, stored by the owner loop before each throttled frame (allowFramePacing) and loaded by the renderer.
	framePacingInstalled bool
	framePacingAllowed   atomic.Bool
	// extensionRendersTranscript is whether the transcript holds a tool card, a custom message or a custom entry drawn by an extension's renderer; the adaptive policy's gate is closed while it is (extensionRenderersMounted, transcriptEmptied). Owner loop only.
	extensionRendersTranscript bool

	// Bash-prefix execution state.
	// bashCancel cancels the currently-running `!cmd` (Esc routes
	// here when isBashRunning). pendingBashBlocks queue components
	// dispatched while the agent is mid-turn; they promote to chat
	// after the bash goroutine finishes.
	bashCancel          context.CancelFunc
	userBashTasks       map[*userBashTask]struct{}
	settlingUserBash    bool
	pendingBashBlocks   []*tui.BashExecutionComponent
	pendingBashBlocksMu sync.Mutex

	// Double-Esc opens /tree (mirrors upstream
	// interactive-mode.ts:2300-2316). Tracks the wall-clock time of
	// the last idle Esc so a second within 500ms fires the action.
	lastEscapeTime time.Time

	// Tracks the wall-clock time of the last Ctrl+C so a second within
	// 500ms exits, mirroring upstream handleCtrlC (interactive-mode.ts:3262):
	// first Ctrl+C clears the editor, a second within 500ms shuts down.
	lastSigintTime time.Time

	modelSelectionGeneration uint64 // owner-loop generation for pending post-login selection

	lastStatusSpacer *tui.NoticeSpacer
	lastStatusText   *tui.ThemedText
	// lastStatusMessage is the text lastStatusText renders (interactive-mode.ts lastStatusMessage).
	lastStatusMessage string

	// Countdown goroutine cancel function for auto-retry.
	// Called on AutoRetryEndEvent or when a new retry starts.
	retryCountdownStop func()

	// retryEscapeHandler is set while Escape cancels the automatic-retry delay (interactive-mode.ts retryEscapeHandler): auto_retry_start sets it,
	// agent_start and auto_retry_end restore the main handler.
	retryEscapeHandler bool

	// Slash-command registry. Owns 14 builtins + the dynamic
	// extension-registered set. Constructed in Run().
	slashRegistry *SlashRegistry

	// App-level keybinding registry loaded from <agentDir>/keybindings.json.
	// Mirrors upstream core/keybindings.ts for interactive-mode bindings.
	keybindings *KeybindingsManager

	// toolByID holds only pending calls so completion updates the streaming card and releases its ID for later calls. toolOrder retains transcript order for Ctrl+O; toolsExpanded is the global expansion choice.
	toolMu        sync.Mutex
	toolByID      map[string]*tui.ToolExecutionComponent
	toolStarts    map[string]time.Time
	toolFileCalls map[string]ai.ToolCall
	toolOrder     []*tui.ToolExecutionComponent
	bashOrder     []*tui.BashExecutionComponent // row 2.8a: Ctrl+O drives bash blocks too
	toolsExpanded bool
	// toolsExpandedChanged reports a toggle of toolsExpanded to the extension host, whose runtimes replicate it. Guarded by toolMu.
	toolsExpandedChanged func()
	// builtInHeaderExpanded starts from verbose || toolsExpanded, then follows explicit expansion and restoration. Guarded by toolMu.
	builtInHeaderExpanded bool
	// builtInHeaderLogo is the clickable logo of the built-in header as last rendered; the render loop writes it and the
	// owner loop's mouse dispatch reads it.
	builtInHeaderLogo atomic.Pointer[builtInHeaderLogoArea]
	// builtInHeaderLast is the built-in header as last drawn, kept for the next frame with the same inputs.
	builtInHeaderLast atomic.Pointer[builtInHeaderRender]
	// builtInHeaderShowDetails is shouldShowStartupDetails when the built-in header was first built; the compact onboarding line keeps it for the run, as Pi's header captures showDetails once at init (interactive-mode.ts:997). builtInHeaderBuilt records the capture. Guarded by toolMu.
	builtInHeaderShowDetails, builtInHeaderBuilt bool
	// headerBox is the header container every layout mount shares. startupHeaderPending is true from the first paint until startup has the terminal's colors, and keeps the container empty. Owner loop only.
	headerBox            *tui.Container
	startupHeaderPending bool
	// changelogEntries and extensionChangelogUpdates are the startup notices init() prepares before the UI starts (interactive-mode.ts changelogMarkdown and extensionChangelogUpdates); the bind shows them.
	changelogEntries          []ChangelogEntry
	extensionChangelogUpdates []extensionChangelogUpdate
	// spriteOwners names the extensions whose sprites the bound build registered in piglogin's catalogue (D2). Binding
	// another build's bridge removes them first, since the outgoing bridge no longer reaches the UI when its host shuts
	// down. Guarded by spriteOwnersMu.
	spriteOwners   map[string]struct{}
	spriteOwnersMu sync.Mutex
	// logoAnimationPlaying is Pi's module-level `playing` flag of the logo easter egg; logoAnimation is the one shown.
	// Owner loop only.
	logoAnimationPlaying bool
	logoAnimation        *pigLogoAnimation

	// pendingArgs accumulates ToolCallDelta fragments keyed by index.
	// Used to build progressive args preview during streaming.
	pendingArgs map[int]*pendingToolArg

	// Compaction state.
	// isCompacting gates message queueing during an in-flight compact.
	// compactionQueue holds messages typed while compaction runs; drained
	// by flushCompactionQueue on CompactionEndEvent.
	// compactionOrder tracks rendered CompactionSummaryMessageComponents so
	// Ctrl+O expand/collapse applies to them alongside tool components.
	// Mirrors upstream isCompacting / compactionQueuedMessages
	// (interactive-mode.ts:236-266).
	isCompacting    bool
	compactionQueue []compactionQueuedMessage
	compactionOrder []*tui.CompactionSummaryMessageComponent

	// uiTaskCh carries closures posted by background workers (e.g. the async
	// autocomplete fd search) to run on the main input loop. Editor and
	// component state is mutated only on that goroutine, single-threaded
	// with keystroke handling, so workers never race the lock-free TUI
	// component tree (upstream runs this on one JS event loop).
	uiTaskCh chan func()

	// preflight is the submission whose input handlers are running off the loop,
	// and preflightQueue holds the submissions waiting behind it. The main input
	// loop owns both; preflightMu only makes an off-loop reader (a test, or
	// shutdown) able to ask whether a dispatch is still in flight. See
	// interactive_input_preflight.go for why the dispatch is not on the loop.
	preflightMu    sync.Mutex
	preflight      *inputPreflight
	preflightQueue []inputPreflight
	// heldPrompts is upstream's pendingUserInputs for submissions typed while
	// idle whose handlers returned after a run had started; each runs as its own
	// prompt once the run settles. heldWaiting marks a goroutine waiting for
	// that. The owner loop owns both.
	heldPrompts []heldPrompt
	heldWaiting bool

	// unsubscribeSession removes the mode's synchronous Session listener (handleSessionEvent); the owner loop sets and calls it.
	unsubscribeSession func()
	// sessionStreaming is Pi's `this.streamingComponent` as the Session listener needs it: set by an assistant message_start, cleared by that message's message_end and by agent_end. The listener runs on the goroutine that executes the Session's events, so it keeps this itself instead of reading evCurrentBlock, which the owner loop sets when the event reaches it.
	sessionStreaming atomic.Bool
	// eventCh is the agent's live event stream (m.opts.SessionHandle.Events()).
	// The inputLoop select drains it and calls handleAgentEvent on the main
	// goroutine. evCurrentBlock/evTurnIndex are that handler's
	// cross-event state (one assistant block per message; mirrors upstream's
	// per-stream locals), only ever touched on the main goroutine.
	eventCh            <-chan agent.AgentEvent
	evCurrentBlock     *tui.AssistantMessageComponent
	evLastUserBlock    *tui.UserMessageComponent
	evTurnStartedAt    time.Time
	activeForms        map[string]*pendingFrontendForm
	formSeq            uint64
	bugReportHintShown bool
	// installChanges holds what this process recorded at startup; nil records nothing.
	installChanges            *installchange.Tracker
	installChangeWarningShown bool
	evTurnIndex               int

	// branchSummaryOrder tracks rendered BranchSummaryMessageComponents so
	// Ctrl+O expand/collapse applies to them alongside tool components.
	branchSummaryOrder []*tui.BranchSummaryMessageComponent
	customMessageOrder []expandableCustomMessageComponent

	// anthropicSubWarningShown gates the one-time Anthropic subscription
	// auth warning. Mirrors upstream anthropicSubscriptionWarningShown.
	anthropicSubWarningShown bool
	// cacheWarmingNotice is the last cache-warming notice, extended in place
	// while it is the last chat line. Mirrors upstream cacheWarmingNotice.
	cacheWarmingNotice       *cacheWarmingNotice
	previousDroppedReasoning droppedReasoningState

	// inputLoopErr, owned by the input loop, ends it with the error of a
	// keystroke handled after a subprocess listener's verdict.
	inputLoopErr error
	inputReadCh  chan inputChunk
	inputErrCh   chan error
	inputOwner   *terminalInputOwner
	themeState   interactiveThemeState
	// themeBinding is theme()'s presentationTheme, built once: its callbacks read the mode when called, so one binding serves
	// every call, and the theme filter every terminal read passes does not rebuild them.
	themeBindingOnce sync.Once
	themeBinding     presentationTheme

	// terminalInputListeners: extension-registered raw input handlers.
	// Mirrors upstream extensionTerminalInputUnsubscribers.
	// Each handler receives raw keystrokes and may consume them.
	terminalInputMu                 sync.Mutex
	terminalInputListenerID         uint64
	terminalInputListeners          []terminalInputListener
	extensionShortcutListener       func(data string) (consume bool)
	globalExtensionShortcutListener func(data string) (consume bool)
	// remoteEditor is the extension editor component installed in place of
	// the editor (ctx.ui.setEditorComponent), or nil.
	remoteEditor *remoteEditor
	// remoteEditorEvents runs the component's events on the owner loop.
	remoteEditorEvents remoteEventQueue
	// tuiStopped is set once the TUI stopped, for writers off the owner loop.
	tuiStopped atomic.Bool
	// terminalWrites keeps the terminal writes of goroutines other than the owner loop in the order they were made, for the loop to run between frames; the exit's stop writes what the loop never took before its own bytes and closes it (owner_loop.go).
	terminalWrites terminalWriteQueue
	// drawTerminal is the terminal the renderer draws on and terminalGate its stop gate, kept by createInteractiveTui for writers that run on goroutines other than the owner loop; terminalGate is unset when that terminal has none.
	drawTerminal atomic.Pointer[tui.Terminal]
	terminalGate atomic.Pointer[tui.StopGate]
	// interruptExiting is set once a SIGINT's exit has begun to end the extension processes (handleInterruptSignal): a quit that the owner loop still serves prints no resume hint beside that exit.
	interruptExiting atomic.Bool
	// quitDisposing is set once a quit by keys hands the terminal back (stopInteractiveTui) or has stopped the TUI and begun its dispose (finishInteractiveShutdown), which holds shutdownMu until it returns. A SIGINT, SIGTERM or SIGHUP that arrives then has no shutdown event left to give: interruptShutdown does not wait for that lock, and ExitIfQuitting ends the process.
	quitDisposing atomic.Bool
	// quitByKeys is set by finishInteractiveShutdown for a quit by keys, before it stops the TUI. stopInteractiveTui reads it, on the same goroutine, to mark the quit disposing as the terminal is handed back.
	quitByKeys bool
	// signalShutdownWait is how long shutdownExtensionsBriefly waits for the handlers; zero is the second it has always waited. A test that must tell the wait for the lock of a pending quit from the lack of that wait sets it beyond its own budget, so that the wait can end only by the lock.
	signalShutdownWait time.Duration
	// extensionKeybindings is the keybinding table extension state
	// snapshots carry, republished when the keybindings reload.
	extensionKeybindings atomic.Pointer[map[string]any]
	modalInputMu         sync.RWMutex
	modalInputCh         chan []byte
	modalInputDepth      int
	// modalDoneCh is closed by setModalInputChannel(nil) when a modal tears
	// down. The stdin reader selects on it so a send to the outgoing modal
	// channel can never block forever when the modal stops draining mid-spam.
	modalDoneCh chan struct{}
	// modalChangedCh is closed (and replaced) on every setModalInputChannel
	// call. The input pump selects on it while holding a chunk for the main
	// loop so an arming modal can reclaim that chunk instead of the pump
	// deadlocking on the unbuffered readCh that a busy main loop cannot drain.
	modalChangedCh chan struct{}
	// extensionDialogs is the stack of dialogs shown in the editor slot (select, confirm, input, editor and an editor-slot
	// custom component); the last entry is visible. Only the owner loop touches it (interactive-mode.ts extensionDialogs).
	extensionDialogs []*extensionDialog
	// nextBlockingOverlayID numbers the program status sources of blocking overlays, so closing one keeps the others.
	nextBlockingOverlayID int
	// extensionOverlays are the open extension overlays (ui.custom with overlay: true), in opening order. Reset removes only these, not
	// pi's own overlays.
	extensionOverlays []*extensionOverlay
	// awaitedDialogs are the dialogs an owner-loop caller waits on (awaitOwnerDialog), by the cancel that dismisses each one.
	// Only the owner loop touches it.
	awaitedDialogs map[*awaitedDialog]struct{}

	// Inference timing for the spinner. workStart is the wall-clock
	// time the current LLM call began; zero when idle.
	workStart time.Time

	// turnSystemPrompt is the active run's rendered system prompt, which
	// replaces the base prompt until the run settles. Protected by
	// turnSystemPromptMu because extension and turn goroutines read it
	// while the turn goroutine and tool changes update it.
	baseSystemPromptOptions atomic.Pointer[extension.BuildSystemPromptOptions]
	turnSystemPromptMu      sync.RWMutex
	turnSystemPrompt        string
	hasTurnSystemPrompt     bool
	// runPrompt holds the active run's before_agent_start inputs, as Pi's _runSystemPromptOptions; nil outside a run. runPromptMu serializes installing, re-rendering and clearing it with the prompt forced on the agent.
	runPromptMu sync.Mutex
	runPrompt   *interactiveRunPrompt
	// runPromptTurnAgent is the agent whose next-turn hook refreshes runPrompt.
	runPromptTurnAgent *agent.Agent

	// rawDrain consumes late protocol input before renderer teardown and reports a failed read; temporary handoffs restore
	// without draining.
	rawDrain func() error
	// inputHold keeps the terminal reader from reading until Init's synchronous start has written its last bytes; nil reads at once.
	inputHold            chan struct{}
	inputHoldOnce        sync.Once
	rawRestore           func()
	inputReader          *interactiveTerminalReader
	externalEditorActive bool
	externalEditorInput  func()

	// File-based prompt templates loaded from
	// <agentDir>/prompts/ (user) and <cwd>/.pig/prompts/ (project).
	// Populated in Run() before the input loop starts. Slash dispatch
	// falls through to template expansion when no builtin matches.
	promptTemplates   []PromptTemplate
	promptDiagnostics []extension.ResourceDiagnostic
	// Loaded theme resources and diagnostics are retained independently of the selectable theme registry.
	loadedThemes     []loadedTheme
	themeDiagnostics []extension.ResourceDiagnostic
	// extensionConflicts are the tool and flag conflicts the last reload found; Pi lists them with the extension load errors.
	extensionConflicts []ExtensionConflict
	// extensionWarnings are the install failures and package warnings of the last load; Pi lists them after the extension load errors.
	extensionWarnings []ExtensionWarning
	// slashCatalog is the resource side of pi.getCommands() (templates,
	// skills, provenance), republished whole whenever the owner loop changes
	// one, because extension host calls read it off the owner loop.
	slashCatalog atomic.Pointer[SlashCommandCatalog]

	// Thinking level and visibility state.
	// thinkingLevel is the user-facing cycle string ("off"/"low"/"medium"/"high").
	// hideThinking mirrors upstream's hideThinkingBlock boolean.
	// assistantBlocks tracks every AssistantMessageComponent added during this session
	// so Ctrl+T can call SetHideThinkingBlock on all of them: the single coupling
	// point replacing the old thinkingOrder[] slice.
	// Sync note: upstream iterates chatContainer children that are AssistantMessageComponent
	// instances (interactive-mode.ts:1638-1643). Same approach, one type.
	thinkingLevel   string
	hideThinking    bool
	assistantBlocks []*tui.AssistantMessageComponent
	// hiddenThinkingLabel is the extension-set label for hidden thinking runs; nil selects the default and a pointer to the empty string is an empty label (Pi's label ?? default).
	hiddenThinkingLabel *string
	// stopThinkingRuns ends the observation of the current runner's thinking-run ownership (bindThinkingRuns); pig additive (D214).
	stopThinkingRuns func()
	userBlocks       []*tui.UserMessageComponent
	outputPad        int

	// layout is the main-screen render root used for editor-slot swaps.
	layout *tui.Container

	// altScreen is the alternate-screen renderer, non-nil only when the TuiMode
	// setting is "fullscreen"; it also backs tuiInst in that mode.
	altScreen *tui.TuiAltScreen
	// editorContainer wraps the editor so a selector/input/overlay can take the
	// editor's slot via SetChildren in both the flat and fullscreen layouts.
	// Mirrors upstream editorContainer.
	editorContainer *tui.Container
	// transcriptScrollView is the scrollable conversation view in fullscreen mode.
	transcriptScrollView *tui.ScrollView
	// tuiTornDown guards stopInteractiveTui so the renderer is stopped and the
	// transcript view disposed exactly once across the explicit-quit, ctx.Done,
	// and input-error exit paths. Mirrors upstream's single stopInteractiveTui().
	tuiTornDown bool

	// Scoped model IDs for Ctrl+P cycling.
	// nil = all models enabled (no filter).
	// Populated from settings on startup; updated by /scoped-models.
	scopedModelIDs []string

	// managedToolStatusStarted mirrors upstream managedToolStatusStarted:
	// the first managed-tool status report is preceded by a spacer.
	managedToolStatusStarted bool

	// frameTimer keeps the renderer's throttled-frame deadline for the owner
	// loop (installRenderDispatcher): the runtime's timer, or a kernel timer
	// (kernelFrameTimer is set) for a run that asked for one and draws on the
	// process terminal. renderWakeCh is its channel, which every owner loop
	// selects to run the due frame.
	frameTimer       atomic.Pointer[frameTimer]
	kernelFrameTimer bool
	renderWakeCh     <-chan time.Time
	// frameDue is the deadline of the throttled frame the renderer armed and the loop has not run yet, in Unix nanoseconds, and 0 when there is none (armFrameTimer, runScheduledRender).
	frameDue atomic.Int64
	// grammarLoadPending is true from the start of the startup grammar load until its continuation has run on the owner loop, and the loop leaves a due frame
	// until then (runScheduledRender, loadRemainingHighlightLanguages). One mode's flag; no other mode and no non-interactive start sets it.
	grammarLoadPending atomic.Bool

	// Extension errors reported from any goroutine wait here until the main
	// loop shows them; extensionErrorWakeCh (capacity 1) wakes the loop.
	extensionErrorsMu      sync.Mutex
	pendingExtensionErrors []extension.ExtensionError
	extensionErrorWakeCh   chan struct{}

	autocompleteFactories   []autocompleteRegistration
	autocompleteProvider    *extension.AutocompleteProvider
	autocompleteEpoch       context.Context
	autocompleteEpochCancel context.CancelFunc
	autocompletePending     <-chan struct{}
	// autocompleteSetUp is Pi's `this.autocompleteProvider !== undefined`: false until the first setupAutocompleteProvider, which is the one that follows the first bind.
	autocompleteSetUp bool
	// autocompleteRebuildResult is the channel the next provider rebuild answers on instead of reporting its failure (setAutocompleteAwaiting); the callback takes it.
	autocompleteRebuildResult chan<- error
	currentInputTicket        *inputTicket
	pendingUserInputs         []string
	onInputCallback           func(string)
	initialMessagesDone       <-chan struct{}
	// activeSelectorToken identifies the model selector still shown while its change settles, and activeSelectorDispose closes it (interactive-mode.ts:469-470).
	activeSelectorToken   *int
	activeSelectorDispose func()
	// reloadTailInput holds the keys the owner loop took after the last awaited step of a /reload had completed (awaitReloadStep). The input loop dispatches them to the editor in order before any chunk routed later. Owner loop only.
	reloadTailInput [][]byte
}

// loadHighlightLanguages registers every syntax language. It is a variable so that a test can hold the load while the frames around it run; no other code sets it.
var loadHighlightLanguages = tui.LoadAllHighlightLanguages

// startupWindowPauseHook, when set by a test, runs in Init right after the TUI starts (between tui-started and interactive-ready); no production code sets it.
var startupWindowPauseHook func()

// startupTerminalArmedHook, when set by a test, runs in Init right after startTerminal arms the terminal and before openFrontend and startInteractiveTui; no production code sets it.
var startupTerminalArmedHook func()

// loadRemainingHighlightLanguages registers every syntax language on a task the mode owns (a grammar is decoded when its language is first used), then, on the owner loop, invalidates the cached lines and requests a render, so code highlighted with the startup grammars picks up the rest. A mode that has stopped requests nothing.
//
// Pi's import runs on its one event loop, so a frame that the start requests meanwhile (a timer) runs after the continuation that invalidates and requests a render, and the requests are one frame. The task runs beside the owner loop, so the loop leaves a due frame until the continuation has run (grammarLoadPending, runScheduledRender): the grammar load is finite CPU work with no wait on the loop, so the hold ends with it, as Pi's blocked loop ends with the import. Every end of the task lifts it: the continuation, a stopped mode whose continuation cannot be posted, and a load that panics.
// upstream: packages/coding-agent/src/modes/interactive/interactive-mode.ts:init
func (m *InteractiveMode) loadRemainingHighlightLanguages() {
	ctx := m.backgroundCtx
	m.grammarLoadPending.Store(true)
	m.backgroundTasks.Go(func() {
		loaded := false
		defer func() {
			// The load did not return: the uncaught handler runs, and the frame it held is the owner loop's again.
			if !loaded && m.postToMain(ctx, m.releaseGrammarLoadHold) != nil {
				m.grammarLoadPending.Store(false)
			}
		}()
		loadHighlightLanguages()
		loaded = true
		if m.postToMain(ctx, func() {
			m.tuiInst.Invalidate()
			m.tuiInst.RequestRender()
			// The start's last repaint request: a startup profile, and a pty child that must not be ready before it, wait for this label.
			m.startupMark()("highlight-repaint-requested")
			m.releaseGrammarLoadHold()
		}) != nil {
			// A stopped mode has no loop to hold.
			m.grammarLoadPending.Store(false)
		}
		// After the repaint is queued, so the collection never delays it.
		m.releaseStartupHeapWhenIdle(ctx)
	})
}

// releaseGrammarLoadHold ends the hold the grammar load put on the due frame and runs the frame that waited. Owner loop only.
func (m *InteractiveMode) releaseGrammarLoadHold() {
	m.grammarLoadPending.Store(false)
	if m.frameDue.Load() != 0 {
		m.runScheduledRender()
	}
}

// startVersionCheck starts run()'s unawaited version check. A newer release posts its notice to the UI loop.
//
// upstream: packages/coding-agent/src/modes/interactive/interactive-mode.ts:1158-1163 (checkForNewPiVersion(...).then)
func (m *InteractiveMode) startVersionCheck() {
	// pig divergence (D39): the check reads the standalone binary's update manifest; Pi asks the package manager's version API.
	if m.opts.BinaryUpdateChecker == nil {
		return
	}
	//portlint:allow asyncorder Pi's checkForNewPiVersion(...).then is unawaited (interactive-mode.ts:1158-1163); its only ordering point is the UI loop postUITask queues to
	go func() { //portlint:allow golifetime unawaited void promise in Pi (interactive-mode.ts:1158-1163); the checker takes no context and its notice is dropped once the loop exits
		update := m.opts.BinaryUpdateChecker()
		if update == nil {
			return
		}
		m.postUITask(func() { m.showNewVersionNotification(update.LatestPiRelease) })
	}()
}

// postUITask hands a closure to the main input loop to run
// single-threaded with keystroke handling. Used by background workers
// (async autocomplete) so they never mutate the lock-free TUI component
// tree from their own goroutine. The send is non-blocking: if the queue
// is saturated or the loop has exited, the (cosmetic) task is dropped
// and the next keystroke refreshes, avoiding worker-goroutine leaks on
// shutdown. It reports whether fn was queued.
// Every queued task wakes a parked spinner ticker, whose next tick re-checks
// whether the task started work that animates.
func (m *InteractiveMode) postUITask(fn func()) bool {
	if !m.postUITaskQuiet(fn) {
		return false
	}
	m.wakeSpinner()
	return true
}

// postUITaskQuiet is postUITask without the spinner wake, for the spinner's
// own ticks.
func (m *InteractiveMode) postUITaskQuiet(fn func()) bool {
	if fn == nil {
		return false
	}
	select {
	case m.uiTaskCh <- fn:
		return true
	default:
		return false
	}
}

// installRenderDispatcher runs throttled scheduled renders on the main input
// loop instead of a throttle-timer goroutine, so doRender never reads the
// lock-free component tree concurrently with the main loop's mutations (e.g.
// the working-spinner frame advanced by tickSpinner). The loop keeps the next
// frame's deadline on one reusable timer, as upstream's requestRender arms one
// setTimeout on the single event loop.
func (m *InteractiveMode) installRenderDispatcher() {
	if m.frameTimer.Load() == nil {
		m.useFrameTimer(newRuntimeFrameTimer())
	}
	if !m.kernelFrameTimer && m.drawsOnProcessTerminal() {
		if timer := newKernelFrameTimer(); timer != nil {
			m.kernelFrameTimer = true
			m.useFrameTimer(timer)
			// Stop releases the kernel timer; the runtime's keeps the deadline of a frame asked for afterwards.
			m.onStop(func() error {
				m.kernelFrameTimer = false
				m.useFrameTimer(newRuntimeFrameTimer())
				return nil
			})
		}
	}
	m.tuiInst.SetRenderDeadline(m.armFrameTimer)
	m.tuiInst.SetOwnerDispatcher(m.postToMain)
	m.installFramePacing()
}

// useFrameTimer makes timer the one that keeps the owner loop's frame deadline and releases the one it replaces. The goroutine of the owner loop
// calls it, or Stop once the loop has ended.
func (m *InteractiveMode) useFrameTimer(timer frameTimer) {
	m.renderWakeCh = timer.C()
	if replaced := m.frameTimer.Swap(&timer); replaced != nil {
		(*replaced).Close()
	}
}

// drawsOnProcessTerminal reports whether the frames go to the terminal the process runs in and the run asked for a frame's deadline on a kernel
// timer (InteractiveModeOptions.KernelFrameDeadline). A terminal handed in through the options and a standard output that is not a terminal keep
// the runtime's timer.
func (m *InteractiveMode) drawsOnProcessTerminal() bool {
	return m.opts.KernelFrameDeadline && m.opts.Terminal == nil && frameOutputIsTerminal()
}

// frameOutputIsTerminal reports whether standard output is a terminal; a test replaces it.
var frameOutputIsTerminal = func() bool { return term.IsTerminal(int(os.Stdout.Fd())) }

// armFrameTimer moves the owner loop's frame deadline to due; the zero time
// disarms it. The renderer calls it under its lock, so calls arrive in order.
func (m *InteractiveMode) armFrameTimer(due time.Time) {
	timer := *m.frameTimer.Load()
	if due.IsZero() {
		m.frameDue.Store(0)
		timer.Stop()
		return
	}
	m.frameDue.Store(due.UnixNano())
	timer.Reset(time.Until(due))
}

// runScheduledRender runs the renderer's due throttled frame, if any, on the
// main loop. A frame wakes a parked spinner ticker, whose next tick re-checks
// whether the session still animates (D172). While the startup grammar load runs the frame waits for the load's continuation, which runs it
// (releaseGrammarLoadHold), as a timer waits for Pi's blocked loop.
func (m *InteractiveMode) runScheduledRender() {
	if m.frameHold || m.grammarLoadPending.Load() {
		return
	}
	m.allowFramePacing()
	m.tuiInst.RunDueRender()
	if due := m.frameDue.Load(); due != 0 && time.Until(time.Unix(0, due)) <= 0 {
		// RunDueRender ran the frame of that deadline; a frame requested while it ran has a later one.
		m.frameDue.CompareAndSwap(due, 0)
	}
	m.wakeSpinner()
}

// pig divergence (D270): a /tree choice holds the owner loop's frames until the navigation returns.
// holdFrames stops the owner loop from painting until releaseFrames. The frames requested meanwhile stay requested: releaseFrames
// replaces them with one that follows whatever changed. A paint a component asks for by name (Render) is not held.
func (m *InteractiveMode) holdFrames() { m.frameHold = true }

// releaseFrames ends holdFrames and requests the frame that shows what changed during it.
func (m *InteractiveMode) releaseFrames() {
	if !m.frameHold {
		return
	}
	m.frameHold = false
	m.tuiInst.CancelPendingRender()
	m.tuiInst.RequestRender()
}

// requestRenderPastHold is the frame a status, a warning or a notice asks for. Pi requests it (ui.requestRender()), and the frame follows at the next turn of the
// event loop. D270 holds the frames a /tree choice requested, but a status, a warning or a notice is not held: while the hold lasts it paints by name (Render),
// outside the hold it only requests the frame. Owner loop only, as frameHold is.
func (m *InteractiveMode) requestRenderPastHold() {
	if m.frameHold {
		m.tuiInst.Render()
		return
	}
	m.tuiInst.RequestRender()
}

// runOnMain hands fn to the main input loop and blocks until the loop accepts
// it (backpressure) or ctx is cancelled (shutdown/abort); the owner loop itself never blocks (see postFromOwner). Unlike postUITask it
// never drops fn, so it is the tool for state the loop must not miss: streamed
// bash output, login results, turn-end state. It does not wait for fn to run;
// the loop executes queued tasks FIFO, so a caller that posts in order sees its
// mutations applied in order. Callers must not hold a lock the loop also takes.
// Mirrors upstream pi's single-event-loop model, where a worker's result is
// delivered to the loop rather than mutating UI state from the worker
// (Bubble Tea's p.Send has the same blocking-with-cancel semantics).
func (m *InteractiveMode) runOnMain(ctx context.Context, fn func()) {
	_ = m.postToMain(ctx, fn)
}

// errOwnerLoopUnavailable reports a task the owner loop could not accept.
var errOwnerLoopUnavailable = errors.New("interactive mode is not accepting work")

// postToMain is runOnMain for callers that must report a task the loop never
// accepted, such as an extension's sendUserMessage: it never drops fn, and
// returns an error only when ctx ends or the owner loop ends first. The owner loop posting to itself
// never blocks and never runs fn inline: see postFromOwner.
func (m *InteractiveMode) postToMain(ctx context.Context, fn func()) error {
	if fn == nil {
		return nil
	}
	// The owner check reads the goroutine id, which costs a stack walk, so a post that the queue accepts at once skips it. While owner overflow is pending the owner's own posts must queue behind it.
	if !m.ownerOverflowActive.Load() && m.postUITask(fn) {
		return nil
	}
	if m.onOwnerLoop() {
		m.postFromOwner(ctx, fn)
		return nil
	}
	if ctx == nil {
		// No cancellation source (only happens in tests with no running loop).
		// Degrade to the non-blocking post rather than risk a permanent block.
		if !m.postUITask(fn) {
			return errOwnerLoopUnavailable
		}
		return nil
	}
	var quitCh <-chan struct{}
	if !m.servingOwnerLoop.Load() {
		quitCh = m.quitEnteredChan()
	}
	select {
	case m.uiTaskCh <- fn:
		m.wakeSpinner()
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errOwnerLoopUnavailable, context.Cause(ctx))
	case <-quitCh:
		return fmt.Errorf("%w: the owner loop left for quit", errOwnerLoopUnavailable)
	case <-m.runEnded.endedCh():
		// The loop that would take the task ended while the queue was full, and nothing drains it again until a later Run: ctx may outlive the loop for the whole process, as when a quit by keys ends the loop and the host shutdown waits for this post.
		return fmt.Errorf("%w: the owner loop ended", errOwnerLoopUnavailable)
	}
}

func (m *InteractiveMode) notices() NoticeSettings {
	if m.opts.SettingsManager != nil {
		return m.opts.SettingsManager.GetNotices()
	}
	return m.opts.Settings.GetNotices()
}

func (m *InteractiveMode) setModalInputChannel(ch chan []byte) {
	m.modalInputMu.Lock()
	defer m.modalInputMu.Unlock()
	m.setModalInputChannelLocked(ch)
	m.modalInputDepth = 0
}

func (m *InteractiveMode) setModalInputChannelLocked(ch chan []byte) {
	// Every route change wakes the input pump if it is parked holding a chunk
	// for a busy main loop (see routeInputChunk): an arming modal must be able
	// to reclaim that chunk rather than let it deadlock on readCh.
	if m.modalChangedCh != nil {
		close(m.modalChangedCh)
	}
	m.modalChangedCh = make(chan struct{})
	if ch == nil {
		// Tear-down: wake any reader blocked sending to the outgoing modal
		// channel so it re-routes the parsed sequence to the next focus target.
		if m.modalDoneCh != nil {
			close(m.modalDoneCh)
			m.modalDoneCh = nil
		}
		m.modalInputCh = nil
		return
	}
	if m.modalDoneCh != nil {
		close(m.modalDoneCh)
	}
	m.modalInputCh = ch
	m.modalDoneCh = make(chan struct{})
}

// acquireModalInputChannel returns the shared parsed-input route for a modal
// scope. Nested modal flows reuse it, so focus can move from a parent selector
// to a child selector without racing a second stdin reader or dropping type-ahead.
func (m *InteractiveMode) acquireModalInputChannel() (chan []byte, func()) {
	m.modalInputMu.Lock()
	if m.modalInputCh == nil {
		m.setModalInputChannelLocked(make(chan []byte))
	}
	m.modalInputDepth++
	ch := m.modalInputCh
	m.modalInputMu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			m.modalInputMu.Lock()
			defer m.modalInputMu.Unlock()
			m.modalInputDepth--
			if m.modalInputDepth == 0 {
				m.setModalInputChannelLocked(nil)
			}
		})
	}
}

// modalRoute returns the active modal input channel and its paired done
// channel as a consistent snapshot. The reader sends to the channel but
// aborts the send if done fires (the modal was torn down concurrently).
func (m *InteractiveMode) modalRoute() (chan []byte, chan struct{}) {
	m.modalInputMu.RLock()
	defer m.modalInputMu.RUnlock()
	return m.modalInputCh, m.modalDoneCh
}

// modalRouteWatch is modalRoute plus the change-signal channel, captured in
// one locked snapshot so the input router and the main loop never miss a
// route change that races their select. The signal exists before the first
// modal arms, so that arming ends a wait too.
func (m *InteractiveMode) modalRouteWatch() (chan []byte, chan struct{}, <-chan struct{}) {
	m.modalInputMu.RLock()
	if m.modalChangedCh != nil {
		defer m.modalInputMu.RUnlock()
		return m.modalInputCh, m.modalDoneCh, m.modalChangedCh
	}
	m.modalInputMu.RUnlock()
	m.modalInputMu.Lock()
	defer m.modalInputMu.Unlock()
	if m.modalChangedCh == nil {
		m.modalChangedCh = make(chan struct{})
	}
	return m.modalInputCh, m.modalDoneCh, m.modalChangedCh
}

// routeInputChunk delivers one stdin chunk to the active modal selector, or
// to the main loop via readCh when no modal is active. If a modal arms while
// the chunk is waiting for the main loop to drain readCh, the chunk is
// re-routed to that modal. It returns the ticket of a chunk the main loop
// took, which settles once the chunk's terminal-input listeners are done.
//
// This closes the /tree → "Summarize branch?" freeze: between two chained
// modal selectors the route is briefly nil, and the whole chain runs
// synchronously on the main loop, so the main loop is not draining readCh. A
// keystroke read in that window must not park the pump forever on the
// unbuffered readCh: when the next selector arms, modalChangedCh fires and
// the chunk routes to it.
func (m *InteractiveMode) routeInputChunk(ctx context.Context, chunk []byte, readCh chan<- inputChunk) *inputTicket {
	return m.routeInputSequence(ctx, chunk, false, nil, readCh)
}

// routeInputSequence routes a decoded event; more reports that the rest of its terminal read follows (see inputChunk). A
// chunk the main loop takes carries a ticket that settles into settled, or into a channel of its own when settled is nil.
func (m *InteractiveMode) routeInputSequence(ctx context.Context, chunk []byte, more bool, settled chan struct{}, readCh chan<- inputChunk) *inputTicket {
	var ticket *inputTicket
	// pig additive (D172): every input event restarts a pending idle collection's wait, whichever route takes it, as
	// Pi-Bolt's ui.addInputListener restarts idle-gc's timer (interactive-mode.ts IdleCollector watchActivity).
	if len(chunk) > 0 && m.idleCollectPending.Load() {
		m.wakeSpinner()
	}
	for {
		modalCh, modalDone, changed := m.modalRouteWatch()
		if modalCh != nil {
			select {
			case modalCh <- chunk:
				return nil
			case <-modalDone:
				// Focus changed while this parsed sequence was waiting. Re-read
				// the route and deliver it to the newly focused component, as
				// upstream's single input handler does.
				continue
			case <-ctx.Done():
				return nil
			}
		}
		if ticket == nil {
			if settled == nil {
				ticket = newInputTicket()
			} else {
				ticket = &inputTicket{done: settled}
			}
		}
		select {
		case readCh <- inputChunk{data: chunk, ticket: ticket, more: more}:
			return ticket
		case <-changed:
			// A modal armed (or the route otherwise changed) while the busy
			// main loop could not receive on readCh. Re-evaluate and deliver
			// to the modal instead of deadlocking.
			continue
		case <-ctx.Done():
			return nil
		}
	}
}

// routeReadEnd tells a main loop still handling a terminal read that the read ended in protocol input, which routes no
// event of its own. A modal, or a route change, has taken the rest of the read, so the loop no longer waits for it.
func (m *InteractiveMode) routeReadEnd(ctx context.Context, readCh chan<- inputChunk) {
	modalCh, _, changed := m.modalRouteWatch()
	if modalCh != nil {
		return
	}
	select {
	case readCh <- inputChunk{}:
	case <-changed:
	case <-ctx.Done():
	}
}

// InteractiveModeOptions configures the interactive mode.
type InteractiveModeOptions struct {
	CWD      string
	AgentDir string
	Model    *ai.Model
	Settings Settings
	// InitialThemeSetting selects a theme for this run without changing the SettingsManager. A non-nil empty name is a selection that fails and falls back to dark. Explicit selections replace it; absent selections follow the current manager.
	InitialThemeSetting *string
	// TuiMode selects "regular" or "fullscreen" for this run without changing the SettingsManager. Empty captures Settings.TuiMode at construction; only a live mode switch changes it afterwards.
	TuiMode string
	// Frontend is the Piglet frontend member that may draw this run in place
	// of the ANSI renderer; nil in Stock PiG.
	// pig additive (D91): Pi has no frontend member.
	Frontend frontend.Frontend
	// Terminal is the terminal the renderer drives (interactive-mode.ts:447 `terminal?: Terminal`, passed to createInteractiveTui at :626). Nil selects the process terminal.
	Terminal tui.Terminal
	// ProgramResumeToken is the token the terminal set in OSC7577_TOKEN, taken out of the environment before any child process starts.
	// When set, interactive mode reports how to resume the session after the terminal restarts (OSC 7577).
	ProgramResumeToken string
	// ProgramResumeFlags holds restriction and resource flags as typed (Args.ResumeFlags), repeated in the OSC 7577 resume command.
	ProgramResumeFlags []string
	// ResumeProgramName is the program name used in the exit resume hint and OSC 7577 argv[0]. Empty defaults to AppName ("pig"); a Piglet Binary passes its own name.
	ResumeProgramName string
	// KernelFrameDeadline lets the owner loop keep a frame's deadline on a kernel timer where the runtime's timer is coarser than a frame needs
	// (kernelFrameTimer; Linux). The pig command sets it. Left unset, the runtime's timer keeps the deadline, whose time a testing/synctest bubble
	// controls; a kernel timer's is the machine's.
	KernelFrameDeadline bool
	// SettingsManager provides read/write access to global settings.
	// Wired by main.go via coding.AgentSessionServices.
	SettingsManager *SettingsManager
	// SystemPrompt overrides the assembled system prompt. If empty,
	// callers should build one via prompts.BuildDefaultPrompt and pass
	// it in.
	SystemPrompt string
	// SystemPromptOptions mirrors upstream
	// `BuildSystemPromptOptions` (system-prompt.ts:8-25). It carries
	// the structured inputs that produced SystemPrompt (custom prompt,
	// tools, append text, context files, skills) and is passed verbatim
	// to extensions on every before_agent_start event so they can
	// inspect what pi has loaded without re-discovering resources.
	//
	// upstream: agent-session.ts:_rebuildSystemPrompt
	SystemPromptOptions extension.BuildSystemPromptOptions
	// AllowedTools restricts which tool names may execute. nil means no
	// restriction; a non-nil empty map blocks every tool. Mirrors the
	// `tools:` allowlist on agent .md frontmatter.
	AllowedTools map[string]struct{}
	// ActiveBuiltinTools, when non-nil, restricts which built-in coding
	// tools are active (caller/extension tools unaffected). nil = all
	// built-in tools. Mirrors upstream defaultActiveToolNames (sdk.ts:244):
	// CLI default [read, bash, edit, write]; grep/find/ls inactive unless
	// requested via --tools.
	ActiveBuiltinTools map[string]struct{}
	// InitialActiveToolNames is the --tools list in the caller's order (upstream initialActiveToolNames, sdk.ts:272-276):
	// a rebuild of the tools (/reload, /new, /resume) activates these first, in this order, then the tools AllowedTools matches.
	InitialActiveToolNames []string
	// ExcludedTools is a denylist of tool names made non-callable, gating
	// built-in and extension tools alike. Mirrors upstream excludedToolNames
	// (sdk.ts:246) + isAllowedTool (agent-session.ts:2288).
	ExcludedTools map[string]struct{}
	// ToolRegistryAllowed is the --tools allowlist bounding the tool registry
	// pi.getAllTools() reports (upstream _allowedToolNames): nil admits every
	// tool, an empty map none. Unlike AllowedTools, active-tool changes never
	// modify it.
	ToolRegistryAllowed map[string]struct{}
	// NoBuiltinTools hides built-in tools while leaving extension/custom tools.
	NoBuiltinTools bool
	// PromptPaths lists additional prompt-template directories.
	// Mirrors upstream `additionalPromptTemplatePaths`.
	// Directories are searched after the default <agentDir>/prompts/ and
	// <cwd>/.pig/prompts/ (last-wins by name, same as project scope).
	PromptPaths []string
	// CLIPromptTemplatePaths are the local --prompt-template paths, resolved once against the launch directory as main.ts
	// resolves them. Startup, /reload and a runtime rebind report each one that does not exist (resource-loader.ts:615-626).
	CLIPromptTemplatePaths []string
	// SessionDir overrides the on-disk session directory used by /new,
	// /resume, and other interactive session-management flows.
	SessionDir string
	// SessionID specifies an exact session ID for new sessions.
	// Mirrors upstream --session-id (v0.76.0). When non-empty and no
	// existing session matches, Create uses this ID instead of
	// generating a random one.
	SessionID string
	// ThemePaths lists resolved theme files/directories in resource precedence order.
	ThemePaths []string
	// BundledThemes are in-memory themes bundled by a Piglet manifest or Binary (loaded before disk themes so user themes win).
	BundledThemes []tui.BundledTheme
	// KeybindingDefaults are Piglet-level default keybindings applied beneath user keybindings.json (never persisted).
	KeybindingDefaults map[string][]KeyID
	// NoPromptTemplates disables prompt template discovery.
	NoPromptTemplates bool
	// NoThemes disables custom theme discovery from disk.
	NoThemes bool

	// UnknownFlags carries CLI flags not claimed by the core parser so
	// extensions can resolve their registered values at runtime.
	UnknownFlags map[string]any
	// BeforeToolCall hooks run at agent-loop time and can block tool
	// execution. The allowlist hook provides defense in depth alongside
	// the registration-time filter.
	BeforeToolCall []agent.BeforeToolCallHook

	// SessionHandle, when non-nil, is the pre-constructed agent +
	// on-disk session that InteractiveMode wraps for the TUI.
	// Constructed by the caller via coding.NewSession from the public
	// SDK package; main.go does the bridging between coding.* and
	// internal/codingagent.*. When nil, Run() returns an error: the
	// SDK is the only supported construction path post-Chunk F.
	//
	// Mutually exclusive with ResumePath: if SessionHandle is set,
	// the caller is responsible for having loaded the session via
	// coding.NewSession's ResumePath field.
	SessionHandle InteractiveSessionHandle

	// ContextUsage returns the live Session projection estimate for stock footer and extension usage reads.
	ContextUsage func() (tokens *int, contextWindow int)
	// ContextUsageDetail, when non-nil, also returns prompt-only tokens for D91 frontend.ContextUsage.
	ContextUsageDetail func() (tokens, promptTokens *int, contextWindow int)

	// ModelBuilder constructs an *ai.Model from a "<provider>/<id>"
	// spec. Wired by main.go to coding.BuildModel: the public SDK
	// can't be imported from internal/codingagent (cycle), so the
	// caller injects the constructor. nil disables /model switching
	// (handler falls back to print-only).
	ModelBuilder func(spec string) (*ai.Model, error)

	// DefaultModelPerProvider shares the startup resolver's provider defaults with /login.
	DefaultModelPerProvider map[string]string

	// ModelBinder gives a model object an extension passed to setModel over the wire the Session runtime's backend (coding.ModelRuntime.BindModelObject).
	ModelBinder func(*ai.Model) *ai.Model
	// ModelLookup resolves a provider/model identity through the Session-owned runtime.
	ModelLookup  func(providerID, modelID string) *ai.Model
	ModelCatalog func(providerID ...string) []*ai.Model
	// ModelClassify is the Session-owned runtime classify an extension's ctx.modelRegistry.classify reaches.
	ModelClassify func(context.Context, *ai.ClassifierModel, ai.ClassifierContext, ...ai.ModelsClassifierOptions) ai.ClassifierResult
	// ModelGenerateImages is the Session-owned runtime generateImages an extension's ctx.modelRegistry.generateImages reaches.
	ModelGenerateImages func(context.Context, *ai.ImageModel, ai.ImagesContext, ...ai.ModelsImagesOptions) ai.AssistantImages

	// RequestAuthRuntime is the composed checkAuth/getAuth surface used by
	// warning-only auth checks. Wired by main.go from the same credential and
	// provider configuration used for model requests.
	RequestAuthRuntime *RequestAuthRuntime

	// ModelRegistry is the model registry for auth-aware operations
	// (Refresh, GetAvailable, HasConfiguredAuth). Wired by main.go.
	// nil is safe; post-login refresh is skipped.
	// Mirrors upstream session.modelRegistry (interactive-mode.ts:4394).
	ModelRegistry *ModelRegistry

	// ExtensionRunner is the new-style (`coding/extension`) runner.
	// May be nil during tests or when no extensions are loaded.
	// Events are dispatched through this runner via event_bridge.go.
	ExtensionRunner *inproc.Runner

	// SessionStartEvent is the factory-selected startup/new/resume/fork event for the current Session.
	SessionStartEvent *extension.SessionStartEvent

	// ExtensionContext is the live extension context shared with the
	// runner. Caller-supplied to ensure extCtx.Session points at the
	// SAME on-disk session SessionHandle wraps.
	ExtensionContext *ExtensionContext

	// ResumePath, when non-empty, is loaded as the active session at
	// startup. The agent's message history is rebuilt from
	// session.BuildContext() and the transcript is replayed inline so
	// the user sees prior conversation.
	ResumePath string
	// InitialMessage, when non-empty, is auto-submitted to the agent
	// immediately after the TUI initialises. Mirrors upstream's
	// `initialMessage` plumbing at
	// `.upstream/current/packages/coding-agent/src/cli/initial-message.ts`.
	// Sourced by main.go from positional args + piped stdin so users
	// can `pig "hello"`, `pig < file.txt`, or pipe + run.
	InitialMessage string
	InitialImages  []ai.ImageContent
	// InitialMessages are the positional messages after the first. Each is
	// sent as its own prompt once the previous one settles (upstream
	// initialMessages).
	InitialMessages []string

	// AppVersion is the binary version string used to detect
	// changelog-seen state. Set to UpstreamVersion (the port target).
	// gate the startup "what's new" changelog notification.
	// Mirrors upstream this.version in InteractiveMode constructor.
	AppVersion string

	// PackageUpdateChecker, if set, is invoked asynchronously at startup
	// to check for available package updates. The returned strings are
	// the display names of packages with available updates. When the
	// returned slice is non-empty, an "X package updates available"
	// banner is shown. Mirrors upstream checkForPackageUpdates +
	// showPackageUpdateNotification (interactive-mode.ts:660-665, 3449).
	PackageUpdateChecker func() []string

	// BinaryUpdateChecker, if set, is invoked asynchronously at startup and
	// returns a newer-release notice for the pig binary itself, or nil. pig
	// divergence (D39): standalone-binary self-update. The notice names the
	// command that applies it (e.g. `pig update self`).
	BinaryUpdateChecker func() *BinaryUpdate

	// OfflineMode skips startup network catalog refreshes, like PI_OFFLINE.
	OfflineMode bool

	// ResourceSourceInfoProvider returns source metadata for currently known
	// prompts/skills/extensions/themes, keyed by absolute path. Used to enrich
	// verbose startup output and /reload diagnostics with package origin.
	// Mirrors upstream resource-loader.ts PathMetadata/SourceInfo plumbing.
	ResourceSourceInfoProvider func() map[string]ResourceSourceInfo
	// ReloadResourceProvider recomputes settings-backed prompt/theme/skill/
	// context-file inputs on /reload so the interactive session mirrors
	// upstream resourceLoader.reload() instead of reusing startup snapshots.
	ReloadResourceProvider func() ReloadResourceSnapshot
	// ExtensionWarnings are the install failures and package warnings of the startup load, which the loaded-resources listing shows under [Extension issues]
	// (resource-loader.ts getExtensions().warnings).
	ExtensionWarnings []ExtensionWarning

	// Verbose forces verbose startup output (overrides quietStartup).
	// Mirrors upstream InteractiveModeOptions.verbose (interactive-mode.ts:184).
	Verbose bool

	// Skills is the loaded set of skill definitions, used to expand
	// /skill:name commands in user prompts.
	// Mirrors upstream resourceLoader.getSkills() (agent-session.ts:1124-1151).
	Skills []*SkillDef
	// SkillDiagnostics retains ordered load-time collisions for the startup listing.
	SkillDiagnostics []extension.ResourceDiagnostic
	// RebuildSystemPrompt reconstructs the base system prompt + structured
	// prompt options after /reload from the current skills/context files.
	// Mirrors upstream session.reload() → _rebuildSystemPrompt.
	RebuildSystemPrompt func(skills []*SkillDef, contextFiles []ContextFile) (string, extension.BuildSystemPromptOptions)
	// BridgeExtensionTools converts registered extension tools into
	// agent.AgentTool values so /reload can refresh the live tool registry.
	BridgeExtensionTools func([]extension.RegisteredTool) ([]agent.AgentTool, []error)
	// SkillPaths are the source paths from which Skills were loaded.
	// Used by /reload to re-discover skills from disk. If empty, skills
	// are not reloaded (only the initial set from startup is used).
	SkillPaths []string
	// NoSkills disables automatic skill discovery; explicitly selected and extension-discovered paths still load on reload.
	NoSkills bool

	// ContextFiles lists the loaded AGENTS.md/CLAUDE.md project context files.
	// The loaded-resources [Context] section lists them after
	// SystemPromptSourcePaths.
	ContextFiles []ContextFile

	// SystemPromptSourcePaths are the existing files the system prompt and
	// then each appended system prompt were read from, as upstream
	// getSystemPromptSource and getAppendSystemPromptSources report them.
	SystemPromptSourcePaths []string

	// ContextFilesTrustedOnly marks a run that withholds an untrusted project's context files, and that warns of them.
	// pig additive (D211).
	ContextFilesTrustedOnly bool

	// ReplacementResources returns the cwd-bound options of the build that owns session.
	ReplacementResources func(session InteractiveSessionHandle) InteractiveReplacement

	// TerminalViewClient attaches the TUI as a client of the plugin view registry of SubprocessUIBridge, so the views
	// extensions mount (ui.view) are drawn in the terminal. A Piglet's viewClient: terminal sets it.
	//
	// pig additive (D614).
	TerminalViewClient bool

	// ViewEndpoint serves the view carrier of SubprocessUIBridge's registry on a Unix socket in AgentDir/view-endpoint,
	// so a client outside the process attaches to the session beside the terminal. A Piglet's viewEndpoint: socket
	// sets it.
	//
	// pig additive (D614).
	ViewEndpoint bool

	// SubprocessUIBridge, when non-nil, is the UI bridge for subprocess
	// extensions. Run() wires it to the TUI after creation via
	// SetUIContext and SetInvalidate.
	//
	// pig-specific: no upstream equivalent.
	SubprocessUIBridge SubprocessUIBridge

	// SubprocessHost, when non-nil, manages subprocess extension lifecycle.
	// Used by /reload to rebuild and re-spawn changed extensions.
	//
	// pig-specific: no upstream equivalent.
	SubprocessHost SubprocessHost

	// TerminateExtensionProcesses, when set, kills every extension process without running extension callbacks. It runs before an emergency exit on a dead terminal, which skips orderly shutdown.
	TerminateExtensionProcesses func()

	// StageExtensionSDKs, when non-nil, materializes the SDKs this binary
	// embeds before /reload recompiles out-of-tree extensions, and prunes
	// builds whose fingerprint proves they came from an older SDK.
	//
	// Injected so this package does not depend on the SDK bundle implementation
	// and so a test can observe that reload stages before it rebuilds.
	//
	// pig-specific: no upstream equivalent, because upstream extensions are
	// in-process TypeScript and there is no SDK to stage.
	StageExtensionSDKs func() error

	// BuiltinExtensions contains generic in-process runtime extensions, such as
	// Piglet capability scoping, in configured load order after subprocess
	// extensions.
	BuiltinExtensions []extension.Extension

	// ExplicitBuiltinPaths are the `builtin:<name>` paths of the -e arguments; those built-ins load before the configured extensions.
	ExplicitBuiltinPaths []string

	// ReloadBuiltinExtensions reconstructs BuiltinExtensions for /reload. A
	// factory callback is required because copying an Extension would retain the
	// handler closures and state that upstream discards on reload.
	ReloadBuiltinExtensions func() []extension.Extension

	// AutoTrustOnReloadCwd is the Session cwd whose project trust a later /reload saves once the project gains trust-requiring resources. It is empty when a trust override was given or the cwd already had them.
	AutoTrustOnReloadCwd string
	// MigratedProviders names the providers whose legacy credentials this start moved to auth.json.
	MigratedProviders []string
	// ModelFallbackMessage is the warning shown at startup when the saved Session model could not be restored or no model is available (upstream modelFallbackMessage).
	ModelFallbackMessage string
	// StartupDiagnostics are shown in the chat after the welcome banner.
	// Mirrors upstream InteractiveModeOptions.startupDiagnostics.
	StartupDiagnostics []AgentSessionRuntimeDiagnostic

	// StartupMark, when non-nil, is called at key phases during Run()
	// for startup timing. See coding/cli/startup_trace.go.
	StartupMark func(label string)

	// LoginHeaderOptions contains host-owned operational text and terminal
	// rendering capabilities for an extension-provided login.
	LoginHeaderOptions LoginHeaderOptions

	// BuiltInHeaderLines are the stock text header restored when an extension
	// clears its custom header.
	BuiltInHeaderLines []string

	// LoginVisible applies the startup silence gate to built-in and native
	// extension login presentations.
	LoginVisible bool
}

func (m *InteractiveMode) currentSystemPrompt() string {
	m.turnSystemPromptMu.RLock()
	defer m.turnSystemPromptMu.RUnlock()
	if m.hasTurnSystemPrompt {
		return m.turnSystemPrompt
	}
	return m.opts.SystemPrompt
}

func (m *InteractiveMode) rebuildToolSystemPrompt() {
	opts := new(extension.NormalizeBuildSystemPromptOptions(m.opts.SystemPromptOptions))
	if opts.Cwd == "" {
		opts.Cwd = m.opts.CWD
	}
	if m.agent != nil {
		opts.SelectedTools = m.activeToolNames()
	}
	if m.newRunner != nil {
		options := prompts.WithToolDefinitions(prompts.FromExtensionOptions(*opts), m.newRunner.Tools())
		opts.ToolSnippets, opts.ToolGuidelines = options.ToolHints, options.ToolGuidelines
		opts.HiddenTools = m.hiddenDeclarationNames()
	}
	m.baseSystemPromptOptions.Store(opts)
	if m.structuredSystemPrompt() {
		text := prompts.BuildDefaultPrompt(prompts.FromExtensionOptions(*opts))
		m.turnSystemPromptMu.Lock()
		// Init rebuilds the prompt the caller built from the same options: an equal text keeps the caller's string, so the live heap holds one copy of it.
		if text != m.opts.SystemPrompt {
			m.opts.SystemPrompt = text
		}
		m.turnSystemPromptMu.Unlock()
	}
}

// structuredSystemPrompt reports whether the prompt is built from SystemPromptOptions. A caller that supplied no tool metadata owns an opaque prompt string.
func (m *InteractiveMode) structuredSystemPrompt() bool {
	return m.opts.SystemPromptOptions.ToolSnippets != nil || m.opts.SystemPromptOptions.ToolGuidelines != nil
}

// currentSystemPromptOptions returns the stored base construction inputs without changing command edits. Tool activation and resource reload replace the object; per-turn overrides do not.
func (m *InteractiveMode) currentSystemPromptOptions() *extension.BuildSystemPromptOptions {
	if opts := m.baseSystemPromptOptions.Load(); opts != nil {
		return opts
	}
	opts := new(extension.NormalizeBuildSystemPromptOptions(m.opts.SystemPromptOptions))
	if opts.Cwd == "" {
		opts.Cwd = m.opts.CWD
	}
	if m.baseSystemPromptOptions.CompareAndSwap(nil, opts) {
		return opts
	}
	return m.baseSystemPromptOptions.Load()
}

func (m *InteractiveMode) setTurnSystemPrompt(prompt string) {
	m.turnSystemPromptMu.Lock()
	defer m.turnSystemPromptMu.Unlock()
	m.turnSystemPrompt = prompt
	m.hasTurnSystemPrompt = true
}

func (m *InteractiveMode) clearTurnSystemPrompt() {
	m.turnSystemPromptMu.Lock()
	defer m.turnSystemPromptMu.Unlock()
	m.turnSystemPrompt = ""
	m.hasTurnSystemPrompt = false
}

// NewInteractiveMode creates an interactive session over the runtime host that created its Session, as Pi's
// constructor(runtimeHost, options = {}) does. A non-nil runtimeHost owns Session replacement: new, resume, fork, clone
// and import build the destination Session through its factory, and options.ReplacementResources supplies the
// destination build's options. A nil runtimeHost replaces the Session in place.
//
// upstream: packages/coding-agent/src/modes/interactive/interactive-mode.ts:608
func NewInteractiveMode(runtimeHost InteractiveRuntime, options InteractiveModeOptions) *InteractiveMode {
	opts := options
	if opts.CWD == "" {
		opts.CWD, _ = os.Getwd()
	}
	if opts.AgentDir == "" {
		opts.AgentDir = DefaultAgentDir()
	}
	// Mirrors the upstream InteractiveMode constructor's
	// setCapabilityOverrides(settingsManager.getTerminalCapabilityOverrides()).
	tui.SetCapabilityOverrides(opts.Settings.GetTerminalCapabilityOverrides())
	// pig divergence (D624): terminal.screenWriter is applied here, once, before a renderer exists and so before the alternate screen is entered; a settings change or a reload acts at the next start. The merged settings carry the global file's value, because a project file cannot set the key.
	tui.SetScreenWriter(opts.Settings.GetTerminalScreenWriter() == TerminalScreenWriterWriter)
	ensurePngTranscoder(nil)
	// Pi's constructor uses options.tuiMode ?? settingsManager.getTuiMode().
	if opts.TuiMode == "" {
		opts.TuiMode = string((&SettingsManager{merged: opts.Settings}).GetTuiMode())
	}

	m := &InteractiveMode{
		autoTrustOnReloadCwd: opts.AutoTrustOnReloadCwd,
		runtimeHost:          runtimeHost,
		opts:                 opts,
		isIdle:               true,
		resourceSourceInfo:   map[string]ResourceSourceInfo{},
		extensionWarnings:    opts.ExtensionWarnings,
		toolByID:             make(map[string]*tui.ToolExecutionComponent),
		toolStarts:           make(map[string]time.Time),
		uiTaskCh:             make(chan func(), 64),
		extensionErrorWakeCh: make(chan struct{}, 1),
		pendingArgs:          make(map[int]*pendingToolArg),
		workingVisible:       true,
		spinnerIntervalCh:    make(chan time.Duration, 1),
		spinnerWakeCh:        make(chan struct{}, 1),
		spinnerParkCh:        make(chan spinnerPark, 1),
		outputPad:            int(opts.Settings.GetOutputPad()),
		installChanges:       installchange.Default(),
	}
	if opts.InitialThemeSetting != nil {
		setting := *opts.InitialThemeSetting
		m.themeState.currentThemeSetting.Store(&setting)
	}
	if opts.ProgramResumeToken != "" {
		m.programResume = NewProgramResumeReporter(
			opts.ProgramResumeToken,
			func() tui.Terminal {
				if m.tuiInst == nil {
					return nil
				}
				return m.tuiInst.Terminal()
			},
			m.programResumeCommand,
		)
	}
	return m
}

func (m *InteractiveMode) newSessionManager() *SessionManager {
	customDir := m.opts.SessionDir
	cwd := m.opts.CWD
	if sess := m.currentSession(); sess != nil {
		cwd = sess.CWD()
		if sess.IsPersisted() {
			customDir = sess.GetCustomSessionDir()
		}
	}
	if customDir != "" {
		return NewSessionManagerWithDir(cwd, customDir)
	}
	return NewSessionManager(cwd)
}

// currentSession returns the live on-disk session, owned by the SessionHandle.
// It is the single source of truth: a /new, /clone, or /resume swap calls
// SessionHandle.ReplaceInner, and both this accessor and the agent's
// persistence hook read the same underlying coding.Session.inner, so the
// displayed session and the persistence target are always identical.
func (m *InteractiveMode) currentSession() *Session {
	if m.opts.SessionHandle == nil {
		return nil
	}
	return m.opts.SessionHandle.Inner()
}

// quoteIfNeeded shell-quotes a value only when it contains characters
// outside the safe set. Mirrors upstream quoteIfNeeded
// (interactive-mode.ts:198).
func quoteIfNeeded(value string) string {
	if value != "" && !quoteUnsafeRE.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

var quoteUnsafeRE = lazyregexp.New(`[^a-zA-Z0-9_\-./~:@]`)

// resumeCommandSession is the SessionManager state read when formatting a resume command.
type resumeCommandSession struct {
	programName      string
	persisted        bool
	sessionFile      string
	sessionID        string
	sessionDir       string
	customSessionDir string
}

// getResumeArgs returns the argv that opens the session in a new process, or nil while the session has no file to open.
// Ports packages/coding-agent/src/modes/interactive/interactive-mode.ts getResumeArgs (Pi 9063e9d1f0, #12702).
func getResumeArgs(sessionManager resumeCommandSession) []string {
	if !sessionManager.persisted || sessionManager.sessionFile == "" {
		return nil
	}
	//perf:ok cold session-switch/exit resume check, matching Pi getResumeArgs fs.existsSync(sessionFile); never runs on render or input hot paths
	if _, err := os.Stat(sessionManager.sessionFile); err != nil {
		return nil
	}
	program := sessionManager.programName
	if program == "" {
		program = AppName
	}
	args := []string{program}
	if !UsesDefaultAgentDir() {
		agentDir := AgentDir()
		if abs, err := filepath.Abs(agentDir); err == nil {
			agentDir = abs
		}
		args = append(args, "--agent-dir", agentDir)
	}
	if sessionManager.customSessionDir != "" {
		args = append(args, "--session-dir", sessionManager.customSessionDir)
	}
	// An ID only finds files in the session directory; a file opened from elsewhere is resumed by its path.
	dir := sessionManager.sessionDir
	if dir == "" {
		dir = sessionManager.customSessionDir
	}
	inSessionDir := dir != "" && pathsEqual(filepath.Dir(sessionManager.sessionFile), dir)
	sessionArg := sessionManager.sessionFile
	if inSessionDir {
		sessionArg = sessionManager.sessionID
	}
	args = append(args, "--session", sessionArg)
	return args
}

// formatResumeCommand returns the resume command as shell text for the user to copy, or "" for non-TTY output, in-memory sessions, or an absent session file.
// Ports packages/coding-agent/src/modes/interactive/interactive-mode.ts formatResumeCommand (Pi cf419553da).
func formatResumeCommand(sessionManager resumeCommandSession, stdoutIsTTY bool) string {
	if !stdoutIsTTY {
		return ""
	}
	args := getResumeArgs(sessionManager)
	if len(args) == 0 {
		return ""
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = quoteIfNeeded(arg)
	}
	return strings.Join(quoted, " ")
}

// resumeCommand formats a session ID (or file path when outside sessionDir) and optional custom directory only when the session file exists.
func resumeCommand(sessionPath, sessionID, sessionDir string, includeSessionDir bool) string {
	customDir := ""
	if includeSessionDir {
		customDir = sessionDir
	}
	effectiveDir := sessionDir
	if effectiveDir == "" && sessionPath != "" {
		effectiveDir = filepath.Dir(sessionPath)
	}
	return formatResumeCommand(resumeCommandSession{
		persisted:        sessionPath != "",
		sessionFile:      sessionPath,
		sessionID:        sessionID,
		sessionDir:       effectiveDir,
		customSessionDir: customDir,
	}, true)
}

var stdoutIsTTY = func() bool { return term.IsTerminal(int(os.Stdout.Fd())) }

// printResumeHint writes the resume command after the terminal is restored on an interactive quit, only for a persisted session with an existing file and TTY stdout.
func (m *InteractiveMode) printResumeHint() {
	if m.interruptExiting.Load() {
		return
	}
	// pig additive (D91): Pi has no frontend member. A frontend that drew this run owns its exit screen, and the
	// frontend contract has no exit text path, so the host writes nothing after it. leaveFrontend clears surface,
	// so a run that fell back to the ANSI renderer prints the hint as Pi does.
	if m.surface != nil {
		return
	}
	cmd := m.resumeHintCommand()
	if cmd == "" {
		return
	}
	// upstream: interactive-mode.ts `${chalk.dim("To resume this session:")}\n${resumeCommand}\n`: the command on its own line (#12237), dim only at a nonzero chalk level.
	label := "To resume this session:"
	if chalkModifiersEnabled() {
		label = ChalkApply("\x1b[2m", "\x1b[22m", label)
	}
	_, _ = fmt.Printf("%s\n%s\n", label, cmd)
}

// Run renders the initial editor and footer even with quiet startup, then blocks in the interactive loop until the user exits.
func (m *InteractiveMode) Run(ctx context.Context) (err error) {
	// After Run returns nothing services owner tasks, so a runtime closed later resets the UI in place.
	defer m.runEnded.end()
	// pig additive (D102): Pi leaves no trace when input ends or fails. Registered before the crash handler below so it
	// sees the error that handler returns; a crash has its own record.
	defer func() {
		if err != nil && !errors.Is(err, ErrInteractiveCrashed) {
			RecordEnding(m.opts.AgentDir, interactiveExitReason(err))
		}
	}()
	// Registered before the deferred TUI teardown so it runs last, after the terminal has been restored. Mirrors
	// upstream's uncaughtException handler.
	defer func() {
		if value := recover(); value != nil {
			m.uncaughtCrash(value, debug.Stack(), os.Stderr)
			err = ErrInteractiveCrashed
		}
	}()
	defer SetUncaughtGoroutineHandler(m.uncaughtOffLoop)()
	// Runs first on return, before the handlers above: Stop is upstream's stop(), which run() reaches through shutdown() or handleFatalRuntimeError.
	defer func() { err = errors.Join(err, m.stopRun()) }()
	defer m.closeViewEndpoint()
	if err := m.Init(ctx); err != nil {
		return m.startupEndError(ctx, err)
	}
	return m.run(ctx)
}

// startupEndError is the result of a Run whose startup failed with err. A SIGTERM or SIGHUP that arrives while startup runs is disposed by the signal's
// goroutine (ShutdownFromSignal) before main cancels the root context, and the startup step it interrupts (the terminal colors, an awaited handler, an
// owner-loop step of the bind) then reports the cancellation. That is the end of a session that shut down, which Pi's shutdown({ fromSignal }) ends with
// process.exit(0) whatever init() is awaiting (interactive-mode.ts:4483-4494); main reports an error from Run as "Error: ..." with status 1.
func (m *InteractiveMode) startupEndError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && ctx.Err() != nil && m.signalShutdownDone.Load() {
		return nil
	}
	return err
}

// startupMark is the optional startup timing hook, a no-op when unset.
func (m *InteractiveMode) startupMark() func(string) {
	if m.opts.StartupMark == nil {
		return func(string) {}
	}
	return m.opts.StartupMark
}

// Init is upstream's init(): it builds the terminal UI, binds the session, emits session_start and renders the startup transcript. It returns
// nil without work once initialized. A failure leaves the teardowns registered so far for Stop. The caller owns Stop; Run calls both.
func (m *InteractiveMode) Init(ctx context.Context) (err error) {
	if m.isInitialized {
		return nil
	}
	m.runEnded.begin()
	m.runCtx = ctx
	// SIGINT is taken before anything draws, as Pi's init() registers its signal handlers first (interactive-mode.ts:974-977): a screen on the
	// terminal means the handler is in place. Installed after the first render, a SIGINT sent to a session that had already drawn got Go's
	// default action: the process died by the signal with no exit.log line.
	// Upstream registers no general SIGINT handler, so an external SIGINT
	// terminates pi (interactive-mode.ts registers SIGTERM, plus SIGHUP off
	// win32, and takes SIGINT only to ignore it while suspended). Terminate
	// too, but hand the terminal back first: Node's default handler does not,
	// so `kill -INT` leaves pi's user with ISIG off and a dead Ctrl+C at the
	// shell. Ctrl+C itself never arrives here, because pig holds the terminal
	// in raw mode and the keymap consumes \x03.
	intCh := make(chan os.Signal, 1)
	signal.Notify(intCh, syscall.SIGINT)
	m.onStop(func() error { signal.Stop(intCh); return nil })
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-intCh:
				m.handleInterruptSignal()
			}
		}
	}()

	removeWriteErrorHandler := m.exitOnDeadTerminalWrite()
	m.onStop(func() error { removeWriteErrorHandler(); return nil })
	removeClipboardOrder := m.orderClipboardWrites()
	m.onStop(func() error { removeClipboardOrder(); return nil })
	m.backgroundCtx, m.backgroundCancel = context.WithCancel(ctx)
	m.onStop(func() error {
		m.backgroundCancel()
		m.disposeArminComponents()
		m.disposeLogoAnimation()
		m.disposeMarkdownBlocks()
		m.backgroundTasks.Wait()
		m.userBashTasks = nil
		m.backgroundCtx = nil
		return nil
	})
	// Pi's init() prepares the changelog data right after registering the signal handlers, so a first start or an update records the version before the
	// model scope notice, the UI and the extensions (interactive-mode.ts:976-981).
	m.changelogEntries = m.getChangelogForDisplay()
	m.extensionChangelogUpdates = m.getExtensionChangelogUpdates()
	mark := m.startupMark()
	m.initStartupTheme()
	mark("theme-detected")
	// Fullscreen renders on the alternate screen, so stdout text would stay in the shell after exit; its header shows the notice.
	if m.opts.TuiMode != "fullscreen" {
		if notice := m.getModelScopeNotice(); notice != "" {
			tui.WriteToTerminal(os.Stdout, notice+"\n")
		}
	}

	// Set up TUI. Fullscreen mode uses the alternate-screen renderer; both
	// satisfy tui.Renderer so the rest of the driver is renderer-agnostic.
	// createInteractiveTui owns renderer construction plus the owner-loop-scoped
	// lifetime of the fullscreen tick seam, storing the cleanup on m; teardown
	// runs the current renderer's cleanup on every Run return (so a future live
	// renderer swap tears down the replacement, not this initial closure).
	m.createInteractiveTui(ctx)
	m.onStop(func() error { m.teardownCurrentTui(); return nil })
	m.tuiInst.SetShowHardwareCursor(m.opts.Settings.GetShowHardwareCursor())
	m.tuiInst.SetClearOnShrink(m.opts.Settings.GetClearOnShrink())
	m.installRenderDispatcher()
	themeWatcher := m.startThemeWatcher(ctx)
	m.onStop(func() error { themeWatcher.Close(); return nil })
	m.tuiInst.SetOverlayCommandDispatcher(func(command func()) {
		m.runOnMain(m.runCtx, command)
	})
	// Install the SIGCONT handler before the renderer takes the terminal, as Pi's
	// setSuspendSignalHandler runs immediately before ui.start() (interactive-mode.ts:1041-1043).
	// tui activates the OS listener only once the renderer starts (ownsTerminal) and clears it at stop.
	stopContinue := m.installContinueHandler(m.backgroundCtx)
	m.onStop(func() error { stopContinue(); return nil })
	mark("pre-raw-mode")
	m.holdProgramStatusForFrontend()
	// A frontend may draw instead of the fullscreen renderer, on its own terminal: the alternate screen is entered once it declined (below).
	restore, drain, err := m.startTerminal(m.altScreen != nil && m.opts.Frontend == nil)
	if err != nil {
		// Entering raw mode on a terminal that went away (setRawMode EIO or ENOTTY) is not a crash.
		m.exitIfDeadTerminal(err)
		return fmt.Errorf("interactive: raw mode: %w", err)
	}
	m.onStop(func() error {
		if m.rawRestore != nil {
			m.rawRestore()
		}
		return nil
	})
	mark("raw-mode-entered")
	m.rawRestore = restore
	m.rawDrain = drain
	if startupTerminalArmedHook != nil {
		startupTerminalArmedHook()
	}
	m.openFrontend()
	if m.opts.Frontend != nil && m.surface == nil && m.altScreen != nil {
		// The frontend declined: the fullscreen renderer draws, and the terminal starts again on its screen.
		if err := m.restartTerminal(); err != nil {
			return fmt.Errorf("interactive: raw mode: %w", err)
		}
	}
	m.tuiInst.HideCursor()
	// Centralized, idempotent renderer teardown runs before the deferred cursor and cooked-mode restoration on normal quit or graceful signal shutdown. A dead-terminal emergency exits without unwinding these terminal writes.
	m.onStop(func() error { m.stopInteractiveTui(); return nil })

	// Clear screen
	// Inline-flow rendering: do NOT clear the screen. The first call to
	// tui.Render() will emit our chat using `\r\n` so the user's pre-
	// pig shell history (motd, last command output) stays put above us
	// and our content scrolls into the same scrollback as a normal
	// shell session.

	// Build the shared header before extensions bind so session_start handlers
	// replace an already-mounted built-in identity.
	// extHeader/extFooter invalidate through m.repaintSpecialLines: the owner
	// loop paints through m.renderNow, which resolves m.tuiInst under
	// rendererMu at call time. A live tui-mode switch (switchTuiMode)
	// that replaces the renderer repaints through the new one, and the RLock keeps
	// an invalidation from racing the swap or hitting a stopped renderer. An
	// extension host goroutine's invalidation only requests a frame (m.requestRender),
	// because only the owner loop may render the component tree.
	m.keybindings = NewKeybindingsManager(m.opts.AgentDir)
	if len(m.opts.KeybindingDefaults) > 0 {
		m.keybindings.SetPigletDefaults(m.opts.KeybindingDefaults)
	}
	m.publishExtensionKeybindings()
	m.extHeader = newSpecialLinesComponent(m.repaintSpecialLines)
	m.startupHeaderPending = true
	m.loadedResourcesContainer = tui.NewContainer()
	m.chatContainer = tui.NewContainer()
	m.extFooter = newSpecialLinesComponent(m.repaintSpecialLines)
	mark("tui-layout-built")
	editorPaddingX, autocompleteMaxVisible := m.opts.Settings.GetEditorPaddingX(), m.opts.Settings.GetAutocompleteMaxVisible()
	m.editor = NewEditorWithOptions(CustomEditorOptions{UI: m.tuiInst, PaddingX: &editorPaddingX, AutocompleteMaxVisible: &autocompleteMaxVisible, EmbedWorkingStatus: true})
	m.bindEditorSnapshot()
	m.onStop(func() error { m.clearStatusIndicator(""); return nil })
	m.editorContainer = tui.NewContainer()
	m.editorContainer.Add(m.editor)
	m.tuiInst.SetFocus(m.editor)
	m.inputHold = make(chan struct{})
	m.startTerminalInput(ctx, os.Stdin)
	m.programStatusReporter().Report()
	m.onStop(m.stopTerminalInput)
	m.beginStartupSubmitWindow()
	// Run the @-file fd search off the input thread so a deep tree walk
	// (e.g. @~/<rare-name>) can't freeze typing. The worker posts its
	// result back here via uiTaskCh so the editor is mutated and rendered
	// only on the main loop, never from the worker goroutine (which would
	// race the lock-free editor state).
	m.editor.SetAsyncApply(func(apply func()) {
		m.postUITask(func() { apply(); m.tuiInst.RequestRender() })
	})
	m.editor.SetAutocompleteTaskOwner(m.backgroundCtx, m.backgroundTasks.Go, m.reportAutocompleteError)
	// No provider yet: Pi's editor has none until bindCurrentSessionExtensions calls setupAutocompleteProvider (interactive-mode.ts:2167); rebindSession installs it.
	m.applyEditorMaxVisible()
	m.statusLine = m.newFooter() // timings rebound after agent constructed
	m.thinkingLevel = m.sessionThinkingLevel()
	m.editor.ThinkingLevel = m.thinkingLevel
	m.statusLine.SetCwd(m.opts.CWD)
	// Set auto-compact indicator from settings (nil == true default).
	autoCompact := m.opts.Settings.Compaction == nil ||
		m.opts.Settings.Compaction.Enabled == nil ||
		*m.opts.Settings.Compaction.Enabled
	m.statusLine.SetAutoCompactEnabled(autoCompact)
	// Provider count + subscription indicator for footer.
	// Mirrors upstream updateAvailableProviderCount (interactive-mode.ts:3875).
	m.updateProviderInfo()

	// Warn if Anthropic subscription auth is active. Auth resolution can run
	// commands or refresh credential state, so keep it off the owner loop.
	// Mirrors upstream's intentionally unawaited call at interactive-mode.ts:690.
	m.maybeWarnAboutAnthropicSubscriptionAuthAsync()

	m.statusContainer = tui.NewContainer()
	m.pendingMessagesContainer = tui.NewContainer()
	m.widgetContainer = tui.NewContainer(tui.NewSpacer(1))
	m.mountInteractiveTui(false)
	m.startInteractiveTui()
	mark("tui-started")
	if startupWindowPauseHook != nil {
		startupWindowPauseHook()
	}
	// Pi sets isInitialized once the TUI started (interactive-mode.ts:998-999): a later failure leaves init() done, and stop() tears the TUI down.
	m.isInitialized = true
	m.programStatusReporter().Report()
	m.programResume.Report()
	// Pi's ui.start() only requests the first frame, and init() writes the terminal color query (applyFromSettings()) before the deferred frame runs at `await waitForTerminalColors()`. The header, which bakes theme colors into its text, is built once the query completed or timed out (interactive-mode.ts init(): ui.start(), applyFromSettings(), waitForTerminalColors(), header). The color wait serves the owner loop, so it paints the requested frame: a terminal that answers nothing shows the editor and footer at once and the header after the timeout.
	m.applyThemeFromSettings(ctx)
	m.inputHoldOnce.Do(func() { close(m.inputHold) })
	if err := m.waitForTerminalColors(ctx); err != nil {
		return err
	}
	mark("terminal-colors-ready")
	m.mountStartupHeader()
	// Pi sets up managed tools after the startup header and before extensions, still under handleStartupSubmit; setupEditorSubmitHandler follows (interactive-mode.ts:1017-1028).
	m.ensureManagedTools(ctx, tools.NewToolsManager(m.opts.AgentDir))
	m.endStartupSubmitWindow()
	// A quit the startup keys requested ends init() here; run() then takes the exit before any startup work.
	if m.requestExit.Load() {
		return nil
	}

	// Build slash registry up front so any extension's RegisterCommand
	// can mirror its registration into the registry as it loads.
	m.slashRegistry = NewSlashRegistry()

	// Load file-based prompt templates from <agentDir>/prompts and
	// <cwd>/.pig/prompts. They remain fixed for this Session.
	m.loadPromptTemplates()
	m.reportMissingPromptTemplatePaths()
	if m.opts.ResourceSourceInfoProvider != nil {
		m.resourceSourceInfo = m.opts.ResourceSourceInfoProvider()
	}
	m.publishSlashCommandCatalog()

	// pig-specific: wire subprocess extension UIBridge to the live TUI, and the
	// terminal width to the host, so extensions receive the real width in their
	// ready payload and get width_change notifications on resize. Mirrors
	// upstream where setWidget factory components receive width at render time.
	m.attachSubprocess()
	m.onStop(func() error {
		if m.detachModelRegistry != nil {
			m.detachModelRegistry()
		}
		return nil
	})
	// Registered unconditionally and outside the SubprocessHost guard: the
	// extension-dialog chat cap is derived from terminal height, so it must be
	// recomputed on resize even with no subprocess extensions loaded.
	m.tuiInst.SetOnHeightChange(m.onTerminalHeightChange)

	abortCtx, abortFn := context.WithCancel(ctx)
	m.abortCtx = abortCtx
	m.abortFn = abortFn

	// Set up extension context (caller-supplied if pre-loaded)
	var extCtx *ExtensionContext
	if m.opts.ExtensionContext != nil {
		extCtx = m.opts.ExtensionContext
		// Re-bind abort to this Run even though the caller pre-loaded extensions.
		extCtx.HasUI = true
		extCtx.AbortSignal = abortCtx
		extCtx.AbortFunc = abortFn
		extCtx.IsIdle = m.extensionIsIdle
	} else {
		extCtx = &ExtensionContext{
			HasUI:            true,
			CWD:              m.opts.CWD,
			IsIdle:           m.extensionIsIdle,
			IsProjectTrusted: func() bool { return m.projectTrusted() },
			AbortSignal:      abortCtx,
			AbortFunc:        abortFn,
		}
	}

	m.extCtx = extCtx

	// Wire the extension runner. May be nil; event_bridge.go helpers are nil-safe.
	m.newRunner = m.opts.ExtensionRunner
	m.bindThinkingRuns()
	m.installRuntimeHooks()
	// The rebind owner installs UI/actions before dispatching session_start.

	// Wire agent + on-disk session: the SDK is the source of truth.
	// SessionHandle MUST be supplied by the caller (coding/cli/main.go
	// constructs it via coding.NewSession). This is the F-2 contract
	// post-Chunk F: there is no parallel TUI-only construction path.
	if m.opts.SessionHandle == nil {
		return fmt.Errorf("interactive: SessionHandle is required: construct via coding.NewSession")
	}
	m.setAgent(m.opts.SessionHandle.Agent())
	m.installRunPromptTurnRefresh()
	m.rebuildToolSystemPrompt()
	m.eventCh = m.opts.SessionHandle.Events()
	m.subscribeSessionListener()
	extCtx.Session = m.currentSession()

	m.reconfigureRemoteEditor()

	// pig divergence (D55): ignore Kitty key releases for the debug hotkey.
	m.addKeyPressListener(func(data string) bool {
		return m.tuiInst != nil && m.tuiInst.ConsumeDebugKey(data)
	})

	// Wire steering/follow-up queue modes from settings.
	if sm := m.opts.SettingsManager; sm != nil {
		if mode := sm.GetSteeringMode(); mode != "" {
			m.agent.SetSteeringMode(agent.QueueMode(mode))
		}
		if mode := sm.GetFollowUpMode(); mode != "" {
			m.agent.SetFollowUpMode(agent.QueueMode(mode))
		}
	}

	// Bind the agent's timings recorder to the status line so the
	// elapsed/spinner column reads live from the same source the cost
	// summary does.
	m.statusLine.timings = m.agent.Timings()

	// Pre-populate status-line name from session on resume.
	if n := m.currentSession().GetSessionName(); n != "" {
		m.statusLine.SetName(n)
	}

	// Bind thinking presentation to the Session's effective startup state.
	m.initThinkingLevel()

	m.initScopedModels()

	// Dispatch session_start through the extension runner. The bridge performs
	// the typed event conversion. Terminal input is served during the bind only while a handler runs (bindStartupSession).
	mark("pre-emit-session-start")
	if err := m.bindStartupSession(ctx); err != nil {
		if errors.Is(err, errInteractiveShutdown) {
			return nil
		}
		// Pi's init() awaits the bind, and nothing catches what its setupAutocompleteProvider throws: it is the uncaughtException that ends the process.
		if rejection, ok := errors.AsType[uncaughtError](err); ok {
			panic(rejection)
		}
		return err
	}
	mark("post-emit-session-start")

	// Pi's init() has no render between the bind and renderInitialMessages (interactive-mode.ts:1141-1162): everything the bind changed is asked for with
	// requestRender and painted by the one renderNow at the end of init(). A render here wrote a frame and, with nothing changed since, a bare cursor
	// placement after the next one.
	// Upstream's rebindCurrentSession shows the startup changelog notice after the loaded resources (showStartupNoticesIfNeeded, interactive-mode.ts
	// bindCurrentSessionExtensions), before init() renders the initial messages.
	m.showStartupChangelog(m.changelogEntries, m.extensionChangelogUpdates)

	m.renderInitialMessages()
	// Pi's init() ends with `this.ui.renderNow()` (interactive-mode.ts:1162) after renderInitialMessages and the provider count: the one frame of the
	// startup state. renderNow clears a render a request asked for before it (tui.ts:1025-1031), so the requests the bind made fall into it.
	m.tuiInst.RenderNow()
	m.loadRemainingHighlightLanguages()
	// upstream: interactive-mode.ts run() shows the startup diagnostics, migrated credentials, the models.json error, the model fallback message and the
	// crash notice once init() has returned (:1230-1262): each asks for a render, and the frame that follows is a second one after the startup frame.
	m.showInitNotices()
	m.showCrashNotice()
	if m.frontendStartupWarning != "" {
		m.showWarning(m.frontendStartupWarning)
	}

	return nil
}

// startupChangelog records the changelog version and returns the What's New entries of a fresh session (recordChangelogVersionAndMaybeReportInstall).
// Only a recorded version other than appVersion reads the entries, and then only as far as the entries newer than it extend (parseChangelogNewerThan):
// the first start and a start of the recorded version read nothing, and a recorded version ahead of this build's decodes a few kilobytes.
// pig additive (D92): a Piglet that strips the changelog reads an empty bundle; see changelog_bundle.go.
func startupChangelog(sm *SettingsManager, appVersion string) []ChangelogEntry {
	var newer []ChangelogEntry
	if lastSeen := sm.GetLastChangelogVersion(); lastSeen != "" && lastSeen != appVersion {
		// An unreadable recorded version has nothing to compare with: recordChangelogVersionAndMaybeReportInstall records the current one and shows nothing.
		if last, ok := parseLastSeenVersion(lastSeen); ok {
			var err error
			if newer, err = parseChangelogNewerThan(bundledChangelogReader(), last); err != nil {
				panic("pig: embedded CHANGELOG.md.gz: " + err.Error())
			}
		}
	}
	return recordChangelogVersion(sm, appVersion, newer)
}

// startInitialMessages is run()'s processing of the initial message and initialMessages once the TUI is up: the message is fed through the same handleSubmit
// path the user's keystrokes hit, so transcript rendering, session writes and extension hooks all see it identically, and the positional messages follow it
// one prompt at a time (cli/initial-message.ts; interactive-mode.ts run()).
func (m *InteractiveMode) startInitialMessages(ctx context.Context) {
	if strings.TrimSpace(m.opts.InitialMessage) != "" || len(m.opts.InitialImages) > 0 {
		m.promptLoopSubmit(ctx, m.opts.InitialMessage, m.opts.InitialImages)
	}
	if len(m.opts.InitialMessages) > 0 {
		done := make(chan struct{})
		m.initialMessagesDone = done
		m.backgroundTasks.Go(func() {
			defer close(done)
			m.submitInitialMessages(ctx, m.opts.InitialMessages)
		})
	}
}

// run is upstream's run() after init(): the startup checks, the background refreshes, the signal and resize handlers, the initial messages and
// the input loop.
func (m *InteractiveMode) run(ctx context.Context) error {
	// A quit the startup keys requested ended Init before the session was bound. None of the startup work below may run on it, and the input loop takes the exit.
	if m.requestExit.Load() {
		return m.inputLoop(ctx, os.Stdin)
	}
	mark := m.startupMark()
	// Check tmux keyboard setup asynchronously (mirrors upstream
	// checkTmuxKeyboardSetup, interactive-mode.ts:667-675, 768-818).
	go func() { //portlint:allow golifetime unawaited void checkTmuxKeyboardSetup() in Pi (interactive-mode.ts:667-675); one tmux query, and postUITask drops the warning once the loop exits
		if warning := checkTmuxKeyboardSetup(); warning != "" {
			// appendChatBlock mutates the render tree and Render reads it;
			// both are owned by the main input loop. Post the work there
			// instead of touching the tree from this goroutine, which races
			// the loop's editor/tree access (invalidatable.dirty and the
			// editor's unsynchronized fields).
			m.postUITask(func() { m.showWarning(warning) })
		}
	}()

	// Check for package updates asynchronously. Mirrors upstream
	// checkForPackageUpdates + showPackageUpdateNotification
	// (interactive-mode.ts:660-665, 3449).
	if m.opts.PackageUpdateChecker != nil {
		go func() { //portlint:allow golifetime unawaited checkForPackageUpdates() in Pi (interactive-mode.ts:660-665); the checker takes no context and postUITask drops the result once the loop exits
			updates := m.opts.PackageUpdateChecker()
			m.postUITask(func() { m.finishPackageUpdateCheck(runtime.GOOS, updates) })
		}()
	}

	m.startVersionCheck()

	// Share the interactive catalog refresh with selectors, with independent cancellation for each caller.
	if m.opts.ModelRegistry != nil && ModelNetworkEnabled() {
		m.backgroundTasks.Go(func() {
			// upstream: packages/coding-agent/src/modes/interactive/interactive-mode.ts:run
			refreshCtx, cancel := context.WithTimeout(m.backgroundCtx, 15*time.Second)
			defer cancel()
			if _, err := RefreshModelCatalogs(refreshCtx, m.opts.ModelRegistry); err == nil {
				_ = m.postToMain(m.backgroundCtx, m.updateProviderInfo)
			}
		})
	}

	// Agent events are drained by the inputLoop select (case <-m.eventCh →
	// handleAgentEvent), so they run on the main goroutine single-threaded with
	// keystrokes and posted UI tasks. No separate event-processor goroutine.

	// Start spinner ticker
	go m.tickSpinner(ctx)

	m.startGitBranchWatcher(ctx)

	// Terminal resize re-render. The TUI re-queries term.GetSize on every
	// Render() but renders only fire on input/stream/flash events, so a resize
	// while pig is idle leaves stale-width rules until the next keystroke. Unix
	// drives this from SIGWINCH; Windows (no SIGWINCH) polls the console size.
	// Mirrors upstream `process.stdout.on("resize", ...)`.
	stopResize := m.installResizeHandler(ctx)
	m.onStop(func() error { stopResize(); return nil })

	m.startInitialMessages(ctx)
	mark("interactive-ready")
	m.frontendInputReady()
	return m.inputLoop(ctx, os.Stdin)
}
