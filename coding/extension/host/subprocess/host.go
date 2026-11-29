package subprocess

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension/host/tsruntime"
	"github.com/MichaelKinsy/PiG/internal/codingagent/timings"
	"github.com/MichaelKinsy/PiG/internal/configroot"
	"github.com/MichaelKinsy/PiG/internal/handleryield"
	"github.com/MichaelKinsy/PiG/internal/sortx"

	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
	"github.com/MichaelKinsy/PiG/internal/boundarywire"
	"github.com/MichaelKinsy/PiG/internal/eventwire"
	"github.com/MichaelKinsy/PiG/internal/installchange"
	"github.com/MichaelKinsy/PiG/internal/jsloop"
	"github.com/MichaelKinsy/PiG/internal/linkerexec"
	"github.com/MichaelKinsy/PiG/internal/orderedjson"
	"github.com/MichaelKinsy/PiG/internal/pigsdklock"
	"github.com/MichaelKinsy/PiG/internal/sessionentry"
	"github.com/MichaelKinsy/PiG/internal/toolchain"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
	"github.com/MichaelKinsy/PiG/coding/extension/host/invocation"
	"github.com/MichaelKinsy/PiG/coding/extension/host/runtimecell"
)

// ExtConfig describes a subprocess extension to load.
type ExtConfig struct {
	nodeRecoveryGroup string
	// Name is the extension's identifier (must match the name in register).
	Name string

	// Path is the path to the extension binary. Resolved relative to
	// the extension directory (~/.pig/extensions/) if not absolute.
	// Mutually exclusive with Source.
	Path string

	// Source is the path to the extension source directory (Go module or
	// Rust crate). When set, the host auto-builds before spawning and
	// caches the binary by content hash. Mutually exclusive with Path.
	Source string

	// SourceInfo is the Pi-compatible provenance stamped onto this loaded
	// extension and every command it registers.
	SourceInfo extension.SourceInfo

	// PackageRoot is the root of the package the extension was resolved from (package-manager.ts PathMetadata.packageRoot):
	// a local directory or an installed npm or git package. It is empty for a project or user extension and for a local file
	// source, which belongs to no package root.
	PackageRoot string

	// Enabled controls whether the extension is loaded. Default: true.
	Enabled bool

	// SupervisorConfig overrides crash recovery settings. Zero value uses defaults.
	SupervisorConfig SupervisorConfig

	// Runtime metadata is derived from the conventional source form. These
	// fields drive runtime-cell planning and are not authored configuration.
	RuntimeKind        string
	RuntimeLanguage    string
	SDKName            string
	Isolation          string
	EntrypointKind     string
	ModulePath         string
	Package            string
	Factory            string
	ContentHash        string
	GoWorkspaceModules []string

	selectedPath string
	resolveErr   error
	// fusedRebuiltFrom is the source directory of a member fused into this Piglet Binary that runs as a subprocess because its
	// source changed (see resolveFused).
	fusedRebuiltFrom string
	// sourceCheck is set when this package derived ContentHash from the source files: it reports an error once they no longer hash
	// to it. A cell build runs it before it publishes (see fillContentHash).
	sourceCheck func() error
	// identity is the extension identity when Name is a host key made unique
	// for a second copy of the same extension from another path.
	identity string
}

// acceptsRegisteredName reports whether a registration names this config:
// its host key, or the identity it was disambiguated from.
func (c ExtConfig) acceptsRegisteredName(name string) bool {
	return name == c.Name || (c.identity != "" && name == c.identity)
}

// DisambiguateIdentities gives each later copy of an extension identity from a
// different path its own host key ("ask:2", "ask:3", ...). Upstream identifies
// an extension by its path, so copies from two Packages both load; the host
// keys its registry by name, so the copies need distinct keys. LoadAll applies
// it to the configs it receives. A caller that loads configs one host at a time
// applies it to the whole set first, so every copy keeps its own key.
func DisambiguateIdentities(configs []ExtConfig) []ExtConfig {
	counts := make(map[string]int, len(configs))
	for _, config := range configs {
		counts[config.Name]++
	}
	if len(counts) == len(configs) {
		return configs
	}
	out := slices.Clone(configs)
	taken := make(map[string]struct{}, len(configs))
	for _, config := range configs {
		taken[config.Name] = struct{}{}
	}
	seen := make(map[string]int, len(configs))
	for i := range out {
		name := out[i].Name
		seen[name]++
		if seen[name] == 1 {
			continue
		}
		key := name
		for suffix := seen[name]; ; suffix++ {
			key = fmt.Sprintf("%s:%d", name, suffix)
			if _, exists := taken[key]; !exists {
				break
			}
		}
		taken[key] = struct{}{}
		out[i].identity = name
		out[i].Name = key
	}
	return out
}

// UnresolvedExtConfig returns a config for an extension path whose source did
// not resolve. It stays enabled, so every consumer that selects enabled
// extensions sees the attempt, but the host never plans or starts it: LoadAll
// returns err as an ExtensionLoadError and Reload records it in
// ReloadReport.Issues, as upstream loadExtensions records a failed extension
// beside the ones it loaded.
func UnresolvedExtConfig(path string, err error) ExtConfig {
	return ExtConfig{Name: path, Enabled: true, selectedPath: path, resolveErr: err}
}

// SelectedAs returns c reporting path as its configured extension path in load
// errors and reload issues. Discovery uses it when an entry file such as
// <dir>/index.js selects its directory, since upstream names the entry file.
func (c ExtConfig) SelectedAs(path string) ExtConfig {
	c.selectedPath = path
	return c
}

// ResolveError returns the source resolution failure of an
// UnresolvedExtConfig, or nil.
func (c ExtConfig) ResolveError() error {
	return c.resolveErr
}

// ExtensionLoadError is one extension that failed to load. Path is the
// configured extension path.
type ExtensionLoadError struct {
	Name  string
	Path  string
	Err   error
	fused bool
}

func (e *ExtensionLoadError) Error() string {
	if e.fused {
		return fmt.Sprintf("extension %q (fused): %v", e.Name, e.Err)
	}
	return fmt.Sprintf("extension %q: %v", e.Name, e.Err)
}

func (e *ExtensionLoadError) Unwrap() error {
	return e.Err
}

func unresolvedLoadErrors(configs []ExtConfig) []error {
	var errs []error
	for _, config := range configs {
		if config.resolveErr != nil {
			errs = append(errs, &ExtensionLoadError{Name: config.Name, Path: config.selectedPath, Err: config.resolveErr})
		}
	}
	return errs
}

func prependUniquePath(first, existing string) string {
	return prependUniquePathForGOOS(runtime.GOOS, first, existing)
}

func prependUniquePathForGOOS(goos, first, existing string) string {
	separator := os.PathListSeparator
	if goos == "windows" {
		separator = ';'
	}
	seen := make(map[string]struct{})
	paths := make([]string, 0)
	for _, value := range append([]string{first}, strings.Split(existing, string(separator))...) {
		if value == "" {
			continue
		}
		clean := filepath.Clean(value)
		if goos == "windows" {
			clean = strings.ToLower(clean)
		}
		if _, duplicate := seen[clean]; duplicate {
			continue
		}
		seen[clean] = struct{}{}
		paths = append(paths, value)
	}
	return strings.Join(paths, string(separator))
}

func envHasKey(value, key string) bool {
	name, _, ok := strings.Cut(value, "=")
	return ok && strings.EqualFold(name, key)
}

// extensionSourcePaths returns the loaded extension's path and resolved path:
// the path it was selected from, not a built executable, as upstream's
// createExtension(extensionPath, resolvedPath). ExtensionError, bug reports and
// extension listings show these.
func extensionSourcePaths(config ExtConfig) (path, resolvedPath string) {
	path = config.selectedPath
	if path == "" {
		path = config.Source
	}
	if path == "" {
		path = config.Path
	}
	resolvedPath = path
	// A `builtin:<name>` path names no file (source-info.ts BUILTIN_PATH_PREFIX): a fused member selected by one keeps it as its resolved path.
	if absolute, err := filepath.Abs(path); err == nil && path != "" && !strings.HasPrefix(path, "builtin:") {
		resolvedPath = absolute
	}
	return path, resolvedPath
}

// registeredIdentityMismatch is the load error for an extension whose register frame names an identity other than the one its selection gave it, isolated or packed.
func registeredIdentityMismatch(config ExtConfig, registered string) *LoadError {
	return newLoadError(config.Name, "register", "name_mismatch", fmt.Errorf(
		"selected identity %q does not match registered identity %q for source %s; a direct directory must be renamed/reselected under %q, or selected through a Package/Piglet declaration with that exact member identity",
		config.Name, registered, extConfigOrigin(config), registered,
	))
}

func extConfigOrigin(config ExtConfig) string {
	if config.selectedPath != "" {
		return config.selectedPath
	}
	if config.Source != "" {
		return config.Source
	}
	if config.Path != "" {
		return config.Path
	}
	return "<unknown>"
}

// Host manages all subprocess extensions. It spawns binaries, manages
// connections, handles the register handshake, and produces
// [extension.Extension] structs suitable for feeding to [inproc.Runner].
//
// pig-specific: no upstream equivalent.
type Host struct {
	// cells is the registry of cell processes shared with other Hosts, and group this Host's ready.group in it; both are unset for a Host that shares no cells. pig additive (D232): Host.ShareCells.
	cells *CellRegistry
	group string
	// slotCalls keeps UI replacements in the order the extensions sent them (runSlotCall).
	slotCalls          pendingSlotCalls
	toolRegistrationMu sync.Mutex
	mu                 sync.Mutex
	exts               map[string]*managedExt
	// lingering holds the removed generations that keep their process because they still own a provider, a bridged OAuth login or a virtual model (lingerRemoved). Guarded by mu.
	lingering map[*managedExt]struct{}
	xref      xrefHub
	// providerConfigRefs maps a provider to the xref of its effective registered configuration root in the owning Node realm.
	providerConfigRefs map[string]providerConfigRef
	// configRefreshes holds the publish callback of each running config-form refreshModels request (providerRefreshModels), keyed by connection and request.
	configRefreshes sync.Map
	eventBus        hostEventBus
	// loopTurns holds each forwarded loop turn until every recipient took it (forwardLoopTurned).
	loopTurns loopTurns
	// childSessions holds the child agent sessions each connection created (child_session.go).
	childSessions childSessionTable
	// timerTurns holds the calls an extension runtime marks as made by a timer or an immediate until Pi's loop would run them (SetTimerTurns); nil holds nothing.
	timerTurns atomic.Pointer[jsloop.Turns]
	// nested tracks executeTool calls in flight (host_extension_api.go).
	nested nestedCalls
	// sessionGraphObjects holds the session graph objects each connection built; sessionGraphBackend serves them (session_graph.go).
	sessionGraphObjects sessionGraphTable
	// typeEngines holds the TypeBox engine session of each connection; its parked Value walks end with it (type_engine.go).
	typeEngines         typeEngineTable
	sessionGraphMu      sync.Mutex
	sessionGraphBackend SessionGraphBackend
	// runSignals numbers the active run's signal and watches it for its abort (run_signal.go).
	runSignals runSignals
	// messageUpdateShare is the message_update payload every extension of the host shares while the partial has not published (message_update_delta.go).
	messageUpdateShare messageUpdateShare
	// virtualModelOwners names the extension whose definition the runtime holds for each virtual model: the last one that registered it. Guarded by mu.
	virtualModelOwners map[VirtualModelRef]*managedExt
	// loadOrder ranks extension names by their position in the configured
	// extension list, so Extensions reports them in load order as upstream
	// does.
	loadOrder map[string]int
	// configSourceInfo is each configured extension's SourceInfo by name.
	// Packed cells start their members from cell descriptors, not the
	// configs, so buildExtension reads the provenance back from here.
	configSourceInfo map[string]extension.SourceInfo
	// configSelectedPath preserves the authored extension path for packed and isolated members.
	configSelectedPath map[string]string
	// embeddedCells is the immutable source-free cell set supplied by a Piglet
	// Binary. Reload reconstructs these cells alongside source extensions.
	embeddedCells []EmbeddedCell

	// sessionLogSubs names the extensions that have read the session log and so
	// receive it. Guarded by mu.
	sessionLogSubs map[string]struct{}

	cwd       string
	mode      string   // run mode: tui|rpc|json|print, sent in ReadyPayload (ctx.mode)
	hostInfo  HostInfo // getAgentDir, CONFIG_DIR_NAME and VERSION, sent to extension processes in PIG_EXT_HOST_INFO
	fusedLog  fusedExtLog
	socketDir string

	// harnessBinary and harnessArgs are the executable and command-line
	// arguments of the process this Host runs in. A Node extension sees them
	// the way a Pi extension sees Pi's: process.argv[1] is a harness entry
	// that runs harnessBinary, followed by harnessArgs (harness_identity.go).
	harnessBinary   string
	harnessArgs     []string
	harnessArgvOnce sync.Once
	harnessArgvPath string
	harnessArgvErr  error

	// sockRuntime is a per-Host directory holding this instance's extension
	// sockets, created lazily under socketDir. Isolating sockets per Host keeps
	// parallel Pig instances (same user, same extensions) from computing the same
	// socket path and deleting each other's live sockets. Removed on Shutdown.
	//
	// Creating, allocating from and removing the directory are one state machine
	// (not created, created, removed) under sockMu. After removal every allocation
	// refuses with errSockRuntimeRemoved: a path inside the deleted directory is
	// never handed out.
	sockMu         sync.Mutex
	sockRuntimeDir string
	sockRuntimeErr error
	sockRemoved    bool

	// sockSeq counts the socket paths this Host has handed out (newSocketPath).
	sockSeq atomic.Uint32

	// shuttingDown is set when Shutdown is called. Crash handlers check
	// this to suppress "connection closed" noise during normal exit.
	shuttingDown atomic.Bool

	// waitDelay is how long a stopped extension process's output pipes get to drain, and how long TerminateProcesses waits for the processes it killed; zero is processWaitDelay. Tests shorten it.
	waitDelay time.Duration

	// builder handles auto-compilation of source-based extensions.
	builder *Builder

	// A successful Node preflight is stable for this Host's environment and
	// applies to every Node extension it starts.
	nodeRuntimeMu    sync.Mutex
	nodeRuntimeReady bool
	tsRuntimes       typeScriptRuntimes

	// uiBridge handles extension→host UI calls and widget pushes.
	uiBridge *UIBridge
	// earlyBridge answers the load-time model stream of a Host that has no UI bridge, see SetEarlyModelStream.
	earlyBridge     *UIBridge
	earlyBridgeOnce sync.Once

	// staleMessage, once set, makes the Host reject every extension→host call with that message.
	staleMessage atomic.Pointer[string]

	// superseded holds the generations a running Reload replaces, from the point Pi's reload has invalidated the old runner until Reload returns (supersedeGenerations); nil at any other time. The map is not modified once stored. It is the reload's state, not a generation's: a generation that is still registered when the reload has returned is not in it, whatever the reload did.
	superseded atomic.Pointer[map[*managedExt]struct{}]

	// replacementHost resolves the host of the Session that replaces this host's Session, for withSession callbacks.
	replacementHost atomic.Pointer[func() *Host]

	// onCall is called when an extension sends a fire-and-forget call
	// (e.g. ui.notify). Set by the host wiring layer.
	onCall func(extName string, call *CallPayload) (*CallResultPayload, error)

	// inboundObserver, when set, sees every frame an extension sends (see
	// SetInboundObserver).
	inboundObserver func(extName string, env *Envelope)
	// outboundObserver, when set, sees every frame the host writes to an extension (see SetOutboundObserver).
	outboundObserver func(extName string, frame []byte)

	// onCrash is called when an extension process exits unexpectedly.
	// The callback receives the extension name and the supervisor's decision
	// (delay before restart, or error if circuit breaker tripped). The wiring
	// layer sets it again on every reload while connection and recovery
	// goroutines read it.
	onCrash atomic.Pointer[func(name string, delay time.Duration, disabled bool, reason string)]

	// configLoader supplies the authoritative normalized startup resolver for
	// Reload. Startup and reload must use the same extension inputs.
	configLoader func() ([]ExtConfig, error)

	providerRuntime       *extension.ExtensionRuntime
	nativeProviders       map[*Conn]map[string]*nativeProviderProxy
	nativeProviderHandles map[string]*nativeProviderProxy

	// oauthLoginSessions holds the in-flight OAuth login callbacks per extension
	// name so the oauth.cb.* calls an extension issues during login route back
	// to the host UI callbacks the bridged provider published.
	oauthLoginMu       sync.Mutex
	oauthLoginSessions map[string]oauthLoginSession

	// toolRenderersResolved is the mode's callback for an answered tool renderer resolution; toolRendererResolutions
	// drains the resolution requests at Shutdown. toolRendererResolutionsClosed, guarded by toolRendererResolutionsMu,
	// stops new requests once Shutdown waits for them.
	toolRenderersResolved         atomic.Pointer[func(string)]
	toolRendererResolutionsMu     sync.Mutex
	toolRendererResolutionsClosed bool
	toolRendererResolutions       sync.WaitGroup

	// transitionMu serializes startup, explicit reload and crash recovery. Node recovery owns a cancellable host lifetime and drains before Shutdown returns.
	transitionMu    sync.Mutex
	recoveryContext context.Context
	recoveryCancel  context.CancelFunc
	nodeFaults      map[string]string
	// nativeFaults names the packed Go or Lisp members whose own code ended a shared process, with the reason: they run isolated from then on. transitionMu owns it.
	nativeFaults map[string]string
	nodeGroups   map[string]string
	nodeCrashes  map[string]int

	// quarantinedCells records packed cells that crashed; PlanCells fissions a
	// quarantined key back to isolated subprocesses.
	quarantinedCells map[string]string
	// packedCellSupervisors gives each packed cell key the same crash-loop
	// circuit breaker (Supervisor, DefaultSupervisorConfig) every isolated
	// extension and every packed member already has, so a Node (or Go/Rust/
	// Python) cell that keeps crashing stays isolated instead of an explicit
	// Reload endlessly re-packing and re-crashing it (CNC-002). It is
	// host-scoped, not managedExt-scoped, because it must survive the
	// managedExt churn a repack causes. Guarded by packedCellSupervisorsMu,
	// not h.mu, so quarantinePackedCellGeneration can call RecordCrash while
	// holding h.mu for its own atomic generation check (h.mu is not
	// reentrant).
	packedCellSupervisors   map[string]*Supervisor
	packedCellSupervisorsMu sync.Mutex
	// packedCellGeneration counts, per packed cell key, how many processes
	// have ever been spawned for that key (nextPackedCellGeneration). Each
	// packedProcessState records the generation it claimed when spawned;
	// watchPackedProcess only quarantines on a crash report whose generation
	// is still the latest claimed for that key, so an async report for an
	// already-superseded process (a later Reload already started a fresh
	// process under the same content-derived key) cannot tear the new one
	// down (CNC-002).
	packedCellGeneration map[string]int
	// packedProcesses records every packed cell key this Host has ever
	// spawned a process for (startGoPackedCell). Reload's
	// armPackedProcessGenerations (CNC-002) reads its keys to bump each
	// one's packedCellGeneration up front, even after
	// quarantinePackedCellGeneration/disablePackedMember have already
	// removed that process's managedExts from h.exts (which normally
	// happens well before an explicit Reload, since per-extension crash
	// detection is independent of and typically faster than the
	// packed-process-level watcher).
	packedProcesses map[string]*packedProcessState
	// watchedPacked holds every started packed process state until its
	// watcher ends: when the process has ended and the watcher has released
	// its cache usage lease, or, for a state a reload released while its
	// process runs on for the next state, when the state is released. Reload
	// stops a replaced process without waiting for it, so Shutdown drains
	// these as well as the processes of the extensions still registered.
	watchedPacked map[*packedProcessState]struct{}
	// loops holds the read loops the Host runs, keyed by their connection, whether or not an extension holds the connection as its current one: goHandleIncoming registers a loop before its goroutine starts, and the goroutine's last acts remove it and then close its end signal, which Shutdown waits for. loopsMu guards it.
	loopsMu sync.Mutex
	loops   map[*Conn]incomingLoop
	// runningWatchers is the number of this Host's running packed-process watchers: raised before the watcher's goroutine starts, lowered before watcherDone closes.
	runningWatchers atomic.Int32

	lastReload *ReloadReport

	// retained holds the extension processes that outlive a Session's Host; retainedShared is true when SetRuntimeRetention supplied it.
	retained       *RuntimeRetention
	retainedShared bool
	epoch          int

	// loadErrors holds the formatted errors from the most recent LoadAll so the
	// interactive session can surface startup load/build/register failures
	// in-session instead of dropping them to a TUI-clobbered stderr. Guarded by
	// h.mu.
	loadErrors []string

	// startupMark records optional startup checkpoints. The command wires it only
	// when startup tracing is enabled; extension hosting otherwise pays one nil check.
	startupMark func(string)

	// acceptGate is a test seam over an extension's Accept (acceptGateFunc). Production leaves it nil.
	acceptGate acceptGateFunc
	// deathGate is a test seam over the two observations of a process's end (deathGateFunc). Production leaves it nil.
	deathGate deathGateFunc

	runtimeDrainHandler func()
	// runtimeLoopDrainHandler is the process-owner callback for a drained loop alone (SetRuntimeLoopDrainHandler). loopDrainActed records that the drained loop was handed to the handlers: once. Both are guarded by h.mu. loopDrainPending is set once a Node process with a pending handler reported its loop drained (runtime_drained): from then on the host evaluates whether any runtime still holds the loop (evaluateLoopDrain).
	runtimeLoopDrainHandler func()
	loopDrainActed          bool
	loopDrainPending        atomic.Bool
	// runtimeDrains holds, per Node process and report, the connections that reported it. Guarded by h.mu.
	runtimeDrains map[runtimeDrainKey]*runtimeDrainReports
	// drainTasks joins the goroutines that finish a drain after a connection closed and the crash-restart backoffs; drainTasksClosed stops new ones once Shutdown waits. Guarded by drainTasksMu.
	drainTasksMu     sync.Mutex
	drainTasks       sync.WaitGroup
	drainTasksClosed bool
	// hostStatePushQueued is set while a fan-out of a host state change waits to run (see hostStateChanged); the fan-out clears it before it reads the targets, so a change that arrives while it runs queues the next one.
	hostStatePushQueued atomic.Bool
	// hostStateEpoch counts the host-side state changes reported through hostStateChanged. It is raised before the change's push is queued, so a call result written after the change has an epoch no extension's pushedStateEpoch reached yet.
	hostStateEpoch atomic.Uint64
	// hostStateInflight counts the changes of the identity state (the model, the session id, name and file) that have begun and are not settled (hostStateChanging, hostStateSettled). A change becomes visible to a call before hostStateChanged raises the epoch, so while one is in flight every reply flushes the state, and the flush that follows its settling carries it.
	hostStateInflight atomic.Int32
	// stopMcpServersObserver removes the observer that reports each change of the runtime's MCP server registry to hostStateChanged. Guarded by h.mu.
	stopMcpServersObserver func()
	// retirements are the stops of replaced generations that a running command deferred (retireGeneration). retirementTasks joins the goroutines that run them; retirementsClosed stops new ones once Shutdown has run the pending stops. Guarded by retirementMu.
	retirementMu      sync.Mutex
	retirements       map[*generationRetirement]struct{}
	retirementTasks   sync.WaitGroup
	retirementsClosed bool
	// closedConns are the connections that closed after input ended. Guarded by h.mu.
	closedConns map[*Conn]struct{}

	// commandFlights are the extension commands whose request is in flight; commandSuspendHandler receives their suspended count.
	commandFlightMu sync.Mutex
	// draining records that a Node process with a pending quit handler reported its event loop drained: the loop-drain checkpoint. Guarded by commandFlightMu.
	draining bool
	// commandNotifyMu orders the suspended-count deliveries: the count is snapshotted and delivered under it, so the handler never sees a stale count after a newer one.
	commandNotifyMu       sync.Mutex
	inputEnded            bool
	quitSuspendedCh       chan struct{}
	commandFlights        map[*commandFlight]struct{}
	commandSuspendHandler func(suspended int)
	commandWindowHandler  func(suspended int)
	tailFlights           map[*tailFlight]struct{}
	settleTailHandler     func(suspended int)
	// backgroundGate is the embedder's hold on calls no request started (SetBackgroundCallGate).
	backgroundGate atomic.Pointer[func() <-chan struct{}]
	// postAckGate is the embedder's hold on post-acknowledgment output calls of an unawaited event (SetPostAckGate).
	postAckGate atomic.Pointer[func(string) <-chan struct{}]
	// syncRuns holds the Session busy for every extension while a handler that sent a triggering message has not yet yielded (sync_run_hold.go).
	syncRuns syncRunHolds
	// syncReports holds the reports of failed sends until the code that sent them ends its run (sync_run_report.go).
	syncReports syncRunReports

	// widthFunc and heightFunc return the current terminal dimensions. Set by
	// the wiring layer (interactive mode) so the host can pass real geometry
	// to extensions in the ready payload and in change notifications. The
	// wiring layer sets them again on every reload while host goroutines read
	// them.
	widthFunc  atomic.Pointer[func() int]
	heightFunc atomic.Pointer[func() int]

	// geometryMu orders geometry with its delivery: a goroutine records the
	// value an extension has seen and enqueues the ready payload or change
	// notification that carries it while holding geometryMu, so a connection
	// receives geometry in the order the host recorded it. Without it, a
	// reload's resynchronization could enqueue an older reading after a
	// concurrent resize notification and leave the extension stale while the
	// host records the newer value. Lock order: geometryMu, then mu.
	geometryMu sync.Mutex
}

// managedExt tracks a single subprocess extension's lifecycle.
// LoadError is a structured extension load/startup failure. Validation and
// diagnostics use Phase/Code to tell users exactly where startup failed.
type LoadError struct {
	Extension string
	Phase     string
	Code      string
	StderrLog string
	// Hint is optional operator-facing remediation guidance (e.g. rebuild a
	// stale standalone binary). It is advisory and appended to Error().
	Hint string
	Err  error
}

func (e *LoadError) Error() string {
	if e == nil {
		return ""
	}
	if factoryErr, ok := errors.AsType[*FactoryLoadError](e.Err); ok {
		// The extension's own loader reported the failure, in Pi's words.
		return factoryErr.Error()
	}
	prefix := e.Phase
	if e.Code != "" {
		prefix += ":" + e.Code
	}
	var msg string
	if e.StderrLog != "" {
		msg = fmt.Sprintf("%s: %v (stderr: %s)", prefix, e.Err, e.StderrLog)
	} else {
		msg = fmt.Sprintf("%s: %v", prefix, e.Err)
	}
	if e.Hint != "" {
		msg += ": " + e.Hint
	}
	return msg
}

func (e *LoadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func newLoadError(extensionName, phase, code string, err error) *LoadError {
	return &LoadError{Extension: extensionName, Phase: phase, Code: code, Err: err}
}

// standaloneRebuildHint returns a remediation hint for a standalone
// (prebuilt-binary) extension, or "" for source-mode extensions. Source-mode
// extensions recompile whenever the SDK changes (builder.hashSourceDir folds
// the replaced SDK into the cache key), so a wire-contract skew self-heals on
// next load; a prebuilt binary cannot and must be rebuilt by its author.
func standaloneRebuildHint(cfg ExtConfig) string {
	if cfg.Source != "" {
		return ""
	}
	return fmt.Sprintf("%q ships a prebuilt binary; if you updated pig, rebuild it against the current pig SDK", cfg.Name)
}

// registerDecodeHint explains a registration this host could not decode. For
// a runner pig builds from source, that happens when pig or its staged SDK
// changed after the runner was built, and `pig reload` restages the SDKs and
// drops the stale builds so the next load rebuilds it.
func registerDecodeHint(err error) string {
	if transport, ok := errors.AsType[*TransportError](err); ok && transport.Operation == "decode frame" {
		return "if pig or its SDK changed since this extension was built, run `pig reload` to rebuild it"
	}
	return ""
}

// frameSkewHint attributes an extension disconnect to extension-SDK frame-cap
// skew: the host sent a frame larger than a binary built against an older SDK
// could receive (notably a large getBranch result). Returns "" when no
// oversized frame was recently sent to the extension.
func frameSkewHint(cfg ExtConfig, size uint64, recent bool) string {
	if !recent {
		return ""
	}
	msg := fmt.Sprintf("%q disconnected just after pig sent a %.1f MiB frame; a binary built against a pig SDK older than the current %d MiB frame cap silently rejects frames above %d MiB",
		cfg.Name, float64(size)/(1<<20), MaxFrameSize/(1<<20), legacyFrameSize/(1<<20))
	if cfg.Source == "" {
		return msg + ". Rebuild this prebuilt extension against the current pig SDK"
	}
	return msg + ". pig will rebuild it on next load"
}

type managedExt struct {
	// messageUpdates is the message_update payload the extension's connection last received (message_update_delta.go).
	messageUpdates messageUpdateStream
	// toolUpdates are the tool_execution_update payloads it last received, one for each tool call (tool_update_delta.go).
	toolUpdates  toolUpdateStreams
	facetBridge  *FacetBridge
	pendingReady *Envelope
	// earlyOwnsThinkingRuns is an ownThinkingRuns call that arrived before the registration built the Extension; Host.mu guards it.
	// pig additive (D214)
	earlyOwnsThinkingRuns *bool
	nodeEntry             string
	replacement           atomic.Pointer[managedExt]
	config                ExtConfig
	host                  *Host
	supervisor            *Supervisor
	// conn is the current connection. Only setConnLocked stores it, and only while holding Host.mu, so a Host.mu holder reads a stable value; every other reader loads it once through connection() and keeps that snapshot for the whole operation.
	conn atomic.Pointer[Conn]
	// procMu guards the process handle, the context the process was started under, the link to the process the extension runs in and the kind of that process: proc, processTree, cmd, exitedCh, cancel, parentCtx, share, procOwner, nodeRuntime and nodeRealm. An automatic restart replaces them in startExt while a stop, a crash handler, a status reader, a reader of the process's identity or a handler call that asks whether the host stopped the extension (stoppedByOwner) can run. cancel and parentCtx change together (setStartContext) and are used only through setStartContext, ownerContext, ownerEnded, cancelStart and releaseStart. The handle and the link are cleared together (clearProcess) and joined together (joinProcess), so a reader never pairs the handle of one process with the link of another; the link is read through processShare, processOwner and processLink, and the kind through hostsNodeRuntime and inNodeRealm. It is a leaf lock, never held while calling out: a reader copies the value under it and uses the copy after.
	procMu      sync.Mutex
	proc        *os.Process
	processTree *processTree
	cmd         *exec.Cmd // Retained so cmd.Wait() can be called during cleanup to avoid goroutine leaks
	cancel      context.CancelFunc
	parentCtx   context.Context // Context the extension was started under; if cancelled, an exit is intentional teardown, not a crash
	exitedCh    <-chan struct{} // Closed by the process reaper when cmd.Wait returns
	// share counts the extensions hosted by this isolated Node process, which Pi's loader re-invokes factories in across reloads. procOwner is the extension that spawned that process, nil when me spawned it or runs alone.
	share     *processShare
	procOwner *managedExt
	// nodeRuntime reports an isolated extension hosted by the Node runtime; a packed one reports through packedProcess.node. nodeRealm reports that its process is one xref realm.
	nodeRuntime bool
	nodeRealm   bool
	waitErr     error                // Process exit status; read only after <-exitedCh (channel close synchronizes)
	reapedAt    time.Time            // When the reaper finished; read only after <-exitedCh (channel close synchronizes)
	ext         *extension.Extension // Set by the first registration, under Host.mu, before the extension is published; a restart adopts into it (adoptRestartedExtension) and never stores it again
	// registered is the registration the extension's process last sent. Every adoption replaces it whole (setRegistration); readers go through registration.
	registered atomic.Pointer[registeredState]
	// commands counts the command requests running on this generation, so a reload that replaces it waits for them (retireGeneration).
	commands commandGate
	// replaced is set when a commit replaces or removes this generation; its later host calls fail as stale (runCall).
	replaced atomic.Bool

	// entryCursor is how many session entries this extension has been sent.
	// Guarded by entryCursorMu because pushes originate from event, command,
	// and tool dispatch goroutines.
	entrySessionID string
	entryCursor    int
	// entryPairCursor is how many message entries (SessionStatePayload.MessageEntries) this extension has been sent. Guarded by entryCursorMu.
	entryPairCursor       int
	entryCursorMu         sync.Mutex
	sessionTransferActive bool
	// lastStatePush remembers what each connection's runtime last received
	// in a state_update, guarded by entryCursorMu. pushStateTo uses it to
	// skip identical writes and to omit catalog fields the recipient already
	// holds byte-for-byte.
	lastStatePush map[*Conn]*connStatePushCache
	// statePushQueue coalesces the pushes of host state changes to this extension (see queueStatePush).
	statePushQueue statePushQueue
	// runtimeStateGen counts the moments a runtime changed its own copy of the
	// state ahead of the host (thinking level, editor text), so
	// a push the host would otherwise skip still corrects the runtime. A cache
	// from an older generation is not trusted.
	runtimeStateGen atomic.Uint64
	// pushedStateEpoch is the hostStateEpoch the last state this extension received began at, a completed push or a ready payload: every change up to it is in that state.
	pushedStateEpoch   atomic.Uint64
	providerNames      []string
	mcpServerNames     []string          // MCP servers this extension registered, guarded by Host.mu
	virtualModels      []VirtualModelRef // virtual models this extension registered, guarded by Host.mu
	oauthProviderNames []string          // subset of providerNames that also registered a bridged OAuth provider
	stderrLogPath      string
	stderrLog          *processStderrLog
	sockPath           string               // This generation's own socket path, listened on at its start and removed by its stop; no other generation holds it
	packedCellKey      string               // Non-empty when hosted by a packed runtime cell
	packedProcess      *packedProcessState  // Shared process authority for packed-member sockets.
	shuttingDown       atomic.Bool          // True when graceful shutdown was initiated
	inProcServe        func(net.Conn) error // Non-nil for a fused in-process extension (D31)
	releaseLiveness    func()               // Releases heartbeat ownership for live provider state.
	livenessOwnerMu    sync.Mutex
	cacheLease         *runtimecell.UsageLease
	// shareReleased is set once me gave back the reference it holds on its process share (releaseShare).
	shareReleased atomic.Bool
	// lingerHold is set while me holds a reference on its packed cell's process: as a lingering generation (packedProcessState.holdForLinger), or as a generation whose running command keeps the process until the command returns (holdProcessForRunningCommand).
	lingerHold atomic.Bool
	// retainedFrom is the process a pending start will re-invoke its factory in. Only a start reads or clears it, and the starts of one extension are serialized by transitionMu.
	retainedFrom *processShare

	// toolRendererResolvers is the extension's pi.registerToolRenderer state.
	toolRendererResolvers toolRendererResolvers
	// toolRenders routes this extension's renderer invalidations to the
	// tool cards whose renderers it runs.
	toolRenders toolRenderSessions

	// seenWidth and seenHeight are the terminal geometry this extension's
	// current connection was last sent, by its ready payload or a change
	// notification. Guarded by Host.mu. Geometry is deduplicated per
	// extension: one extension's handshake says nothing about what the others
	// have seen.
	seenWidth  int
	seenHeight int
}

// connection returns the current connection. An operation bound to one connection keeps the returned value instead of loading it again, because an adoption may replace it at any time.
func (me *managedExt) connection() *Conn { return me.conn.Load() }

// setConnLocked replaces the current connection. The caller holds Host.mu.
func (me *managedExt) setConnLocked(conn *Conn) {
	if conn != nil && me.host != nil {
		conn.beforeCancel = func() { _ = me.host.syncRunSignal(conn) }
		conn.postAckGate = &me.host.postAckGate
	}
	me.conn.Store(conn)
}

func (me *managedExt) releaseLivenessOwner() {
	me.livenessOwnerMu.Lock()
	release := me.releaseLiveness
	me.releaseLiveness = nil
	me.livenessOwnerMu.Unlock()
	if release != nil {
		release()
	}
}

// registeredState is what an extension's register payload sets on the host's side of it: the names and defaults of its flags and what it asks the host to send it. It is immutable once built. A restart builds a new one and swaps it in whole (setRegistration), so a reader that loads it once sees one registration for its whole operation, never the old flag names beside the new defaults, and a registration that fails validation replaces nothing.
type registeredState struct {
	flagNames []string
	// flagDefaults maps a flag's name to its first default. Nothing writes it once newRegisteredState returned.
	flagDefaults    map[string]any
	wantsSessionLog bool
	// wantsModelRegistry records RegisterPayload.WantsModelRegistry: only such a runtime is sent model-registry snapshots.
	wantsModelRegistry bool
}

// noRegistration is the registration of an extension that has not registered.
var noRegistration registeredState

// newRegisteredState reads a validated payload: validateRegisterPayload filled reg.flagDefaults and removed repeated flags.
func newRegisteredState(reg *RegisterPayload) *registeredState {
	names := make([]string, 0, len(reg.Flags))
	for _, f := range reg.Flags {
		names = append(names, f.Name)
	}
	return &registeredState{flagNames: names, flagDefaults: reg.flagDefaults, wantsSessionLog: reg.WantsSessionLog, wantsModelRegistry: reg.WantsModelRegistry}
}

// registration returns the registration the extension's process last sent. A reader loads it once and keeps that value for the whole operation; it never changes it.
func (me *managedExt) registration() *registeredState {
	if state := me.registered.Load(); state != nil {
		return state
	}
	return &noRegistration
}

// setRegistration replaces the registration whole.
func (me *managedExt) setRegistration(state *registeredState) { me.registered.Store(state) }

type stagedManagedExt struct {
	name string
	me   *managedExt
}

// NewHost creates an extension host using the process environment's Pig config
// root. Product assembly should prefer [NewHostWithConfigRoot].
func NewHost(cwd string) *Host {
	return NewHostWithConfigRoot(cwd, configroot.Dir())
}

// NewHostWithConfigRoot creates an extension host pinned to configRoot. The
// socketDir is where Unix sockets are created (for example
// $XDG_RUNTIME_DIR/pig/ or $TMPDIR/pig-<uid>/).
func NewHostWithConfigRoot(cwd, configRoot string) *Host {
	if strings.TrimSpace(configRoot) == "" {
		configRoot = configroot.Dir()
	}
	cacheDir := filepath.Join(configRoot, "cache", "ext")
	recoveryContext, recoveryCancel := context.WithCancel(context.Background())

	return &Host{
		providerRuntime:       extension.CreateExtensionRuntime(),
		recoveryContext:       recoveryContext,
		recoveryCancel:        recoveryCancel,
		cwd:                   cwd,
		socketDir:             resolveSocketDir(),
		harnessBinary:         harnessExecutable(),
		harnessArgs:           slices.Clone(os.Args[1:]),
		exts:                  make(map[string]*managedExt),
		loadOrder:             make(map[string]int),
		builder:               NewBuilderWithConfigRoot(cacheDir, configRoot),
		quarantinedCells:      make(map[string]string),
		packedCellSupervisors: make(map[string]*Supervisor),
	}
}

// SetStartupTrace registers startup checkpoint instrumentation. Labels are
// stable and contain only the extension identity and lifecycle phase.
func (h *Host) SetStartupTrace(mark func(string)) {
	h.startupMark = mark
}

func (h *Host) markExtension(name, phase string) {
	// loader.ts:630, :645: a started extension process is the module import, its register handshake the factory (PI_TIMING=1, "extensions").
	switch phase {
	case "spawn-done":
		timings.Time(name+" module import", timings.Extensions)
	case "handshake-done":
		timings.Time(name+" factory", timings.Extensions)
	}
	if h.startupMark == nil {
		return
	}
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		default:
			return '-'
		}
	}, name)
	if len(name) > 64 {
		name = name[:64]
	}
	h.startupMark("extension." + name + "." + phase)
}

// SetInboundObserver registers a diagnostic observer of every frame an
// extension sends, in wire order, for every load mode (isolated, packed,
// fused). It runs on the connection's read loop before the frame is routed,
// so it must not block and must neither modify nor retain env. Nil (the
// default) observes nothing at no cost. Must be called before [Host.Load],
// [Host.LoadInProcess] or [Host.Reload].
//
// pig additive (D107): conformance uses it to read the component kit's image
// transport (docs/plan/extension-component-kit.md §7, §10).
func (h *Host) SetInboundObserver(fn func(extName string, env *Envelope)) {
	h.inboundObserver = fn
}

// SetOutboundObserver registers a diagnostic observer of the JSON of every frame the host writes to an extension, in write order, for every load mode (isolated, packed, fused). It runs on the connection's write loop before the frame is written, so it must not block and must neither modify nor retain frame. Nil (the default) observes nothing at no cost. Must be called before [Host.Load], [Host.LoadInProcess] or [Host.Reload].
//
// pig additive (D107): conformance uses it to prove that every frame is the encoder's json.Marshal of its envelope.
func (h *Host) SetOutboundObserver(fn func(extName string, frame []byte)) {
	h.outboundObserver = fn
}

// SetCallHandler registers the callback for extension→host calls (ui.notify,
// sendMessage, etc.). Must be called before [Host.Load].
func (h *Host) SetCallHandler(fn func(extName string, call *CallPayload) (*CallResultPayload, error)) {
	h.onCall = fn
}

// Invalidate makes the Host reject every later extension→host call with message, as Pi's ExtensionRunner.invalidate makes a captured pi or ctx throw (runner.ts:679-690). A call that already started keeps its result, so the replacement command that triggered the teardown still returns. The first message wins.
//
// Each connected extension process also receives the message in an invalidate notification, so a runtime that answers pi or ctx members locally throws it too. The notification precedes any with_session request on the connection.
func (h *Host) Invalidate(message string) {
	if message == "" {
		message = (&inproc.StaleError{}).Error()
	}
	if !h.staleMessage.CompareAndSwap(nil, &message) {
		return
	}
	args, err := json.Marshal(InvalidateArgs{Message: message})
	if err != nil {
		return
	}
	h.mu.Lock()
	conns := make([]*Conn, 0, len(h.exts))
	for _, me := range h.exts {
		if conn := me.connection(); conn != nil {
			conns = append(conns, conn)
		}
	}
	h.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: NotifyInvalidate, Args: args}})
	}
}

// notifyReloadStarted sends NotifyReloadStarted to every connected Node generation. Reload calls it before it admits a replacement generation to a running process's control channel, which a Node runtime waiting in place for the host's next step would not read. Other runtimes have no such wait.
func (h *Host) notifyReloadStarted() {
	h.mu.Lock()
	conns := make([]*Conn, 0, len(h.exts))
	for _, me := range h.exts {
		if conn := me.connection(); conn != nil && me.inNodeRealm() {
			conns = append(conns, conn)
		}
	}
	h.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: NotifyReloadStarted}})
	}
}

// forwardLoopTurned queues NotifyLoopTurned on every connection of every Node runtime process other than from's, and answers from with NotifyLoopTurnTaken once each of those connections took the turn or closed (loopTurns). from's read loop calls it before it reads the next frame, such as the response of the handler that turned the loop, so each recipient reads the turn before any frame the host sends it after that response. The process that hosts from gets nothing on any of its connections: the turn is its own loop's, which already ran its callbacks, and a copy on a packed sibling's connection could arrive after the handler answered and end the wait that answer began. The Go, Rust and Python SDKs have nothing that waits for a turn.
func (h *Host) forwardLoopTurned(from *Conn, raw json.RawMessage) {
	var args LoopTurnArgs
	// A turn without a readable number is answered as turn 0.
	_ = json.Unmarshal(raw, &args)
	h.mu.Lock()
	var sender any
	for _, me := range h.exts {
		if me.connection() == from {
			sender = processIdentity(me)
			break
		}
	}
	targets := make([]*Conn, 0, len(h.exts))
	for _, me := range h.exts {
		conn := me.connection()
		if conn == nil || conn == from || !me.hostsNodeRuntime() {
			continue
		}
		if sender != nil && processIdentity(me) == sender {
			continue
		}
		targets = append(targets, conn)
	}
	h.mu.Unlock()
	id, frame := h.loopTurns.forward(from, args.Turn, targets)
	for _, conn := range targets {
		if conn.sendEncoded(frame) != nil {
			// A connection that can no longer be sent to never takes the turn.
			h.loopTurns.settle(conn, id)
		}
	}
}

// SetUIBridge attaches a UI bridge for handling widget pushes and UI method
// calls. Must be called before [Host.Load].
func (h *Host) SetUIBridge(bridge *UIBridge) {
	h.uiBridge = bridge
	if bridge != nil {
		bridge.afterRun = h.syncReports.after
		bridge.WatchSessionLog = h.watchSessionLog
		bridge.OnStateChanged = h.BroadcastStateUpdate
		bridge.onRuntimeStateMutated = h.runtimeStateMutated
		bridge.OnRunSignalChanged = h.runSignalChanged
		bridge.OnHostStateChanged = h.hostStateChanged
		bridge.OnHostStateChanging = h.hostStateChanging
		bridge.OnHostStateSettled = h.hostStateSettled
		bridge.resolveFlag = h.resolveFlagValue
		bridge.extensionPath = h.extensionPathOf
		bridge.withSession = h.withSessionCallback
		bridge.setup = h.setupCallback
		bridge.mu.Lock()
		bridge.mcpServers = h.providerRuntime.McpServers().List
		bridge.mu.Unlock()
		// Upstream's getMcpServers reads the registry live (loader.ts:495-497), and an extension with no mcp_servers_change handler gets no event when another extension registers a server, so the registry's own change reports the new list to every runtime.
		h.mu.Lock()
		if h.stopMcpServersObserver != nil {
			h.stopMcpServersObserver()
		}
		h.stopMcpServersObserver = h.providerRuntime.McpServers().ObserveChange(h.hostStateChanged)
		h.mu.Unlock()
	}
}

// watchSessionLog returns one page. The caller holds entryCursorMu through the
// response write so state updates cannot overtake the transfer.
func (h *Host) watchSessionLog(extName string, cursor int, complete bool) ([]json.RawMessage, int, bool, string) {
	h.mu.Lock()
	me := h.exts[extName]
	if h.sessionLogSubs == nil {
		h.sessionLogSubs = make(map[string]struct{})
	}
	h.sessionLogSubs[extName] = struct{}{}
	h.mu.Unlock()

	if me != nil {
		// The runtime applies this page's entries and leaf to its replica outside a state_update, so the next push to it is a full snapshot.
		me.runtimeStateGen.Add(1)
	}
	if me != nil && !complete {
		me.sessionTransferActive = true
	}
	if h.uiBridge == nil {
		if me != nil && complete {
			me.entryCursor = cursor
			me.sessionTransferActive = false
		}
		return nil, cursor, false, ""
	}
	h.uiBridge.mu.RLock()
	actions := h.uiBridge.actions
	h.uiBridge.mu.RUnlock()
	if actions == nil || actions.GetEntriesPage == nil {
		if me != nil && complete {
			me.entryCursor = cursor
			me.sessionTransferActive = false
		}
		return nil, cursor, false, ""
	}
	entries, next, more, leafID := actions.GetEntriesPage(cursor, sessionLogPageBytes)
	if me != nil {
		me.entryCursor = next
		if complete && !more && len(entries) == 0 {
			me.sessionTransferActive = false
		}
	}
	return entries, next, more, leafID
}

// subscribedToSessionLog reports whether an extension has asked for the
// session log. Subscriptions are keyed by name rather than held on the
// managedExt because an extension subscribes from its startup path, which runs
// before the host has committed it under that name.
func (h *Host) subscribedToSessionLog(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.sessionLogSubs[name]
	return ok
}

// SetCrashHandler registers a callback for extension crash events. The host
// reads it from its connection and recovery goroutines, so a later call (a
// reload binds the host again) replaces it atomically.
func (h *Host) SetCrashHandler(fn func(name string, delay time.Duration, disabled bool, reason string)) {
	h.onCrash.Store(&fn)
}

// crashHandler is the callback SetCrashHandler registered, nil when none is.
func (h *Host) crashHandler() func(name string, delay time.Duration, disabled bool, reason string) {
	if fn := h.onCrash.Load(); fn != nil {
		return *fn
	}
	return nil
}

// withStderrLog appends an extension's captured stderr log path to a crash
// reason, so a user reading a crash or disable notice is told where the
// process's stderr went instead of having to discover the temp file (see
// startExt and startGoPackedCell, which create it) on their own.
func withStderrLog(reason, stderrLogPath string) string {
	if stderrLogPath == "" {
		return reason
	}
	if reason == "" {
		return fmt.Sprintf("(stderr: %s)", stderrLogPath)
	}
	return fmt.Sprintf("%s (stderr: %s)", reason, stderrLogPath)
}

// FormatCrashNotice renders the operator-facing text for an extension crash
// event. Both crash surfaces (the stderr handler in non-interactive mode and
// the TUI transcript notice) use it so their wording cannot drift.
func FormatCrashNotice(name string, delay time.Duration, disabled bool, reason string) string {
	switch {
	case disabled:
		return fmt.Sprintf("extension %q disabled: %s", name, reason)
	case reason != "":
		return fmt.Sprintf("extension %q crashed, restart in %s: %s", name, delay, reason)
	default:
		return fmt.Sprintf("extension %q crashed, restart in %s", name, delay)
	}
}

// SetConfigLoader overrides the config source used by Reload.
func (h *Host) SetConfigLoader(fn func() ([]ExtConfig, error)) {
	h.configLoader = fn
}

// SetMode sets the run mode (tui|rpc|json|print) sent to extensions in
// the ReadyPayload and read back as ctx.mode. Call before Load. An empty
// mode is sent as omitted; SDKs default it to "print" to match upstream
// (runner.ts:229).
func (h *Host) SetMode(mode string) {
	h.mode = mode
}

// HostInfo is the host's answer to Pi's getAgentDir(), CONFIG_DIR_NAME, VERSION, getPackageDir() and the default getShellConfig() (config.ts, utils/shell.ts). Every
// extension process receives it in PIG_EXT_HOST_INFO, so an SDK returns the host's own values instead of rederiving them from an environment it may not share.
type HostInfo struct {
	AgentDir      string
	ConfigDirName string
	Version       string
	// PackageDir is getPackageDir(): PI_PACKAGE_DIR when set, else the directory of the host executable (Pi's own answer for a compiled binary).
	PackageDir string
	// Shell resolves getShellConfig() with no custom shell path. It runs when an extension process starts, not when the host records it: finding a shell may start
	// a process. A nil Shell sends none.
	Shell func() *ShellInfo
}

func (i HostInfo) empty() bool {
	return i.AgentDir == "" && i.ConfigDirName == "" && i.Version == "" && i.PackageDir == "" && i.Shell == nil
}

// ShellInfo is Pi's ShellConfig, or the error getShellConfig() throws when no shell is found.
type ShellInfo struct {
	Shell string `json:"shell,omitempty"`
	//portlint:allow emptydrop Pi's ShellConfig.args is never empty: every shell Pi resolves carries its command flag
	Args             []string `json:"args,omitempty"`
	CommandTransport string   `json:"commandTransport,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// SetHostInfo records the configuration facts every extension process starts with.
func (h *Host) SetHostInfo(info HostInfo) {
	h.hostInfo = info
}

// hostInfoEnv is the PIG_EXT_HOST_INFO environment entry every extension process starts with: Pi's getAgentDir(), CONFIG_DIR_NAME, VERSION, getPackageDir() and
// getShellConfig() are callable while an extension's factory runs, before the host's ready message, so the process needs them at start. An empty HostInfo sends no entry.
func (h *Host) hostInfoEnv() []string {
	value, ok := h.hostInfoValue()
	if !ok {
		return nil
	}
	return []string{hostInfoEnvName + "=" + value}
}

// hostInfoValue is the PIG_EXT_HOST_INFO value, or false for an empty HostInfo.
func (h *Host) hostInfoValue() (string, bool) {
	if h.hostInfo.empty() {
		return "", false
	}
	wire := struct {
		AgentDir      string     `json:"agentDir"`
		ConfigDirName string     `json:"configDirName"`
		PackageDir    string     `json:"packageDir,omitempty"`
		Shell         *ShellInfo `json:"shell,omitempty"`
		Version       string     `json:"version"`
	}{AgentDir: h.hostInfo.AgentDir, ConfigDirName: h.hostInfo.ConfigDirName, PackageDir: h.hostInfo.PackageDir, Version: h.hostInfo.Version}
	if h.hostInfo.Shell != nil {
		wire.Shell = h.hostInfo.Shell()
	}
	data, err := json.Marshal(wire) //portlint:allow jsonescape PiG-only env entry; every SDK's JSON parser decodes \u003c and \u0026 to the same path text
	if err != nil {
		return "", false
	}
	return string(data), true
}

// hostInfoEnvName is the environment variable that carries [HostInfo] to an extension process.
const hostInfoEnvName = "PIG_EXT_HOST_INFO"

// SetWidthFunc registers a callback that returns the current terminal
// width. The host uses this to populate the ready payload with the real
// terminal width (instead of a hardcoded default) and to broadcast
// width_change notifications to all connected extensions. The host calls fn
// while holding its lock, so fn must not call back into the Host. fn runs on
// host goroutines, so it must read the width without the owner loop; later
// calls replace it atomically.
func (h *Host) SetWidthFunc(fn func() int) {
	h.widthFunc.Store(&fn)
}

// terminalWidth is the width widthFunc reports, 0 when none is registered.
func (h *Host) terminalWidth() int {
	if fn := h.widthFunc.Load(); fn != nil && *fn != nil {
		return (*fn)()
	}
	return 0
}

// terminalHeight is the height heightFunc reports, 0 when none is registered.
func (h *Host) terminalHeight() int {
	if fn := h.heightFunc.Load(); fn != nil && *fn != nil {
		return (*fn)()
	}
	return 0
}

// readyGeometry returns the terminal geometry to advertise in a ready payload.
//
// Width falls back to 120 because extensions load before the TUI exists, and
// the wiring layer pushes the real width immediately afterwards. Height has no
// comparable fallback: an extension that must know the height should treat 0 as
// "not reported yet" and wait for the height_change notification.
func (h *Host) readyGeometry() (width, height int) {
	width = 120
	if w := h.terminalWidth(); w > 0 {
		width = w
	}
	height = h.terminalHeight()
	return width, height
}

// readyGeometryFor returns the geometry for me's ready payload and records it
// as what me's connection has seen. Reading and recording under one lock keeps
// a concurrent change notification from being overwritten by an older reading.
// A caller that sends the payload holds geometryMu from this call until the
// payload is enqueued (sendReady).
func (h *Host) readyGeometryFor(me *managedExt) (width, height int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	width, height = h.readyGeometry()
	me.seenWidth, me.seenHeight = width, height
	return width, height
}

// syncGeometry sends the current terminal geometry to each extension that has
// seen another value. A resize broadcast reaches only extensions already in
// the host, so an extension handshaken during a load or reload and committed
// afterwards would otherwise keep the geometry its ready payload carried. An
// extension whose ready payload is still deferred receives the current
// geometry when that payload is sent.
func (h *Host) syncGeometry(mes []*managedExt) {
	type change struct {
		conn          *Conn
		width, height int
	}
	var changes []change
	h.geometryMu.Lock()
	defer h.geometryMu.Unlock()
	h.mu.Lock()
	width, height := h.terminalWidth(), h.terminalHeight()
	for _, me := range mes {
		conn := me.connection()
		if conn == nil || me.pendingReady != nil || h.exts[me.config.Name] != me {
			continue
		}
		c := change{conn: conn}
		if width > 0 && width != me.seenWidth {
			me.seenWidth, c.width = width, width
		}
		if height > 0 && height != me.seenHeight {
			me.seenHeight, c.height = height, height
		}
		if c.width > 0 || c.height > 0 {
			changes = append(changes, c)
		}
	}
	h.mu.Unlock()
	for _, c := range changes {
		if c.width > 0 {
			_ = c.conn.Send(geometryEnvelope("width_change", "width", c.width))
		}
		if c.height > 0 {
			_ = c.conn.Send(geometryEnvelope("height_change", "height", c.height))
		}
	}
}

// sendReady fills ready's geometry and enqueues it on conn, ordered with every
// other geometry delivery (geometryMu). The ready payload is conn's first
// state: stateEpoch is the hostStateEpoch read before its snapshot was taken,
// so the snapshot holds every change up to it. Pushes to conn were withheld
// until here (Conn.withholdState); a withheld one, or a change reported after
// stateEpoch, is pushed now and follows the ready on the connection.
func (h *Host) sendReady(me *managedExt, conn *Conn, ready *Envelope, stateEpoch uint64) error {
	h.geometryMu.Lock()
	ready.Ready.Width, ready.Ready.Height = h.readyGeometryFor(me)
	err := conn.Send(ready)
	h.geometryMu.Unlock()
	if err != nil {
		return err
	}
	me.statePushedAt(stateEpoch)
	owed := conn.readySent()
	if h.uiBridge != nil && (owed || h.behindHostState(me)) {
		h.queueStatePush(me)
	}
	return nil
}

func geometryEnvelope(method, field string, value int) *Envelope {
	return &Envelope{
		Type: MsgNotify,
		Notify: &NotifyPayload{
			Method: method,
			Args:   json.RawMessage(fmt.Sprintf(`{%q:%d}`, field, value)),
		},
	}
}

// SetHeightFunc registers the current terminal height. The host calls fn while
// holding its lock, so fn must not call back into the Host. fn runs on host
// goroutines, so it must read the height without the owner loop; later calls
// replace it atomically.
// pig additive (D52): expose height to extension SDKs.
func (h *Host) SetHeightFunc(fn func() int) {
	h.heightFunc.Store(&fn)
}

// NotifyWidth sends a width_change notification to every connected
// extension that has not already seen this width. Call this from the TUI's
// resize handler.
func (h *Host) NotifyWidth(width int) {
	if width <= 0 {
		return
	}
	if h.uiBridge != nil {
		h.uiBridge.SetWidth(width)
	}
	h.notifyGeometry(geometryEnvelope("width_change", "width", width), func(me *managedExt) bool {
		if me.seenWidth == width {
			return false
		}
		me.seenWidth = width
		return true
	})
}

// NotifyHeight sends a height_change notification to every connected
// extension that has not already seen this height. Call this from the TUI's
// resize handler alongside NotifyWidth, so extensions that render
// height-dependent content (chain graphs, dashboards) can reflow.
func (h *Host) NotifyHeight(height int) {
	if height <= 0 {
		return
	}
	h.notifyGeometry(geometryEnvelope("height_change", "height", height), func(me *managedExt) bool {
		if me.seenHeight == height {
			return false
		}
		me.seenHeight = height
		return true
	})
}

// notifyGeometry sends env to each connected extension for which changed
// reports a new value. changed runs under Host.mu and records the value.
func (h *Host) notifyGeometry(env *Envelope, changed func(*managedExt) bool) {
	h.geometryMu.Lock()
	defer h.geometryMu.Unlock()
	h.mu.Lock()
	conns := make([]*Conn, 0, len(h.exts))
	for _, me := range h.exts {
		if conn := me.connection(); conn != nil && changed(me) {
			conns = append(conns, conn)
		}
	}
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.Send(env)
	}
}

// SetNativeProviderCallback binds connection-owned native provider registrations to the registry, drains the ones queued while extensions loaded and returns their owning-path diagnostics. A registration made before this call is queued, as upstream queues it until bindCore.
func (h *Host) SetNativeProviderCallback(register func(context.Context, *extension.NativeProvider) error) []*extension.ExtensionError {
	var failures []*extension.ExtensionError
	h.providerRuntime.BindProviderActions(extension.ProviderActions{RegisterNativeProviderCarrier: register}, func(err *extension.ExtensionError) {
		failures = append(failures, err)
	})
	return failures
}

// Runtime returns the shared provider registration state for a Runner created from this Host's loaded extensions.
func (h *Host) Runtime() *extension.ExtensionRuntime { return h.providerRuntime }

// UseRuntime makes the Host register its extensions' provider, MCP server and virtual model state in runtime, so one runtime serves the file
// extensions this Host loads and the in-process factory extensions that register against the same value (resource-loader.ts passes
// preTrustExtensions.runtime to loadExtensionPaths). Call it before the first load; a nil runtime keeps the Host's own.
func (h *Host) UseRuntime(runtime *extension.ExtensionRuntime) {
	if runtime != nil {
		h.providerRuntime = runtime
	}
}

// SetProviderCallbacks binds the registry, drains pending registrations and returns their owning-path diagnostics. Configure callbacks before dispatching handlers. A Runner can instead bind Runtime through BindCore to deliver these diagnostics to its error listeners.
func (h *Host) SetProviderCallbacks(register func(name string, config extension.ProviderConfig) error, unregister func(name string)) []*extension.ExtensionError {
	var failures []*extension.ExtensionError
	h.providerRuntime.BindProviderActions(extension.ProviderActions{RegisterProvider: register, UnregisterProvider: unregister}, func(err *extension.ExtensionError) {
		failures = append(failures, err)
	})
	return failures
}

// Load spawns and registers a subprocess extension. Blocks until the register
// handshake completes or the context expires.
// The extension runs in its own process outside the cell plan, so a later
// Reload claims that process only when the extension's plan is isolated too.
func (h *Host) Load(ctx context.Context, cfg ExtConfig) (*extension.Extension, error) {
	h.recordLoadOrder([]ExtConfig{cfg}, false)
	// Pi hands every extension of a loader one event bus (resource-loader.ts), so a Node realm added by Load joins the realms already running.
	h.planEventBus(ctx, PlanCells([]ExtConfig{cfg}, nil))
	me, ext, err := h.startManaged(ctx, cfg)
	if err != nil {
		return nil, err
	}

	var old *managedExt
	h.mu.Lock()
	old = h.exts[cfg.Name]
	h.exts[cfg.Name] = me
	// Another extension's registration may transfer a provider away from me once it is visible in h.exts.
	keep := providerNameSet(me.providerNames)
	h.mu.Unlock()
	h.syncGeometry([]*managedExt{me})
	if old != nil {
		h.stopManagedSkippingProviders(old, "replaced", keep)
	}
	return ext, nil
}

// LoadInProcess loads an extension whose factory runs inside the host process,
// served over an in-memory pipe with no subprocess and no runtime build. A fused
// Piglet Binary supplies serve as factory().RunWithConn. Registration, handshake, and
// lifecycle are otherwise identical to Load.
// pig additive (D31): fused in-process extension runtime.
func (h *Host) LoadInProcess(ctx context.Context, cfg ExtConfig, serve func(net.Conn) error) (*extension.Extension, error) {
	h.recordLoadOrder([]ExtConfig{cfg}, false)
	staged, err := h.stageInProcess(ctx, cfg, serve)
	if err != nil {
		return nil, err
	}
	h.commitStaged([]stagedManagedExt{staged}, nil, "replaced")
	return staged.me.ext, nil
}

func (h *Host) stageInProcess(ctx context.Context, cfg ExtConfig, serve func(net.Conn) error) (stagedManagedExt, error) {
	if serve == nil {
		return stagedManagedExt{}, newLoadError(cfg.Name, "resolve", "missing_serve", errors.New("in-process serve func is required"))
	}
	if cfg.Name == "" {
		return stagedManagedExt{}, newLoadError(cfg.Name, "resolve", "missing_name", errors.New("extension name is required"))
	}
	supCfg := cfg.SupervisorConfig
	if supCfg.MaxCrashes == 0 {
		supCfg = DefaultSupervisorConfig()
	}
	me := &managedExt{config: cfg, host: h, supervisor: NewSupervisor(supCfg), inProcServe: serve}
	if _, err := h.startExt(ctx, me, false); err != nil {
		h.stopManaged(me, "load failed")
		return stagedManagedExt{}, err
	}
	return stagedManagedExt{name: cfg.Name, me: me}, nil
}

func (h *Host) startManaged(ctx context.Context, cfg ExtConfig) (*managedExt, *extension.Extension, error) {
	return h.startManagedIn(ctx, cfg, nil)
}

// startManagedIn starts cfg, re-invoking its factory in the retained process when from is not nil.
func (h *Host) startManagedIn(ctx context.Context, cfg ExtConfig, from *processShare) (*managedExt, *extension.Extension, error) {
	released := from == nil
	defer func() {
		if !released {
			from.release()
		}
	}()
	if cfg.Name == "" {
		return nil, nil, newLoadError(cfg.Name, "resolve", "missing_name", errors.New("extension name is required"))
	}

	// Auto-build from source if needed.
	if cfg.Source != "" && cfg.Path == "" {
		result, err := h.builder.BuildContext(ctx, cfg.Name, cfg.Source)
		if err != nil {
			return nil, nil, newLoadError(cfg.Name, "build", "build_failed", fmt.Errorf("build from %s: %w", cfg.Source, err))
		}
		cfg.Path = result.BinaryPath
	}

	if cfg.Path == "" {
		return nil, nil, newLoadError(cfg.Name, "resolve", "missing_entrypoint", errors.New("either path or source must be set"))
	}

	supCfg := cfg.SupervisorConfig
	if supCfg.MaxCrashes == 0 {
		supCfg = DefaultSupervisorConfig()
	}

	me := &managedExt{
		config:       cfg,
		host:         h,
		supervisor:   NewSupervisor(supCfg),
		retainedFrom: from,
	}
	released = true // me owns the reference now.

	ext, err := h.startExt(ctx, me, false)
	if err != nil {
		h.stopManaged(me, "load failed")
		return nil, nil, err
	}
	return me, ext, nil
}

// LoadAll loads multiple extensions using the cell planner, which packs
// compatible factory-mode extensions into shared processes (D20). This is
// the cell-planned equivalent of calling Load() per-extension and should
// be used for initial startup to get the same packing behavior as /reload.
// Non-fatal errors are collected and returned alongside successfully loaded
// extensions.
func (h *Host) LoadAll(ctx context.Context, configs []ExtConfig) ([]extension.Extension, []error) {
	h.transitionMu.Lock()
	defer h.transitionMu.Unlock()
	// Processes a predecessor parked for this Host but no cell claimed end with the load.
	defer func() {
		h.mu.Lock()
		epoch := h.epoch
		h.mu.Unlock()
		h.retention().loadDone(epoch)
	}()
	if len(configs) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, []error{err}
	}
	unresolved := unresolvedLoadErrors(configs)
	if len(unresolved) > 0 {
		configs = slices.DeleteFunc(slices.Clone(configs), func(config ExtConfig) bool { return config.resolveErr != nil })
	}
	configs = DisambiguateIdentities(configs)
	var loaded []extension.Extension
	errs := unresolved
	// Fused extensions (Piglet Binary fused, D31) run in-process over a pipe; the rest
	// plan into subprocess cells. fusedResolver is nil in stock pig, so cellConfigs
	// aliases configs and every extension takes the unchanged cell path.
	cellConfigs := configs
	if fusedResolver != nil {
		// pig additive (D31): a member ranks where its configuration stands, whether it runs fused or, its source changed, as a subprocess.
		h.recordLoadOrder(configs, false)
		cellConfigs = cellConfigs[:0:0]
		for _, cfg := range configs {
			choice := resolveFused(cfg)
			if choice.serve == nil {
				cellConfigs = append(cellConfigs, choice.cellConfig(cfg))
				continue
			}
			ext, err := h.LoadInProcess(ctx, cfg, choice.serve)
			if err != nil {
				errs = append(errs, &ExtensionLoadError{Name: cfg.Name, Path: extConfigOrigin(cfg), Err: err, fused: true})
				continue
			}
			loaded = append(loaded, *ext)
			if choice.warning != "" {
				// pig additive (D31): the member is loaded; the start reports, where it reports a failed load, that its source is not what runs.
				errs = append(errs, &ExtensionLoadError{Name: cfg.Name, Path: extConfigOrigin(cfg), Err: &FusedSourceWarning{Message: choice.warning}, fused: true})
			}
		}
	}
	h.recordLoadOrder(configs, false)
	started, startErrs := h.startPlannedCells(ctx, cellConfigs)
	loaded = append(loaded, started...)
	errs = append(errs, startErrs...)
	h.mu.Lock()
	h.loadErrors = h.loadErrors[:0]
	for _, e := range errs {
		h.loadErrors = append(h.loadErrors, e.Error())
	}
	h.mu.Unlock()
	h.sortExtensionsByLoadOrder(loaded)
	return loaded, errs
}

// startPlannedCells plans configs into cells and starts them as an initial
// load, isolating a failed packed cell's members as a reload does. It reports
// each config's discovery and fills its source content hash first.
func (h *Host) startPlannedCells(ctx context.Context, cellConfigs []ExtConfig) ([]extension.Extension, []error) {
	var loaded []extension.Extension
	// Populate ContentHash for source-based extensions so the cell planner
	// can correctly invalidate packed-cell caches when source files change.
	// Without this, cell keys depend only on static metadata (name, path,
	// package) and stale binaries survive source edits.
	h.fillContentHashes(cellConfigs, fillContentHash)
	var errs []error
	cells := h.planCells(cellConfigs)
	h.planEventBus(ctx, cells)
	h.stageCellsInOrder(ctx, cells, func(cell CellSpec, outcome stageOutcome, err error) {
		outcomes, failures := h.isolateCellFailure(ctx, cell, nil, outcome, err)
		for _, failure := range failures {
			errs = append(errs, &ExtensionLoadError{Name: failure.cfg.Name, Path: extConfigOrigin(failure.cfg), Err: failure.err})
		}
		for _, outcome := range outcomes {
			h.commitStaged(outcome.staged, nil, "initial load")
			for _, s := range outcome.staged {
				h.mu.Lock()
				me := h.exts[s.name]
				h.mu.Unlock()
				if me != nil && me.ext != nil {
					loaded = append(loaded, *me.ext)
				}
			}
		}
	})
	return loaded, errs
}

// fillContentHashes runs fill on each enabled config, marking its discovery. Each fill reads its own extension's sources and writes only its own config.
func (h *Host) fillContentHashes(cellConfigs []ExtConfig, fill func(*ExtConfig)) {
	fillTogether(cellConfigs, func(cfg *ExtConfig) bool { return cfg.Enabled }, func(cfg *ExtConfig) {
		h.markExtension(cfg.Name, "discover-start")
		fill(cfg)
		h.markExtension(cfg.Name, "discover-done")
	})
}

// fillTogether runs fill on every config that include accepts (every config when include is nil), a bounded number at a time, and returns when all
// are done. The extensions are hashed together, as the cells are prepared together (stageCellsInOrder): a Go extension reads the SDK it replaces as
// well, once per extension. The configs keep their order, and so do the plan and every registration after it. A lone accepted config has nothing to
// be filled together with: it is filled on the caller's goroutine, and none is started. include is asked twice about each config.
func fillTogether(configs []ExtConfig, include func(*ExtConfig) bool, fill func(*ExtConfig)) {
	lone, included := -1, 0
	for i := range configs {
		if include == nil || include(&configs[i]) {
			lone = i
			included++
		}
	}
	switch included {
	case 0:
		return
	case 1:
		fill(&configs[lone])
		return
	}
	var running sync.WaitGroup
	slots := make(chan struct{}, maxConcurrentCellPreparations())
	for i := range configs {
		if include != nil && !include(&configs[i]) {
			continue
		}
		slots <- struct{}{}
		running.Go(func() {
			defer func() { <-slots }()
			fill(&configs[i])
		})
	}
	running.Wait()
}

// LoadErrors returns the formatted errors from the most recent LoadAll, for
// surfacing startup extension load/build/register failures in-session. Safe for
// concurrent UI use.
func (h *Host) LoadErrors() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.loadErrors...)
}

// Extensions returns all successfully registered extension structs.
func (h *Host) Extensions() []extension.Extension {
	h.mu.Lock()
	defer h.mu.Unlock()

	var result []extension.Extension
	for _, me := range h.exts {
		if me.ext != nil {
			result = append(result, *me.ext)
		}
	}
	h.sortExtensionsByLoadOrderLocked(result)
	return result
}

func (h *Host) sortExtensionsByLoadOrder(extensions []extension.Extension) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sortExtensionsByLoadOrderLocked(extensions)
}

func (h *Host) sortExtensionsByLoadOrderLocked(extensions []extension.Extension) {
	sortx.Stable(extensions, func(a, b extension.Extension) int {
		orderA, knownA := h.loadOrder[a.Name]
		orderB, knownB := h.loadOrder[b.Name]
		switch {
		case knownA && knownB && orderA != orderB:
			return orderA - orderB
		case knownA != knownB:
			if knownA {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
}

// recordLoadOrder ranks configs by their list position. A reload replaces the
// ranking; a load appends names not yet ranked.
func (h *Host) recordLoadOrder(configs []ExtConfig, replace bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if replace || h.loadOrder == nil {
		h.loadOrder = make(map[string]int, len(configs))
	}
	if replace || h.configSourceInfo == nil {
		h.configSourceInfo = make(map[string]extension.SourceInfo, len(configs))
	}
	if replace || h.configSelectedPath == nil {
		h.configSelectedPath = make(map[string]string, len(configs))
	}
	for _, config := range configs {
		if _, ranked := h.loadOrder[config.Name]; !ranked {
			h.loadOrder[config.Name] = len(h.loadOrder)
		}
		if config.SourceInfo != (extension.SourceInfo{}) {
			h.configSourceInfo[config.Name] = config.SourceInfo
		}
		if config.selectedPath != "" {
			h.configSelectedPath[config.Name] = config.selectedPath
		}
	}
}

// configuredSelectedPath returns the configured authored extension path.
func (h *Host) configuredSelectedPath(name string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.configSelectedPath[name]
}

// extensionSourceInfo returns the SourceInfo configured for me's extension.
func (h *Host) extensionSourceInfo(me *managedExt) extension.SourceInfo {
	if me.config.SourceInfo != (extension.SourceInfo{}) {
		return me.config.SourceInfo
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.configSourceInfo[me.config.Name]
}

// readySourceInfo is the SourceInfo the ready payload carries for me's extension, nil when the host holds none.
func (h *Host) readySourceInfo(me *managedExt) *extension.SourceInfo {
	info := h.extensionSourceInfo(me)
	if info == (extension.SourceInfo{}) {
		return nil
	}
	return &info
}

// ExtensionCount returns the number of loaded subprocess extensions.
func (h *Host) ExtensionCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	count := 0
	for _, me := range h.exts {
		if me.ext != nil {
			count++
		}
	}
	return count
}

// Builder exposes the extension builder so the owner can install policy that
// core cannot reach, such as the staged-SDK freshness check whose reference
// data lives outside core.
func (h *Host) Builder() *Builder { return h.builder }

// BroadcastStateUpdate sends a "state_update" notify to every connected
// subprocess extension with a freshly-snapshotted [StatePayload]. Call this
// after host-side transitions that mutate the synchronous getter surface
// (thinking level, idle state, system prompt,
// flag values, etc.) so extension caches stay accurate.
//
// Safe to call when no extensions are loaded or no UIBridge is wired -
// in that case it is a no-op.
func (h *Host) BroadcastStateUpdate() {
	if h.uiBridge == nil {
		return
	}
	h.mu.Lock()
	type target struct {
		me   *managedExt
		conn *Conn
	}
	targets := make([]target, 0, len(h.exts))
	for _, me := range h.exts {
		if conn := me.connection(); conn != nil {
			targets = append(targets, target{me, conn})
		}
	}
	h.mu.Unlock()
	// Each extension holds its own session-entry cursor, so the payload cannot
	// be shared: every recipient needs the tail it is personally missing.
	for _, t := range targets {
		_ = h.pushStateTo(context.Background(), t.me, t.conn)
	}
}

func readableSessionFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// connStatePushCache tracks what one connection's runtime last received
// in a state_update so pushStateTo can skip identical writes and omit
// catalog fields the recipient already holds. Guarded by the owning
// managedExt's entryCursorMu.
type connStatePushCache struct {
	// gen is me.runtimeStateGen when the push that built this cache began.
	gen uint64
	// lastPayload is the encoded args of the most recent state_update sent.
	lastPayload []byte
	// commands and promptOptions are the catalog encodings the
	// recipient holds; nil means it has not been sent one yet.
	commands      []byte
	promptOptions []byte
	// theme, keybindings and terminalCapabilities are the encodings of the
	// host's presentation state the recipient holds, and systemPrompt is the
	// prompt it holds.
	theme                any
	keybindings          any
	terminalCapabilities *TerminalCapabilitiesPayload
	systemPrompt         string
	hasSystemPrompt      bool
}

// pushedState is the state_update body: the snapshot with a systemPrompt that can be omitted. A nil SystemPrompt leaves the key out, while a pointer to an empty prompt still sends it, and the shallower field shadows the snapshot's own.
type pushedState struct {
	StatePayload
	SystemPrompt *string `json:"systemPrompt,omitempty"`
}

// stateUpdateBody is the args of a state_update notify.
type stateUpdateBody struct {
	State *pushedState `json:"state"`
}

// runtimeStateMutated records that extName's runtime changed its replicated state before the host did, so the next push to it is a full snapshot.
func (h *Host) runtimeStateMutated(extName string) {
	h.mu.Lock()
	me := h.exts[extName]
	h.mu.Unlock()
	if me != nil {
		me.runtimeStateGen.Add(1)
	}
}

// pushStateTo sends me's state on conn, one of me's connections.
func (h *Host) pushStateTo(ctx context.Context, me *managedExt, conn *Conn) error {
	return h.pushState(ctx, me, conn, false)
}

// pushState is pushStateTo for a caller that already holds me.entryCursorMu when cursorHeld is set, as a watchSessionLog call does through its reply.
//
//pig:hotpath
func (h *Host) pushState(ctx context.Context, me *managedExt, conn *Conn, cursorHeld bool) (err error) {
	if h.uiBridge == nil || me == nil || conn == nil {
		return nil
	}
	if conn.withholdState() {
		// The ready payload is conn's first state, and sendReady pushes what is owed after it.
		return nil
	}
	// The epoch is read before the snapshot, so the snapshot holds every change up to it.
	epoch := h.hostStateEpoch.Load()
	defer func() {
		if err == nil {
			me.statePushedAt(epoch)
		}
	}()
	if err := h.syncRunSignal(conn); err != nil {
		return err
	}
	if !cursorHeld {
		me.entryCursorMu.Lock()
		defer me.entryCursorMu.Unlock()
	}

	for {
		gen := me.runtimeStateGen.Load()
		subscribed := h.subscribedToSessionLog(me.config.Name)
		includeEntries := subscribed && !me.sessionTransferActive
		registered := me.registration()
		state := h.uiBridge.Snapshot(registered.flagNames, me.entryCursor, includeEntries)
		if state.Session != nil && state.Session.SessionID != me.entrySessionID {
			me.entrySessionID = state.Session.SessionID
			me.entryCursor = 0
			me.entryPairCursor = 0
			me.sessionTransferActive = false
			includeEntries = subscribed
			state = h.uiBridge.Snapshot(registered.flagNames, 0, includeEntries)
		}
		if !subscribed && !me.sessionTransferActive && registered.wantsSessionLog && state.Session != nil && !readableSessionFile(state.Session.SessionFile) {
			h.mu.Lock()
			if h.sessionLogSubs == nil {
				h.sessionLogSubs = make(map[string]struct{})
			}
			h.sessionLogSubs[me.config.Name] = struct{}{}
			h.mu.Unlock()
			includeEntries = true
			state = h.uiBridge.Snapshot(registered.flagNames, me.entryCursor, includeEntries)
		}
		// A Node runtime gives the entries message_end persisted the objects its handlers held; it needs the pair whether or not it holds the log.
		pairsNext := me.entryPairCursor
		var pairs []sessionentry.MessageSeq
		if state.Session != nil && me.hostsNodeRuntime() {
			pairs, pairsNext = h.uiBridge.messageEntries(me.entryPairCursor)
		}
		// Omit catalog and presentation fields the recipient already holds. The
		// runtime's applyState retains keys a state_update leaves out, so the
		// lighter payload is unobservable: every omitted field is identical
		// to the copy the recipient would otherwise keep. A connection without a
		// cache omits nothing, so its push is the full snapshot.
		partial := pushedState{StatePayload: *state, SystemPrompt: &state.SystemPrompt}
		cache := me.lastStatePush[conn]
		if cache != nil && cache.gen != gen {
			cache = nil
		}
		if cache != nil {
			if bytes.Equal(state.Commands, cache.commands) {
				partial.Commands = nil
			}
			if bytes.Equal(state.SystemPromptOptions, cache.promptOptions) {
				partial.SystemPromptOptions = nil
			}
			if equalWireValue(state.Theme, cache.theme) {
				partial.Theme = nil
			}
			if equalWireValue(state.Keybindings, cache.keybindings) {
				partial.Keybindings = nil
			}
			if equalWireValue(state.TerminalCapabilities, cache.terminalCapabilities) {
				partial.TerminalCapabilities = nil
			}
			if cache.systemPrompt == state.SystemPrompt && cache.hasSystemPrompt {
				partial.SystemPrompt = nil
			}
		}
		// lean is the body without every field that can be omitted. A push that
		// sends none of them is the lean body itself, so the common push encodes
		// the state once; the lean body is also the comparison baseline of the
		// next push.
		sendsHeavy := partial.Commands != nil || partial.SystemPromptOptions != nil || partial.Theme != nil || partial.Keybindings != nil || partial.TerminalCapabilities != nil || partial.SystemPrompt != nil
		lean := partial
		lean.Commands, lean.SystemPromptOptions = nil, nil
		lean.Theme, lean.Keybindings, lean.TerminalCapabilities, lean.SystemPrompt = nil, nil, nil, nil
		leanBody, err := json.Marshal(stateUpdateBody{State: &lean})
		if err != nil {
			return err
		}
		if cache != nil && !sendsHeavy && len(pairs) == 0 && bytes.Equal(cache.lastPayload, leanBody) {
			// The write would leave the recipient's copy unchanged. Cursor
			// bookkeeping still applies so a large session log keeps paging.
			if state.Session == nil || !includeEntries {
				return nil
			}
			me.entryCursor = state.Session.EntryCount
			if !state.Session.EntriesRemaining {
				return nil
			}
			continue
		}
		out := leanBody
		if sendsHeavy || len(pairs) > 0 {
			// The message entries are not part of the body the next push is compared with: they are sent once.
			if len(pairs) > 0 {
				session := *partial.Session
				session.MessageEntries = pairs
				partial.Session = &session
			}
			if out, err = json.Marshal(stateUpdateBody{State: &partial}); err != nil {
				return err
			}
		}
		if err := conn.sendAndWait(ctx, &Envelope{
			Type: MsgNotify,
			Notify: &NotifyPayload{
				Method: "state_update",
				Args:   out,
			},
		}); err != nil {
			return err
		}
		// An omitted field is identical to the cached copy by construction, so
		// recording the fresh value keeps the recipient view exact.
		if me.lastStatePush == nil {
			me.lastStatePush = make(map[*Conn]*connStatePushCache)
		}
		for held := range me.lastStatePush {
			if held.closed.Load() {
				delete(me.lastStatePush, held)
			}
		}
		me.entryPairCursor = pairsNext
		me.lastStatePush[conn] = &connStatePushCache{gen: gen, lastPayload: leanBody, commands: state.Commands, promptOptions: state.SystemPromptOptions, theme: state.Theme, keybindings: state.Keybindings, terminalCapabilities: state.TerminalCapabilities, systemPrompt: state.SystemPrompt, hasSystemPrompt: true}
		if state.Session == nil || !includeEntries {
			return nil
		}
		me.entryCursor = state.Session.EntryCount
		if !state.Session.EntriesRemaining {
			return nil
		}
	}
}

// ProviderNames returns provider names registered by a loaded extension.
func (h *Host) ProviderNames(extName string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	me, ok := h.exts[extName]
	if !ok || len(me.providerNames) == 0 {
		return nil
	}
	return append([]string(nil), me.providerNames...)
}

// OAuthProviderNames returns runtime-registered OAuth provider IDs owned by an extension.
func (h *Host) OAuthProviderNames(extName string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	me, ok := h.exts[extName]
	if !ok {
		return nil
	}
	return append([]string(nil), me.oauthProviderNames...)
}

// extensionPathOf is the path the named extension was selected from, which ExtensionError shows; an unknown name is its own path.
func (h *Host) extensionPathOf(name string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if me := h.exts[name]; me != nil {
		path, _ := extensionSourcePaths(me.config)
		return path
	}
	return name
}

// FlagDefault returns the first committed default for a flag registered by the named extension.
func (h *Host) FlagDefault(extName, flagName string) any {
	return h.resolveFlagValue(extName, flagName, nil)
}

func (h *Host) resolveFlagValue(extName, flagName string, override any) any {
	h.mu.Lock()
	defer h.mu.Unlock()
	if extName != "" {
		me := h.exts[extName]
		if me == nil || me.ext == nil {
			return nil
		}
		if _, registered := me.ext.RegisteredFlag(flagName); !registered {
			return nil
		}
	}
	if override != nil {
		return override
	}
	var value any
	var firstName string
	firstRank := int(^uint(0) >> 1)
	for name, me := range h.exts {
		if me.ext == nil {
			continue
		}
		candidate, exists := me.registration().flagDefaults[flagName]
		if !exists {
			continue
		}
		rank, known := h.loadOrder[name]
		if !known {
			rank = int(^uint(0) >> 1)
		}
		if firstName == "" || rank < firstRank || (rank == firstRank && name < firstName) {
			value, firstName, firstRank = candidate, name, rank
		}
	}
	return value
}

// QuarantinedCells returns a snapshot of packed runtime cells disabled after a crash.
func (h *Host) QuarantinedCells() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]string, len(h.quarantinedCells))
	maps.Copy(out, h.quarantinedCells)
	return out
}

// The notifications a Node process sends when its event loop drained after input ended. Each goes out on every connection the process hosts.
const (
	// notifyRuntimeDrained reports a pending quit session_shutdown handler whose event loop drained: Pi's loop-drain exit.
	notifyRuntimeDrained = "runtime_drained"
	// notifyRuntimeQuitYield reports a post-disposal boundary that suspended beyond its immediately fulfilled continuations: Pi's exit at the stdout flush.
	notifyRuntimeQuitYield = "runtime_quit_yield"
	// notifyRuntimeCommandsDrained reports the drained event loop of a process that has no pending quit handler: nothing keeps its loop alive, whatever it has left unanswered, and that can be nothing at all. It covers the commands the process had started; the host marks them on each connection as the report arrives. The report does not end the host by itself: each connection records that its process holds nothing (Conn.holdsLoop), which the quit's evaluation reads (evaluateLoopDrain). A process sends it only after runtime_input_end, once per drained loop, and again after it ran again.
	notifyRuntimeCommandsDrained = "runtime_commands_drained"
)

func isRuntimeDrainNotify(method string) bool {
	return method == notifyRuntimeDrained || method == notifyRuntimeQuitYield || method == notifyRuntimeCommandsDrained
}

// applyRuntimeDrain acts on a completed runtime_drained or runtime_quit_yield report of me's process. A runtime_commands_drained report is not applied to the process: each connection marks the commands its runtime had started (Conn.requestsDrained), and the report does not end the host, because without a pending quit handler Pi exits at the stdout flush, which the shutdown path applies itself.
//
// runtime_drained is the loop-drain checkpoint of a pending quit handler: Pi exits when its single loop empties, so every process's unanswered commands now count as Pi's loop counts them.
//
// runtime_quit_yield is Pi's exit at the flush, so it applies the flush checkpoint and leaves the flush rule in force for the commands that are still running. The process did not report its loop drained, so its Node commands keep their own window reports. Only the handler of both kinds takes it (SetRuntimeDrainHandler).
//
// The handlers do not run at the runtime_drained report itself: Pi's one loop holds every extension's timers and sockets, and pig's extensions run in several processes, so the host first asks whether any other runtime still holds the loop (evaluateLoopDrain).
func (h *Host) applyRuntimeDrain(me *managedExt, method string) {
	switch method {
	case notifyRuntimeCommandsDrained:
		return
	case notifyRuntimeDrained:
		h.markLoopDrained()
		h.loopDrainPending.Store(true)
		h.evaluateLoopDrain()
		return
	case notifyRuntimeQuitYield:
		h.FlushCommands()
	}
	h.mu.Lock()
	handler := h.runtimeDrainHandler
	h.mu.Unlock()
	if handler != nil {
		handler()
	}
}

// evaluateLoopDrain hands the drained loop to the process owner once a pending handler's Node process has reported its loop drained and no runtime of the host holds what Pi's one event loop would stay alive for (Conn.holdsLoop): every Node process has reported its own drained loop since it last ran, and no other runtime has a command in flight. Pi 1.5.2 under tmux, a session_shutdown handler that never settles beside a second extension: with an interval or a listening socket the process does not exit; with a 3 s timer it exits 0 after 3.09 s; with a command in flight on a TCP read it exits 53 ms after the read ends; with a pending promise it exits at once.
//
// The host evaluates at each report, at the end of each request of a runtime that reports no loop, and at each connection's end. Until a pending handler's process has reported (loopDrainPending) there is nothing to evaluate: a dispose that can return ends the process itself. The handlers run once.
func (h *Host) evaluateLoopDrain() {
	if !h.loopDrainPending.Load() {
		return
	}
	h.mu.Lock()
	if h.loopDrainActed {
		h.mu.Unlock()
		return
	}
	for _, me := range h.exts {
		conn := me.connection()
		if conn == nil || conn.closed.Load() {
			continue
		}
		if _, gone := h.closedConns[conn]; gone {
			continue
		}
		if conn.holdsLoop(me.hostsNodeRuntime()) {
			h.mu.Unlock()
			return
		}
	}
	h.loopDrainActed = true
	loop, both := h.runtimeLoopDrainHandler, h.runtimeDrainHandler
	h.mu.Unlock()
	if loop != nil {
		loop()
	}
	if both != nil {
		both()
	}
}

// runtimeCommandsDrained marks the commands that conn's runtime had started when it reported its event loop drained, after the calls it sent before the report applied, and reports whether the report is the commands report, which needs nothing else. A runtime_drained report covers the commands too; it is then applied to the process.
func (h *Host) runtimeCommandsDrained(conn *Conn, lanes *callLanes, report *Envelope) bool {
	if !coversStartedRequests(report.Notify.Method) {
		return false
	}
	lanes.barrier()
	conn.requestsDrained(report)
	return report.Notify.Method == notifyRuntimeCommandsDrained
}

// goDrainTask runs fn as a task Shutdown joins: a drain finish or a crash-restart backoff, and reports whether it started. Once Shutdown waits, nothing is left to act on either, so fn does not run.
func (h *Host) goDrainTask(fn func()) bool {
	h.drainTasksMu.Lock()
	defer h.drainTasksMu.Unlock()
	if h.drainTasksClosed {
		return false
	}
	h.drainTasks.Go(fn)
	return true
}

// SetRuntimeDrainHandler installs the process-owner callback for a Node event-loop drain after input end: a drained loop that no runtime holds any more (evaluateLoopDrain), and a quit yield, Pi's exit at the stdout flush. A drain is not handler completion; the callback must not resume pending extension work.
func (h *Host) SetRuntimeDrainHandler(fn func()) {
	h.mu.Lock()
	h.runtimeDrainHandler = fn
	h.mu.Unlock()
}

// SetRuntimeLoopDrainHandler installs the process-owner callback for a drained loop alone, for an owner that has no exit at the stdout flush: Pi's interactive quit ends in its drained loop or returns from its dispose. A quit yield does not run it.
func (h *Host) SetRuntimeLoopDrainHandler(fn func()) {
	h.mu.Lock()
	h.runtimeLoopDrainHandler = fn
	h.mu.Unlock()
}

// runtimeDrainKey names one report of one Node process. A process reports at most once per kind.
type runtimeDrainKey struct {
	process any
	method  string
}

// runtimeDrainReports collects one report of one Node process. pending holds the host's own view of the process's open connections that have neither reported nor closed. accepted records that a report reached a live generation.
type runtimeDrainReports struct {
	pending  map[*Conn]struct{}
	accepted bool
}

// noteRuntimeDrain records that conn delivered its process's method report and reports whether the host may act on it now. The Node process reports on every connection it hosts, and the host waits for each connection it holds for that process, counted at the first report, to report or close: a connection's frames arrive in order, so the host has then handled every response the process wrote before it drained. A report of a generation the host no longer accepts counts as delivered but does not by itself trigger the drain.
func (h *Host) noteRuntimeDrain(me *managedExt, conn *Conn, method string, accepted bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := runtimeDrainKey{process: processIdentity(me), method: method}
	reports := h.runtimeDrains[key]
	if reports == nil {
		reports = &runtimeDrainReports{pending: make(map[*Conn]struct{})}
		for _, member := range h.exts {
			if c := member.connection(); c != nil && processIdentity(member) == key.process && !c.closed.Load() {
				if _, gone := h.closedConns[c]; !gone {
					reports.pending[c] = struct{}{}
				}
			}
		}
		if h.runtimeDrains == nil {
			h.runtimeDrains = make(map[runtimeDrainKey]*runtimeDrainReports)
		}
		h.runtimeDrains[key] = reports
	}
	reports.accepted = reports.accepted || accepted
	return h.completeRuntimeDrainLocked(key, reports, conn)
}

// noteRuntimeConnClosed records that conn closed and returns the reports of its process that this close completes. A close before the first report is remembered, so the process's later report does not wait for a connection that is gone. Only the drain reads it, so nothing is kept before input ended.
func (h *Host) noteRuntimeConnClosed(me *managedExt, conn *Conn) []string {
	if !h.inputHasEnded() {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closedConns == nil {
		h.closedConns = make(map[*Conn]struct{})
	}
	h.closedConns[conn] = struct{}{}
	process := processIdentity(me)
	var completed []string
	for _, method := range []string{notifyRuntimeDrained, notifyRuntimeQuitYield} {
		key := runtimeDrainKey{process: process, method: method}
		if reports := h.runtimeDrains[key]; reports != nil && h.completeRuntimeDrainLocked(key, reports, conn) {
			completed = append(completed, method)
		}
	}
	return completed
}

func (h *Host) completeRuntimeDrainLocked(key runtimeDrainKey, reports *runtimeDrainReports, conn *Conn) bool {
	delete(reports.pending, conn)
	if len(reports.pending) > 0 {
		return false
	}
	delete(h.runtimeDrains, key)
	return reports.accepted
}

// commandFlight is one extension command request that has not returned. Its fields are guarded by Host.commandFlightMu.
type commandFlight struct {
	node bool
	// drained records that the command's Node process reported its event loop drained after it had started the command.
	drained   bool
	suspended bool
	// answered records that the runtime's response reached the connection; held records that the response waits for a quit handler after stdin ended.
	answered bool
	held     bool
	// dialogs and calls count the host calls the command has in flight that the host itself serves: a user dialog, and any other call that Pi's loop stays alive for (a child process, a session change, a model call). The host counts them from the call frames it applies, so the count does not depend on any request_state report.
	dialogs int
	calls   int
}

// countsSuspended reports whether the join may treat the command as unable to respond. The caller holds commandFlightMu.
//
// A Node process that reported its own event loop drained after it started the command cannot answer it, whatever the loop-drain checkpoint says. A command the process received after its report is not covered by it.
//
// Otherwise, before the loop-drain checkpoint, a command the runtime reports suspended cannot respond. An answered command responds unless its response is held, so it is not suspended in the join's sense while the goroutine that delivers the response has not decided to hold it.
//
// After the loop-drain checkpoint Pi's single loop is alive for anything but a dialog. A Node command of a process that has not reported its loop drained still counts as able to answer, and the process reports when nothing keeps it alive. A command of another runtime counts suspended while its only outstanding host calls are dialogs, which stdin can no longer answer, and an answered command only when its response is held.
func (h *Host) countsSuspended(f *commandFlight) bool {
	if f.node && f.drained {
		return !f.answered || f.held
	}
	if h.draining {
		if f.answered {
			return f.held
		}
		return !f.node && f.dialogs > 0 && f.calls == 0
	}
	return f.suspended && (!f.answered || f.held)
}

// unansweredAtInputEnd reports whether the command cannot answer when Pi reads stdin's end. A runtime with no microtask continuation still runs the command, so nothing is left that can settle. A Node command reports its own window, but that report follows every earlier call of its connection, including an exec that runs for seconds, so a Node command whose host call is a child process, a dialog or another call Pi's loop waits on is counted from the call frame, which precedes the report. The caller holds commandFlightMu.
func (h *Host) unansweredAtInputEnd(f *commandFlight) bool {
	return !f.answered && (!f.node || f.dialogs > 0 || f.calls > 0)
}

// markLoopDrained takes the loop-drain checkpoint of a pending quit handler whose Node process reported its event loop drained. Pi runs every extension in one event loop, which drains only when nothing keeps it alive: a child process, a timer, I/O or a session change does, and a dialog, which stdin can no longer answer, does not. From the checkpoint the wait for the commands spans every process: a response still in flight from another process is awaited, and a command that waits on exec or another host call keeps answering. Unlike FlushCommands, which follows stdin's end within microtasks and one tick, it marks no command suspended by itself.
func (h *Host) markLoopDrained() {
	h.commandFlightMu.Lock()
	h.draining = true
	h.commandFlightMu.Unlock()
	h.notifyCommandSuspended()
}

// setCommandDrained records, on the host goroutine that handles the command's connection, that the command's Node process reported its event loop drained after it started the command.
func (h *Host) setCommandDrained(f *commandFlight) {
	h.commandFlightMu.Lock()
	before := h.countsSuspended(f)
	f.drained = true
	changed := before != h.countsSuspended(f)
	h.commandFlightMu.Unlock()
	if changed {
		h.notifyCommandSuspended()
	}
}

func (me *managedExt) hostsNodeRuntime() bool {
	if me.packedProcess != nil {
		return me.packedProcess.node
	}
	me.procMu.Lock()
	defer me.procMu.Unlock()
	return me.nodeRuntime
}

func (h *Host) beginCommandFlight(me *managedExt) *commandFlight {
	f := &commandFlight{node: me.hostsNodeRuntime()}
	h.commandFlightMu.Lock()
	if h.commandFlights == nil {
		h.commandFlights = make(map[*commandFlight]struct{})
	}
	h.commandFlights[f] = struct{}{}
	h.commandFlightMu.Unlock()
	if !f.node {
		h.notifyCommandWindow()
	}
	return f
}

func (h *Host) endCommandFlight(f *commandFlight) {
	h.commandFlightMu.Lock()
	delete(h.commandFlights, f)
	was, windowWas := h.countsSuspended(f), h.unansweredAtInputEnd(f)
	h.commandFlightMu.Unlock()
	if was {
		h.notifyCommandSuspended()
	} else if windowWas {
		h.notifyCommandWindow()
	}
}

func (h *Host) notifyCommandSuspended() {
	h.commandNotifyMu.Lock()
	defer h.commandNotifyMu.Unlock()
	h.commandFlightMu.Lock()
	// pig additive (D19): the window count (see SetCommandWindowHandler) accompanies the suspended count.
	suspended, windowSuspended := 0, 0
	for f := range h.commandFlights {
		if h.countsSuspended(f) {
			suspended++
		}
		if h.countsSuspended(f) || h.unansweredAtInputEnd(f) {
			windowSuspended++
		}
	}
	handler, windowHandler := h.commandSuspendHandler, h.commandWindowHandler
	h.commandFlightMu.Unlock()
	if handler != nil {
		handler(suspended)
	}
	if windowHandler != nil {
		windowHandler(windowSuspended)
	}
}

// notifyCommandWindow delivers the window count alone, for a change that leaves the suspended count as it was.
func (h *Host) notifyCommandWindow() {
	h.commandNotifyMu.Lock()
	defer h.commandNotifyMu.Unlock()
	h.commandFlightMu.Lock()
	windowSuspended := 0
	for f := range h.commandFlights {
		if h.countsSuspended(f) || h.unansweredAtInputEnd(f) {
			windowSuspended++
		}
	}
	handler := h.commandWindowHandler
	h.commandFlightMu.Unlock()
	if handler != nil {
		handler(windowSuspended)
	}
}

// setCommandAnswered records, on the connection's read loop, that the command's response arrived. The frames after it are read later, so a runtime-drained notification cannot overtake the delivery of the response.
func (h *Host) setCommandAnswered(f *commandFlight) {
	h.commandFlightMu.Lock()
	before, windowBefore := h.countsSuspended(f), h.unansweredAtInputEnd(f)
	f.answered = true
	changed, windowChanged := before != h.countsSuspended(f), windowBefore != h.unansweredAtInputEnd(f)
	h.commandFlightMu.Unlock()
	if changed {
		h.notifyCommandSuspended()
	} else if windowChanged {
		h.notifyCommandWindow()
	}
}

// setHostCall records, on a host goroutine that applies the command's call, that the command started (delta 1) or finished (delta -1) a host call. A user dialog is counted apart from every other call the host serves. The count runs from the call's frame, in arrival order, so a drain notification that follows the frame counts the call.
func (h *Host) setHostCall(f *commandFlight, dialog bool, delta int) {
	h.commandFlightMu.Lock()
	before, windowBefore := h.countsSuspended(f), h.unansweredAtInputEnd(f)
	if dialog {
		f.dialogs += delta
	} else {
		f.calls += delta
	}
	changed, windowChanged := before != h.countsSuspended(f), windowBefore != h.unansweredAtInputEnd(f)
	h.commandFlightMu.Unlock()
	if changed {
		h.notifyCommandSuspended()
	} else if windowChanged {
		h.notifyCommandWindow()
	}
}

// setCommandHeld records whether the command's response waits for a suspended quit handler.
func (h *Host) setCommandHeld(f *commandFlight, held bool) {
	h.commandFlightMu.Lock()
	before := h.countsSuspended(f)
	f.held = held
	changed := before != h.countsSuspended(f)
	h.commandFlightMu.Unlock()
	if changed {
		h.notifyCommandSuspended()
	}
}

// setCommandSuspended records that the runtime reports the command suspended: its event-loop window closed unresponded.
func (h *Host) setCommandSuspended(f *commandFlight, suspended bool) {
	h.commandFlightMu.Lock()
	before := h.countsSuspended(f)
	f.suspended = suspended
	changed := before != h.countsSuspended(f)
	h.commandFlightMu.Unlock()
	if changed {
		h.notifyCommandSuspended()
	}
}

func (h *Host) quitSuspended() chan struct{} {
	if h.quitSuspendedCh == nil {
		h.quitSuspendedCh = make(chan struct{})
	}
	return h.quitSuspendedCh
}

// setQuitHandlerSuspended records that a quit session_shutdown handler is suspended after its event-loop window: in Pi its wait keeps the process alive, so suspended commands can still settle and respond.
// pig divergence (D85): the suspended quit handler keeps only this runtime process's commands alive; Pi's single process keeps every extension's command alive.
func (h *Host) setQuitHandlerSuspended() {
	h.commandFlightMu.Lock()
	defer h.commandFlightMu.Unlock()
	ch := h.quitSuspended()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// inputHasEnded reports whether EndInput ran. Only then can a runtime's suspension report change what a command or quit handler response does.
func (h *Host) inputHasEnded() bool {
	h.commandFlightMu.Lock()
	defer h.commandFlightMu.Unlock()
	return h.inputEnded
}

// withCommandSuspension has a command request report its runtime's suspension to the command's flight. Before input ends a suspension cannot hold the response, so the response does not wait for the delivery of a suspension, which waits for every earlier call of the connection, including another request's exec or model stream that has not finished.
func (h *Host) withCommandSuspension(ctx context.Context, f *commandFlight) context.Context {
	ctx = withRequestAnswered(ctx, func() { h.setCommandAnswered(f) })
	ctx = withRequestHostCalls(ctx, func(dialog bool, delta int) { h.setHostCall(f, dialog, delta) })
	ctx = withRequestDrained(ctx, func() { h.setCommandDrained(f) })
	return withRequestSuspension(ctx, func(suspended bool) { h.setCommandSuspended(f, suspended) }, h.inputHasEnded)
}

// heldAfterInputEnd reports whether the command's response must not be delivered: input ended and the command is suspended, so Pi has exited before its continuation could run.
func (h *Host) heldAfterInputEnd(f *commandFlight) bool {
	h.commandFlightMu.Lock()
	defer h.commandFlightMu.Unlock()
	return h.inputEnded && f.suspended
}

// SetCommandSuspendHandler installs the process-owner callback that receives how many in-flight extension commands are suspended: a Node command whose runtime reported its event-loop window closed unresponded, or a command of another runtime that was running at the checkpoint. The callback runs on host goroutines, must not block, and must not resume or cancel the command.
func (h *Host) SetCommandSuspendHandler(fn func(suspended int)) {
	h.commandFlightMu.Lock()
	h.commandSuspendHandler = fn
	h.commandFlightMu.Unlock()
}

// pig additive (D19): Pi has no window count because it exits only after the microtasks of the commands it read; the host counts them for runtimes that are other processes.
// tailFlight is one in-flight handler request of a chain Pi awaits without reading stdin: an agent_before_settle or agent_settled handler, or a handler of a reload (reloadChainEvent).
type tailFlight struct {
	node      bool
	suspended bool
}

// beginTailFlight records a settle-tail handler request of me.
func (h *Host) beginTailFlight(me *managedExt) *tailFlight {
	f := &tailFlight{node: me.hostsNodeRuntime()}
	h.commandFlightMu.Lock()
	if h.tailFlights == nil {
		h.tailFlights = make(map[*tailFlight]struct{})
	}
	h.tailFlights[f] = struct{}{}
	waits := h.tailWaitsLocked(f)
	h.commandFlightMu.Unlock()
	if waits {
		h.notifySettleTail()
	}
	return f
}

// setTailSuspended records the runtime's report that the handler's window closed unresponded.
func (h *Host) setTailSuspended(f *tailFlight) {
	h.commandFlightMu.Lock()
	_, live := h.tailFlights[f]
	changed := live && !h.tailWaitsLocked(f)
	if live {
		f.suspended = true
	}
	h.commandFlightMu.Unlock()
	if changed {
		h.notifySettleTail()
	}
}

func (h *Host) endTailFlight(f *tailFlight) {
	h.commandFlightMu.Lock()
	delete(h.tailFlights, f)
	was := h.tailWaitsLocked(f)
	h.commandFlightMu.Unlock()
	if was {
		h.notifySettleTail()
	}
}

// tailWaitsLocked reports whether the handler waits on something Pi serves stdin during: a Node handler whose window closed, or, once input ended, a still-running handler of a runtime with no microtask continuation, as FlushCommands counts its commands. The caller holds commandFlightMu.
//
// A settle-tail handler of a runtime with no microtask continuation does not hold the RPC exit after input ended, where Pi's process stays while the handler holds a handle.
//
// pig divergence (D649): a settle-tail handler of a runtime with no microtask continuation (Go, Rust, Python, Lisp) does not hold the RPC exit after input ended, where Pi's process stays while the handler holds a handle (docs/parity/divergences/D649.md).
func (h *Host) tailWaitsLocked(f *tailFlight) bool {
	return f.suspended || (!f.node && h.inputEnded)
}

func (h *Host) notifySettleTail() {
	h.commandNotifyMu.Lock()
	defer h.commandNotifyMu.Unlock()
	h.commandFlightMu.Lock()
	waiting := 0
	for f := range h.tailFlights {
		if h.tailWaitsLocked(f) {
			waiting++
		}
	}
	handler := h.settleTailHandler
	h.commandFlightMu.Unlock()
	if handler != nil {
		handler(waiting)
	}
}

// pig additive (D19): Pi reads stdin while a settle-tail handler waits on a timer or I/O; only the host sees that wait in a runtime that is another process.
// SetSettleTailHandler installs the process-owner callback that receives how many in-flight agent_before_settle and agent_settled handlers, and handlers of a reload (reloadChainEvent), wait on something during which Pi's event loop reads stdin: a Node handler whose window closed unresponded and, after EndInput, a still-running handler of a runtime with no microtask continuation. The callback runs on host goroutines and must not block.
func (h *Host) SetSettleTailHandler(fn func(suspended int)) {
	h.commandFlightMu.Lock()
	h.settleTailHandler = fn
	h.commandFlightMu.Unlock()
}

// SetBackgroundCallGate installs the embedder's hold on the UI calls that no request started. Pi runs a timer or I/O callback only when its event loop turns, so a toast an extension deferred with setTimeout(0) while the host runs one chain of awaited handlers (a replacement's session_start, then its command's response) reaches the output after the chain's end, whereas this runtime's timer fires while the host's next dispatch crosses the process boundary. gate returns nil when such a call may run now, or a channel that closes when it may. The gate runs on host goroutines and must not block.
func (h *Host) SetBackgroundCallGate(gate func() <-chan struct{}) {
	if gate == nil {
		h.backgroundGate.Store(nil)
		return
	}
	h.backgroundGate.Store(&gate)
}

// SetPostAckGate installs the embedder's hold on post-acknowledgment fire-and-forget output calls made by an unawaited event handler. Pi writes the RPC command reply in the microtask checkpoint before libuv resumes the handler's awaited I/O callback; gate returns nil when no command reply is pending for event, or a channel that closes once that reply is written. The gate runs on request goroutines and must not block.
func (h *Host) SetPostAckGate(gate func(event string) <-chan struct{}) {
	if gate == nil {
		h.postAckGate.Store(nil)
		return
	}
	h.postAckGate.Store(&gate)
}

// SetCommandWindowHandler installs the process-owner callback that receives how many in-flight extension commands Pi's process would have left unanswered when it reads stdin's end: those that count suspended, and those of a runtime with no microtask continuation that are still running (FlushCommands applies the same rule to the flights themselves later). A Node command is not counted until its runtime reports its window closed, which it does only after runtime_input_end. The callback runs on host goroutines, must not block, and must not resume or cancel the command.
func (h *Host) SetCommandWindowHandler(fn func(suspended int)) {
	h.commandFlightMu.Lock()
	h.commandWindowHandler = fn
	h.commandFlightMu.Unlock()
}

// SetTimerTurns gives the host the owner's model of Pi's event loop (D189). A host call that the runtime marks Timer runs when the loop would run the timer or immediate that made it: while the agent's run chains microtasks it waits (jsloop.Turns). Without it such a call runs on arrival.
func (h *Host) SetTimerTurns(turns *jsloop.Turns) {
	if previous := h.timerTurns.Swap(turns); previous != turns && turns != nil {
		turns.ObserveDefer(h.sendTimerDefer, h.awaitTimerDefer)
	}
}

// timerDeferConns returns the connections of every Node runtime of the host.
func (h *Host) timerDeferConns() []*Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	conns := make([]*Conn, 0, len(h.exts))
	for _, me := range h.exts {
		if conn := me.connection(); conn != nil && me.hostsNodeRuntime() {
			conns = append(conns, conn)
		}
	}
	return conns
}

// sendTimerDefer tells every Node runtime of the host whether it must hold its timer and immediate callbacks (NotifyTimerDefer). The frames of one host keep the order of the changes, and each precedes the requests the host sends after the change.
func (h *Host) sendTimerDefer(deferring bool) {
	for _, conn := range h.timerDeferConns() {
		args, err := json.Marshal(TimerDeferArgs{On: deferring, Seq: conn.timerDefer.next()})
		if err != nil {
			continue
		}
		_ = conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: NotifyTimerDefer, Args: args}})
	}
}

// awaitTimerDefer returns once every Node runtime applied the frames sendTimerDefer sent (NotifyTimerDeferAck), or ended, or ctx ended.
func (h *Host) awaitTimerDefer(ctx context.Context) {
	for _, conn := range h.timerDeferConns() {
		conn.timerDefer.await(ctx, conn.Done())
	}
}

// FlushCommands is the stdout-flush checkpoint of an RPC shutdown. Pi's flush follows stdin's end within microtasks and one tick, so a runtime with no microtask continuation has nothing that can still settle: its command still running counts as suspended. A Node runtime reports its own commands as their windows close. A command that settled or answered before the checkpoint responds normally. It does not cancel requests or synthesize responses.
func (h *Host) FlushCommands() {
	// pig additive (D19): only the host can apply Pi's flushRawStdout boundary (output-guard.ts:105-108) to a runtime that reports no event-loop window.
	h.commandFlightMu.Lock()
	for f := range h.commandFlights {
		if !f.node && !f.answered {
			f.suspended = true
		}
	}
	h.commandFlightMu.Unlock()
	h.notifyCommandSuspended()
}

// EndInput records that no further terminal or RPC input can arrive and tells each hosted Node runtime with runtime_input_end, which releases its command-suspension and loop-drain reports. The host applies stdin's end to other runtimes' commands itself (FlushCommands). This does not cancel requests or synthesize responses.
func (h *Host) EndInput() {
	// pig additive (D19): the subprocess transport is not an upstream event-loop keepalive after stdin ends.
	h.commandFlightMu.Lock()
	h.inputEnded = true
	h.commandFlightMu.Unlock()
	h.notifyCommandWindow()
	h.notifySettleTail()
	h.mu.Lock()
	var connections []*Conn
	for _, me := range h.exts {
		if me.inNodeRealm() {
			connections = append(connections, me.connection())
		}
	}
	h.mu.Unlock()
	for _, conn := range connections {
		if conn != nil {
			_ = conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: "runtime_input_end"}})
		}
	}
}

// TerminateProcesses kills hosted processes without running extension callbacks or waiting for their handlers, then waits for each process to be reaped, which includes the copy of what it wrote to its output pipes. It is only for a host process that is about to exit; ordinary owners use Shutdown to release all resources.
// pig additive (D19): the process exits right after this returns, and an extension's console output the host has not yet copied to the terminal and the extension's log would be lost with it; Pi writes it inside its own process, so a write made before its exit is never lost. The wait is bounded by processWaitDelay for all processes together: a process that does not end, or a descendant that keeps an output pipe open, loses the rest of its output after one line on stderr says so.
func (h *Host) TerminateProcesses() { TerminateHostProcesses(h) }

// TerminateHostProcesses is TerminateProcesses for every host of one exiting process: it kills the processes of all hosts first, then waits for them against ONE bound that starts before the first kill, so hosts with a stuck pipe hold the exit for one bound in all, and the dropped-output line comes once with the total count. pig additive (D19). Every Host of a process has the same drain bound in production (processWaitDelay, D56; waitDelay is a test override), so no process is ended by a shorter bound than the shared one.
func TerminateHostProcesses(hosts ...*Host) {
	var bound time.Duration
	for _, h := range hosts {
		bound = max(bound, h.processWaitDelay())
	}
	if len(hosts) == 0 {
		return
	}
	start := time.Now()
	timer := time.NewTimer(bound)
	deadline := start.Add(bound)
	var reaped []reapedProcess
	var logs []*processStderrLog
	for _, h := range hosts {
		hostReaped, hostLogs := h.killProcesses()
		reaped = append(reaped, hostReaped...)
		logs = append(logs, hostLogs...)
	}
	awaitReaped(reaped, timer, deadline, bound)
	// The host process ends right after this: a log is kept only for a failure that was reported, and this exit is not one. The
	// processes are ended, so nothing writes to the files, and no goroutine is left to remove them that the exit would outrun.
	for _, log := range logs {
		log.remove()
	}
	// The fused extensions run in this process and no process of theirs was killed, so the log their SDK created for a diagnostic is removed here, as Shutdown removes it. The host process exits without Shutdown (RPC mode ends with os.Exit, as Pi's process.exit does), so each Host's private socket directory is removed here too.
	for _, h := range hosts {
		h.fusedLog.remove()
		h.removeSockRuntimeDir()
	}
}

// errSockRuntimeRemoved is what a Host asks for a socket path after TerminateHostProcesses removed its directory.
var errSockRuntimeRemoved = errors.New("the Host's socket directory was removed by TerminateHostProcesses")

// removeSockRuntimeDir removes the Host's private socket directory and keeps the Host from making one afterwards: it is the transition to the removed state, under the lock every allocation takes. Calling it again does nothing more.
func (h *Host) removeSockRuntimeDir() {
	h.sockMu.Lock()
	defer h.sockMu.Unlock()
	h.sockRemoved = true
	if h.sockRuntimeDir != "" {
		_ = os.RemoveAll(h.sockRuntimeDir)
	}
}

// reapedTimeSource reports when a hosted process finished ending once its exit channel is closed.
type reapedTimeSource interface {
	exitReapedAt() time.Time
}

// reapedProcess is one hosted process that TerminateHostProcesses waits to finish ending.
type reapedProcess struct {
	done   <-chan struct{}
	reaper reapedTimeSource // Valid once done is closed: when the process finished ending. The two reaper paths (host.go exitedCh and packed_go.go waitDone) always set reapedAt before closing done; a zero time means the process never ran.
}

// killProcesses kills the processes of h and returns the processes to wait for and the stderr logs of the processes it killed.
func (h *Host) killProcesses() ([]reapedProcess, []*processStderrLog) {
	h.shuttingDown.Store(true)
	h.mu.Lock()
	processes := make(map[*os.Process]struct{})
	trees := make(map[*processTree]struct{})
	var reaped []reapedProcess
	for _, me := range h.exts {
		if conn := me.connection(); conn != nil {
			conn.terminating.Store(true)
		}
		if proc, tree := me.processHandle(); tree != nil {
			trees[tree] = struct{}{}
		} else if proc != nil {
			processes[proc] = struct{}{}
		}
		if exited := me.exited(); exited != nil {
			reaped = append(reaped, reapedProcess{done: exited, reaper: me})
		}
	}
	logs := make(map[*processStderrLog]struct{})
	// A cell that is still starting is in packedProcesses only, a started one also in watchedPacked, and a replaced one in watchedPacked only.
	states := make(map[*packedProcessState]struct{}, len(h.packedProcesses)+len(h.watchedPacked))
	for _, process := range h.packedProcesses {
		states[process] = struct{}{}
	}
	for process := range h.watchedPacked {
		states[process] = struct{}{}
	}
	for process := range states {
		if process.processTree != nil {
			trees[process.processTree] = struct{}{}
		} else if process.cmd != nil && process.cmd.Process != nil {
			processes[process.cmd.Process] = struct{}{}
		}
		if process.cmd != nil && process.cmd.Process != nil {
			reaped = append(reaped, reapedProcess{done: process.startWait(), reaper: process})
		}
		if process.stderrLog != nil {
			logs[process.stderrLog] = struct{}{}
		}
	}
	h.mu.Unlock()
	for tree := range trees {
		_ = tree.Kill()
	}
	for process := range processes {
		_ = process.Kill()
	}
	return reaped, slices.Collect(maps.Keys(logs))
}

// awaitReaped waits until every process in reaped has been reaped or timer fired, and says on stderr when any process did not finish ending before deadline. Comparing reapedAt against deadline counts a process whose own drain timer closed done after deadline before timer.C woke this goroutine, including when every channel had already closed.
func awaitReaped(reaped []reapedProcess, timer *time.Timer, deadline time.Time, bound time.Duration) {
	defer timer.Stop()
	report := func() {
		pending := 0
		for _, proc := range reaped {
			select {
			case <-proc.done:
				if proc.reaper != nil && proc.reaper.exitReapedAt().After(deadline) {
					pending++
				}
			default:
				pending++
			}
		}
		if pending > 0 {
			fmt.Fprintf(os.Stderr, "pig: %d extension process(es) did not finish ending within %s; the output they have not yet delivered is dropped\n", pending, bound)
		}
	}
	for _, proc := range reaped {
		select {
		case <-proc.done:
		case <-timer.C:
			report()
			return
		}
	}
	report()
}

// processWaitDelay is how long the output pipes of a stopped extension process get to drain before they are closed (cmd.WaitDelay), and how long TerminateProcesses waits for the processes it killed.
const processWaitDelay = 5 * time.Second // pig divergence (D56): the drain bound of a stopped extension process's output pipes, and of TerminateProcesses' wait

func (h *Host) processWaitDelay() time.Duration {
	if h.waitDelay > 0 {
		return h.waitDelay
	}
	return processWaitDelay
}

// Shutdown detaches all extension consumers before removing providers, then stops and reaps every managed process. When it returns, each extension it stopped has withdrawn its ownership of thinking runs and told the observers (D214). Session owners emit and await session_shutdown before calling it.
//
// When Shutdown returns nothing more is reported and no goroutine of the Host that acts on an extension's connection runs. Pi's AgentSessionRuntime.dispose awaits the session_shutdown handlers and then disposes the session, which invalidates the extension runner, so nothing an extension does afterwards reaches the session (agent-session-runtime.ts:415-424, agent-session.ts:1477-1488, extensions/runner.ts:729-735); Pi's extensions run in its own process and have no connections to end. Here every connection has a goroutine of the Host that acts on what the extension sends and on the end of the connection, its crash notice among it. Shutdown detaches the crash handler first, so no crash or disable notice begins after it does; it then closes every connection the Host reads, whether an extension holds it as its current one or not, and waits for every one of those goroutines to end, the whole goroutine and not only its sight of the end. A notice that began before Shutdown did is waited for with its goroutine, so a crash handler that waits for the goroutine that called Shutdown holds it for the bound of a process's stop (processWaitDelay), after which Shutdown names the loops still running on stderr and returns.
func (h *Host) Shutdown(reason string) {
	// No crash or disable notice begins once Shutdown has: every report reads the handler at the moment it reports, and reads none from here on. A report that read it before this is in flight, and awaitIncomingLoops waits for its loop.
	h.onCrash.Store(nil)
	h.shuttingDown.Store(true)
	h.mu.Lock()
	stopMcpServersObserver := h.stopMcpServersObserver
	h.stopMcpServersObserver = nil
	h.mu.Unlock()
	if stopMcpServersObserver != nil {
		stopMcpServersObserver()
	}
	h.runSignals.release()
	if h.recoveryCancel != nil {
		h.recoveryCancel()
	}
	h.closeToolRendererResolutions()
	h.finishRetirements()
	h.transitionMu.Lock()
	h.mu.Lock()
	exts := make([]*managedExt, 0, len(h.exts))
	for _, me := range h.exts {
		exts = append(exts, me)
	}
	h.mu.Unlock()

	// All consumers are ending together. Retire their UI/catalog subscriptions before provider removal, so cleanup cannot rebuild and send snapshots to siblings that are also shutting down.
	if h.uiBridge != nil {
		h.uiBridge.ViewsShutdown()
		for _, me := range exts {
			h.uiBridge.ClearExtensionConn(me.config.Name, me.connection())
		}
	}
	for _, me := range exts {
		h.shutdownExt(me.config.Name)
	}
	h.stopLingering()
	// Drain the stopped processes so none outlives Shutdown with its handles
	// and cache usage lease still open.
	for _, me := range exts {
		me.reap()
	}
	h.mu.Lock()
	watched := make([]*packedProcessState, 0, len(h.watchedPacked))
	for process := range h.watchedPacked {
		watched = append(watched, process)
	}
	h.mu.Unlock()
	for _, process := range watched {
		process.stopAndReap()
	}
	// The current connection of each extension was closed above; this takes in every other connection a loop of the Host reads. It runs under transitionMu, which every start of an extension but a facet's holds, so no other loop is registered after it.
	h.closeIncomingLoops("shutdown")
	h.transitionMu.Unlock()
	// pig additive (D214): each stopped connection's read loop schedules the drop of its extension's ownership of thinking runs once it has seen the connection end, and goes on to the extension's crash report, its restart and its own exit. Wait for the goroutine, not for the sight of the end: a loop that outlived Shutdown could reach the drop after the drain tasks closed, and a report after Shutdown returned.
	h.awaitIncomingLoops()
	h.drainTasksMu.Lock()
	h.drainTasksClosed = true
	h.drainTasksMu.Unlock()
	h.drainTasks.Wait()
	// A child session outlives the extension's dispose of it, and the objects it was created over outlive the extension's handles. Pi's child AgentSession runs in the host's own process and ends with it; here its extension host is a process of its own, so Shutdown closes the sessions and releases the objects, and no process they started outlives it.
	h.childSessions.closeAll()
	h.sessionGraphObjects.closeAll()
	h.typeEngines.closeAll()
	if h.uiBridge != nil {
		h.uiBridge.StopFrontendPushes()
	}
	for _, process := range watched {
		// A process parked for the replacement Host keeps running past this Host; its watcher ends with it.
		if process.watcherDone != nil && process.processReleased() {
			<-process.watcherDone
		}
	}

	h.removeSockRuntimeDir()
	h.fusedLog.remove()
}

// ensureSockRuntimeDir lazily creates this Host's private socket directory under
// socketDir (or the short per-user directory socketRuntimeBase falls back to when a socket path below socketDir
// could exceed the platform limit, on Windows %LOCALAPPDATA%\pig\s) and returns it. The base must be a private directory the current user owns
// (secureSocketRuntimeBase). os.MkdirTemp guarantees a unique name even across concurrent Hosts, so no two instances
// share a socket path.
func (h *Host) ensureSockRuntimeDir() (string, error) {
	h.sockMu.Lock()
	defer h.sockMu.Unlock()
	return h.ensureSockRuntimeDirLocked()
}

// ensureSockRuntimeDirLocked is ensureSockRuntimeDir for a caller that holds sockMu. A directory that could not be made stays refused with the error it failed with; a removed one is refused with errSockRuntimeRemoved.
func (h *Host) ensureSockRuntimeDirLocked() (string, error) {
	if h.sockRemoved {
		return "", errSockRuntimeRemoved
	}
	if h.sockRuntimeDir != "" || h.sockRuntimeErr != nil {
		return h.sockRuntimeDir, h.sockRuntimeErr
	}
	base := socketRuntimeBase(runtime.GOOS, h.socketDir, currentUserID(), os.Getenv("LOCALAPPDATA"))
	if err := os.MkdirAll(base, 0o700); err != nil {
		h.sockRuntimeErr = err
		return "", err
	}
	if err := secureSocketRuntimeBase(base); err != nil {
		h.sockRuntimeErr = err
		return "", err
	}
	h.sockRuntimeDir, h.sockRuntimeErr = os.MkdirTemp(base, socketRuntimeDirPrefix+"*")
	return h.sockRuntimeDir, h.sockRuntimeErr
}

// newSocketPath returns a socket path that no other generation of this Host holds, on every call: the next count in this
// Host's private runtime directory (socketLeaf). Each generation of an extension listens on its own path from its start
// to its stop, and its stop removes that file and no other. A generation that a running command keeps alive after the
// reload that replaced it (retireGeneration) therefore cannot remove the socket of the generation the next reload
// staged. The runtime directory is made fresh for this Host (os.MkdirTemp), so no path was ever bound before it, and a
// count that starts again in the next process starts in a directory of its own. The leaf is short and not derived from
// the extension name: a short leaf keeps the full path under the platform sun_path limit (104 bytes on macOS) that a
// long extension name plus a deep $TMPDIR could otherwise exceed; worstRuntimeSocketSuffix budgets its longest form.
//
// The directory's state is held from the check to the return, so a path is returned only while its directory exists, or the call refuses (errSockRuntimeRemoved after the Host ended). Every caller treats the refusal as the end of its own work, never as a reason to ask again: a load or reload that began after shutdown fails with socket_dir_failed, a restart of a crashed extension fails the same way and stays down, and the park of a process for the replacement Host lets that process end with this Host.
func (h *Host) newSocketPath() (string, error) {
	h.sockMu.Lock()
	defer h.sockMu.Unlock()
	dir, err := h.ensureSockRuntimeDirLocked()
	if err != nil {
		return "", err
	}
	for {
		last := h.sockSeq.Load()
		if last == lastSocketCount {
			return "", fmt.Errorf("this Host has made all %d of its socket paths", uint64(lastSocketCount))
		}
		if h.sockSeq.CompareAndSwap(last, last+1) {
			path := filepath.Join(dir, socketLeaf(last+1))
			if err := validateUnixSocketPath(runtime.GOOS, path); err != nil {
				return "", err
			}
			return path, nil
		}
	}
}

// IsShuttingDown returns true after Shutdown has been called.
func (h *Host) IsShuttingDown() bool {
	return h.shuttingDown.Load()
}

// shutdownExt gracefully shuts down a single managed extension by name.
// Sends a shutdown message, cancels the context, kills the process, and
// removes the socket file.
func (h *Host) shutdownExt(name string) {
	h.mu.Lock()
	me, ok := h.exts[name]
	if ok {
		delete(h.exts, name)
	}
	h.mu.Unlock()
	if !ok {
		return
	}
	h.stopManaged(me, "reload")
}

// reap waits until a stopped extension's process has exited and been reaped
// and its cache usage lease released. The process was killed, so the wait is
// bounded by process teardown and the command's WaitDelay. A fused extension
// has no process.
func (me *managedExt) reap() {
	if me.packedProcess != nil {
		if me.packedProcess.cmd != nil && me.packedProcess.processReleased() {
			_ = me.packedProcess.wait()
			// Callers may hold transitionMu; process.wait owns log cleanup and Shutdown joins the watcher after releasing that lock.
			me.packedProcess.releaseUsageLease()
		}
		return
	}
	if share := me.processShare(); share != nil && share.alive() && !share.exited() {
		// Another extension still runs in this process.
		return
	}
	if exited := me.exited(); exited != nil {
		<-exited
	}
	me.stderrLog.remove()
}

// processFileMutations is the file mutation queue registry the connections of me's process share: the process of a packed Go, Rust or Python cell, which several
// extensions run in and whose helpers take and give back a turn over whichever extension's connection is running. Nil for an extension that has its process, or
// whose runtime (Node) asks over its own connection, so its tickets stay with that connection.
func (me *managedExt) processFileMutations() *fileMutationTurns {
	if me.packedProcess == nil || me.packedProcess.share == nil || me.packedProcess.share.node {
		return nil
	}
	return &me.packedProcess.share.turns
}

// releaseShare gives back the reference me holds on its process, once per process. The process ends with its last reference.
func (me *managedExt) releaseShare() {
	if share := me.processShare(); share != nil && me.shareReleased.CompareAndSwap(false, true) {
		share.release()
	}
}

func (h *Host) stopManaged(me *managedExt, reason string) {
	h.stopManagedSkippingProviders(me, reason, nil)
}

// processSurvivesStop reports whether the process hosting me keeps running after me stops, because another generation or a parked reference holds it.
func (me *managedExt) processSurvivesStop() bool {
	share := me.processShare()
	switch {
	case me.packedProcess != nil && me.packedProcess.share != nil:
		own := int32(0)
		if !me.packedProcess.stopping.Load() {
			own = 1
		}
		return me.packedProcess.share.refs.Load()-own > 0 || me.packedProcess.heldByOthers(me)
	case share != nil:
		own := int32(0)
		if !me.shareReleased.Load() {
			own = 1
		}
		return share.refs.Load()-own > 0
	}
	return false
}

func (h *Host) stopManagedSkippingProviders(me *managedExt, reason string, keepProviders map[string]struct{}) {
	if me == nil {
		return
	}
	survives := me.processSurvivesStop()
	me.shuttingDown.Store(true)
	h.mu.Lock()
	conn := me.connection()
	released := h.forgetNativeProvidersLocked(conn)
	h.mu.Unlock()
	h.releaseProviderCallbacks(released)
	me.releaseLivenessOwner()
	if conn != nil {
		if survives {
			// The process keeps running, so the generation must finish its teardown before the successor stands alone.
			_ = conn.Retire(reason)
		} else {
			_ = conn.Close(reason)
		}
	}
	share, owner := me.processLink()
	switch {
	case me.packedProcess != nil:
		me.releaseLingerHold()
		me.packedProcess.stop()
	case share != nil:
		// The process ends with its last extension; a spawner's own context is the process's and is cancelled with it.
		me.releaseShare()
		if owner != nil {
			me.cancelStart()
		}
	default:
		me.cancelStart()
		me.killProcess()
	}
	if me.sockPath != "" {
		_ = os.Remove(me.sockPath)
	}
	if h.uiBridge != nil {
		h.uiBridge.ClearExtensionConn(me.config.Name, conn)
	}
	for _, name := range me.providerNames {
		if _, keep := keepProviders[name]; keep {
			continue
		}
		h.dropProviderConfigRef(name)
		if h.providerRuntime != nil {
			h.providerRuntime.UnregisterProvider(name)
		}
		if h.uiBridge != nil {
			h.uiBridge.ForgetProviderRegistration(name)
		}
	}
	h.unregisterOAuthProviders(me, keepProviders)
	if h.providerRuntime != nil {
		h.mu.Lock()
		successor := h.exts[me.config.Name]
		h.mu.Unlock()
		h.releaseExtensionAPI(me, successor)
	}
}

func providerNameSet(names []string) map[string]struct{} {
	out := make(map[string]struct{}, len(names))
	for _, name := range names {
		out[name] = struct{}{}
	}
	return out
}

// Reload re-reads extension config, starts a fresh replacement for every
// enabled extension beside the currently running ones (unchanged extensions
// reuse their cached build artifact but, like upstream's re-invoked factories,
// never their running instance), validates their handshakes, then swaps the
// new set into the registry. Like upstream reload, an extension that fails to
// resolve, build, start, or register is not loaded: its previous runtime is
// stopped, its failure is recorded in ReloadReport.Issues, and every other
// extension loads. Only a config loader failure fails the reload.
func (h *Host) Reload(ctx context.Context) ([]extension.Extension, error) {
	ctx = context.WithValue(ctx, deferNodeReadyKey{}, true)
	ctx = context.WithValue(ctx, reloadingKey{}, reloadPasses.Add(1))
	h.transitionMu.Lock()
	defer h.transitionMu.Unlock()
	h.notifyReloadStarted()
	reloadStart := time.Now()
	rep := &ReloadReport{StartedAt: reloadStart}
	defer func() {
		rep.Duration = time.Since(reloadStart)
		h.recordReloadReport(rep)
	}()
	var (
		cfgs []ExtConfig
		err  error
	)
	if h.configLoader == nil {
		err = errors.New("extension config loader is required")
	} else {
		cfgs, err = h.configLoader()
	}
	if err != nil {
		rep.Error = err.Error()
		return nil, fmt.Errorf("reload config: %w", err)
	}
	// pig additive (D18): a Piglet Binary's Node cells reload from their
	// extracted sources the way Stock PiG reloads the same extensions.
	h.mu.Lock()
	allEmbedded := cloneEmbeddedCells(h.embeddedCells)
	h.mu.Unlock()
	nodeConfigs, embeddedCells := embeddedNodeConfigs(allEmbedded)
	loaderConfigs := len(cfgs)
	cfgs = append(cfgs, nodeConfigs...)
	// Only once config loading has actually succeeded (CNC-003): invalidate
	// every currently-known packed process's generation (CNC-002; see
	// armPackedProcessGenerations), then give a crashed packed cell (from an
	// earlier reload cycle) another chance to repack, unless it has already
	// crashed too many times this process's lifetime. A config-loader
	// failure returns above and retains every currently running extension
	// and process unchanged, so arming generations before this point would
	// invalidate crash ownership for a process this aborted reload never
	// actually replaced: a real, later crash of that still-current process
	// would then be silently discarded as stale instead of quarantined.
	//
	// The generations are superseded first, so no call finds a generation armed and not yet superseded, which handleIncoming would drop without an answer.
	// A reload that failed earlier left every generation stale (Invalidate, called by the reload's mode). Pi's next reload() builds a new runner, whose ctx is live (agent-session.ts:3844), so the staleness ends here: the generations this reload loads are served. A generation a Node runtime hosts stays stale: its runtime has the message, and the supersede point below marks it. A Go, Python, Rust or Lisp generation is served from here to the commit, as in every reload.
	h.staleMessage.Store(nil)
	unacknowledged, endSupersede := h.supersedeGenerations(ctx)
	defer endSupersede()
	h.armPackedProcessGenerations()
	h.releaseRetryableQuarantines()
	// Explicit reload ends inconclusive diagnostic partitions; identified culprits remain quarantined.
	clear(h.nodeGroups)
	// pig additive (D614): the reload replaces or removes every loaded extension instance from here on, and a view mount belongs to the instance that made it.
	h.supersedeViews()

	for _, cfg := range cfgs {
		if cfg.resolveErr != nil {
			rep.Issues = append(rep.Issues, reloadIssue(cfg, cfg.resolveErr))
		}
	}
	cfgs = DisambiguateIdentities(cfgs)
	newByName := make(map[string]ExtConfig, len(cfgs))
	for _, cfg := range cfgs {
		if cfg.Enabled {
			newByName[cfg.Name] = cfg
		}
	}

	h.mu.Lock()
	oldByName := make(map[string]*managedExt, len(h.exts))
	maps.Copy(oldByName, h.exts)
	h.mu.Unlock()
	for _, cfg := range embeddedCellConfigs(embeddedCells) {
		newByName[cfg.Name] = cfg
	}

	var staged []stagedManagedExt
	var removed []*managedExt

	for name, old := range oldByName {
		if _, ok := newByName[name]; !ok {
			removed = append(removed, old)
			rep.Removed = append(rep.Removed, name)
		}
	}
	removeOld := func(name string) {
		old := oldByName[name]
		if old == nil || slices.Contains(removed, old) {
			return
		}
		removed = append(removed, old)
		rep.Removed = append(rep.Removed, name)
	}
	for _, cfg := range cfgs {
		if cfg.resolveErr != nil {
			removeOld(cfg.Name)
		}
	}

	// Populate ContentHash for source-based extensions (see LoadAll).
	fillTogether(cfgs, nil, fillContentHash)

	loadOrder := append(slices.Clone(cfgs[:loaderConfigs]), embeddedLoadOrder(allEmbedded, cfgs[loaderConfigs:])...)
	h.recordLoadOrder(loadOrder, true)
	cellConfigs := make([]ExtConfig, 0, len(cfgs))
	for _, cfg := range cfgs {
		if !cfg.Enabled || cfg.resolveErr != nil || fusedResolver == nil {
			cellConfigs = append(cellConfigs, cfg)
			continue
		}
		choice := resolveFused(cfg)
		if choice.serve == nil {
			cellConfigs = append(cellConfigs, choice.cellConfig(cfg))
			continue
		}
		item, stageErr := h.stageInProcess(ctx, cfg, choice.serve)
		if stageErr != nil {
			rep.Issues = append(rep.Issues, reloadIssue(cfg, stageErr))
			removeOld(cfg.Name)
			continue
		}
		staged = append(staged, item)
		if choice.warning != "" {
			// pig additive (D31): one warning and the placement of a fused member whose compiled copy runs although its source differs.
			rep.Issues = append(rep.Issues, extConfigOrigin(cfg)+": "+choice.warning)
			rep.Cells = append(rep.Cells, ReloadCellReport{Key: cfg.Name, Strategy: fusedPlacement, Language: "go", Extensions: []string{cfg.Name}, Replaced: oldByName[cfg.Name] != nil, Reason: choice.reason})
		}
	}
	cells := h.planCells(cellConfigs)
	h.planEventBus(ctx, cells)
	var passFailures []reloadBuildFailure
	h.stageCellsInOrder(ctx, cells, func(cell CellSpec, outcome stageOutcome, stageErr error) {
		outcomes, failures := h.isolateCellFailure(ctx, cell, oldByName, outcome, stageErr)
		for _, outcome := range outcomes {
			outcome.report.Replaced = anyExisting(cell.Extensions, oldByName)
			index := slices.IndexFunc(rep.Cells, func(existing ReloadCellReport) bool {
				return cell.Strategy == CellStrategyPackedNode && existing.Key == outcome.report.Key
			})
			if index < 0 {
				rep.Cells = append(rep.Cells, outcome.report)
			} else {
				rep.Cells[index].Extensions = append(rep.Cells[index].Extensions, outcome.report.Extensions...)
				rep.Cells[index].Replaced = rep.Cells[index].Replaced || outcome.report.Replaced
			}
			staged = append(staged, outcome.staged...)
		}
		// Upstream reload does not keep a failed extension's previous
		// runtime: the extension is not loaded and its error is reported.
		for _, failure := range failures {
			passFailures = append(passFailures, reloadBuildFailure(failure))
			removeOld(failure.cfg.Name)
		}
	})
	rep.Issues = append(rep.Issues, buildFailureIssues(passFailures)...)

	for _, cell := range embeddedCells {
		embeddedStaged, _, stageErr := h.stageEmbeddedCell(ctx, cell)
		names := make([]string, len(cell.Extensions))
		for i := range cell.Extensions {
			names[i] = cell.Extensions[i].Name
		}
		if stageErr != nil {
			for _, cfg := range embeddedCellConfigs([]EmbeddedCell{cell}) {
				rep.Issues = append(rep.Issues, reloadIssue(cfg, stageErr))
				removeOld(cfg.Name)
			}
			continue
		}
		staged = append(staged, embeddedStaged...)
		strategy := CellStrategy(cell.Strategy)
		if strategy == "" {
			strategy = CellStrategyPackedGo
		}
		rep.Cells = append(rep.Cells, ReloadCellReport{
			Key:        cell.Key,
			Strategy:   strategy,
			Language:   cell.Language,
			Extensions: names,
			BinaryPath: cell.BinaryPath,
			Cached:     true,
			Replaced:   anyExisting(embeddedCellConfigs([]EmbeddedCell{cell}), oldByName),
			Reason:     "embedded Piglet Binary cell",
		})
	}

	rep.Cells = append(rep.Cells, h.quarantineReports(reloadStart)...)

	h.commitStaged(staged, removed, "reload replaced")
	for _, item := range staged {
		if err := item.me.activateNode(); err != nil {
			h.disablePackedMember(item.me, err.Error())
			rep.Issues = append(rep.Issues, reloadIssue(item.me.config, err))
		}
	}
	rep.Unacknowledged = h.unacknowledgedNotices(unacknowledged)
	return h.Extensions(), nil
}

// supersedeViews ends the view mounts of every loaded extension, in name order, before a reload starts their replacements.
func (h *Host) supersedeViews() {
	if h.uiBridge == nil {
		return
	}
	h.mu.Lock()
	names := slices.Sorted(maps.Keys(h.exts))
	h.mu.Unlock()
	h.uiBridge.SupersedeViews(names)
}

func reloadIssue(cfg ExtConfig, err error) string {
	// Upstream extensions/loader.ts supplies the full factory error, including invalid-export diagnostics without a load-error prefix.
	if factoryErr, ok := errors.AsType[*FactoryLoadError](err); ok {
		return fmt.Sprintf("%s: %s", extConfigOrigin(cfg), factoryErr.Error())
	}
	return fmt.Sprintf("%s: Failed to load extension: %v", extConfigOrigin(cfg), err)
}

func (h *Host) commitStaged(staged []stagedManagedExt, removed []*managedExt, replaceReason string) {
	replaced := make([]*managedExt, 0, len(staged))
	h.mu.Lock()
	for _, old := range removed {
		delete(h.exts, old.config.Name)
		old.replaced.Store(true)
		old.shuttingDown.Store(true)
	}
	for _, item := range staged {
		if old := h.exts[item.name]; old != nil {
			old.replaced.Store(true)
			old.shuttingDown.Store(true)
			replaced = append(replaced, old)
		}
		h.exts[item.name] = item.me
	}
	// Another extension's registration may transfer a provider away from a staged member once it is visible in h.exts.
	replacementProviders := make(map[string]map[string]struct{}, len(staged))
	for _, item := range staged {
		replacementProviders[item.name] = providerNameSet(item.me.providerNames)
	}
	// Providers leave the registry in extension order, replaced generations first; each generation that shares a live process finishes its teardown before the next stops.
	h.mu.Unlock()
	committed := make([]*managedExt, len(staged))
	for i, item := range staged {
		committed[i] = item.me
	}
	h.syncGeometry(committed)

	// A removed generation that keeps its provider takes its hold on its cell's process before any member of the cell stops: the stop of a replaced member
	// would otherwise end the process the removed one still answers from.
	lingered := make(map[*managedExt]bool, len(removed))
	for _, old := range removed {
		lingered[old] = h.lingerRemoved(old)
	}
	// The same for a generation with a command still running: the command's retirement stops it when the command returns, and the process stays until then
	// (holdProcessForRunningCommand).
	for _, old := range replaced {
		old.holdProcessForRunningCommand()
	}
	for _, old := range removed {
		if !lingered[old] {
			old.holdProcessForRunningCommand()
		}
	}
	var stoppedNow []*managedExt
	for _, old := range replaced {
		if !h.retireGeneration(old, func() {
			h.stopManagedSkippingProviders(old, replaceReason, replacementProviders[old.config.Name])
		}) {
			stoppedNow = append(stoppedNow, old)
		}
	}
	for _, old := range removed {
		if lingered[old] {
			continue
		}
		if !h.retireGeneration(old, func() { h.stopManaged(old, "reload removed") }) {
			stoppedNow = append(stoppedNow, old)
		}
	}
	// The stopped processes were killed, so waiting is bounded by process
	// teardown. A caller then sees no replaced process still running and no
	// cache usage lease still held for it. A generation whose command is still
	// running stops, and is reaped, when that command returns.
	for _, old := range stoppedNow {
		old.reap()
	}
}

// ── Internal ─────────────────────────────────────────────────────────────────

// startExt spawns the binary, creates the socket listener, waits for connect,
// performs the register handshake, and builds the extension.Extension struct.
func (h *Host) startExt(ctx context.Context, me *managedExt, isRestart bool) (*extension.Extension, error) {
	ext, err := h.startExtOnce(ctx, me, isRestart)
	// pig additive (D19): a TypeScript extension that failed to start on a slot runtime starts again on the next runtime, ending on Node.
	for h.retryOnNextRuntime(ctx, me.config.Name, err) {
		ext, err = h.startExtOnce(ctx, me, isRestart)
	}
	h.rememberNodeOnly(me.config.Name, err)
	return ext, err
}

func (h *Host) startExtOnce(ctx context.Context, me *managedExt, isRestart bool) (_ *extension.Extension, err error) {
	me.stderrLog, me.stderrLogPath = nil, ""
	me.clearProcess()
	retainedFrom := me.retainedFrom
	me.retainedFrom = nil
	me.shareReleased.Store(false)
	if retainedFrom != nil {
		if err := me.adoptProcess(retainedFrom); err != nil {
			return nil, newLoadError(me.config.Name, "spawn", "admit_failed", err)
		}
	}
	parent := runtimeParent(ctx)
	if retainedFrom == nil {
		parent = h.processParent(ctx)
	}
	extCtx, cancel := context.WithCancel(parent)
	me.setStartContext(cancel, runtimeParent(ctx))
	defer func() {
		if err == nil {
			return
		}
		if loadErr, ok := errors.AsType[*LoadError](err); ok {
			if ctx.Err() == nil {
				loadErr.StderrLog = me.retainStderrLog()
			} else {
				loadErr.StderrLog = ""
			}
		}
		cancel()
		// A claimed process belongs to its spawner and ends with its last reference, which releaseShare gives back below.
		if _, tree := me.processHandle(); tree != nil && me.processOwner() == nil {
			_ = tree.Kill()
		}
		// Give back the reference this start holds, or reap sees a process still shared and returns before it exits.
		me.releaseShare()
		me.reap()
	}()

	h.markExtension(me.config.Name, "spawn-start")
	rawConn, err := h.connectExt(ctx, extCtx, cancel, me)
	if err != nil {
		return nil, err
	}
	h.markExtension(me.config.Name, "spawn-done")
	h.markExtension(me.config.Name, "handshake-start")
	ext, err := h.adoptConn(ctx, me, rawConn, extCtx, cancel, isRestart)
	if err == nil {
		h.markExtension(me.config.Name, "handshake-done")
	}
	return ext, err
}

func (h *Host) ensureNodeRuntime(ctx context.Context) error {
	h.nodeRuntimeMu.Lock()
	defer h.nodeRuntimeMu.Unlock()
	if h.nodeRuntimeReady {
		return nil
	}
	if _, err := ensureNodeRuntime(ctx); err != nil {
		return err
	}
	h.nodeRuntimeReady = true
	return nil
}

// factoryLauncherEnv is what the first generation of a Node factory launcher reads from its environment: the Host's configured cwd, which keys Pi's factory cache as every later admission does (the process's own cwd is the physical path), and, pig additive (D232), the Host's group when it shares cells, passed to the first generation as every later admission passes it, because the registry offers the process to the other Hosts. cli.mjs reads and deletes both.
func (h *Host) factoryLauncherEnv() []string {
	env := []string{"PIG_EXT_CWD=" + h.cwd}
	if group := h.Group(); group != "" {
		env = append(env, "PIG_EXT_GROUP="+group)
	}
	return env
}

// connectExt establishes the extension connection. For a fused in-process
// extension (D31) it serves the factory over an in-memory pipe in a host
// goroutine, with no socket and no subprocess; otherwise it creates a Unix
// socket, spawns the binary, and accepts the connection.
func (h *Host) connectExt(ctx, extCtx context.Context, cancel context.CancelFunc, me *managedExt) (net.Conn, error) {
	if me.inProcServe != nil {
		// A fused extension's factory runs in this process, so this process's environment is the extension process's: it gets
		// PIG_EXT_HOST_INFO as a spawned extension process does, before the factory runs. Later children of this process inherit the entry.
		if value, ok := h.hostInfoValue(); ok {
			if err := os.Setenv(hostInfoEnvName, value); err != nil {
				return nil, newLoadError(me.config.Name, "spawn", "host_info_failed", err)
			}
		}
		h.fusedLog.export()
		hostConn, extConn := newFusedConn()
		serve := me.inProcServe
		go func() { //portlint:allow asyncorder serve is the fused extension's own process half: it runs the extension's factory and frame loop in this process (loader.ts:625-645 initializeExtension awaits factory(load.api)); the fused connection is its only link to the host and orders every frame
			if err := serve(extConn); err != nil && extCtx.Err() == nil {
				fmt.Fprintf(os.Stderr, "extension %s (fused): %v\n", me.config.Name, err)
			}
		}()
		return hostConn, nil
	}

	// Extension code runs as soon as the process starts, so the process starts
	// only after every earlier cell in the plan has committed.
	if err := waitStartTurn(ctx); err != nil {
		return nil, newLoadError(me.config.Name, "spawn", "load_cancelled", err)
	}

	binPath := me.config.Path
	if !filepath.IsAbs(binPath) {
		binPath = filepath.Join(h.socketDir, "..", "extensions", binPath)
	}
	nodeRuntime := usesNodeRuntime(binPath, me.config.RuntimeLanguage)
	me.setNodeRuntime(nodeRuntime)
	tsSelection, tsSet := nodeSelection, tsruntime.Set{}
	if nodeRuntime {
		var err error
		if set, ok := nodeLauncherSet(binPath, me.config.Name); ok {
			tsSet = set
			tsSelection, err = h.selectTypeScriptRuntime(extCtx, me.config.Name, set)
		} else {
			err = h.ensureNodeRuntime(extCtx)
		}
		if err != nil {
			cancel()
			return nil, newLoadError(me.config.Name, "spawn", "node_runtime_unsupported", err)
		}
	}
	// pig additive (D19): the selection holds the verified executable open; every return releases it, whether or not a process was started.
	defer releaseVerified(tsSelection)

	// Create the socket path inside this Host's private runtime directory, so a
	// parallel Pig instance running the same extension cannot collide on it.
	sockPath, err := h.newSocketPath()
	if err != nil {
		return nil, newLoadError(me.config.Name, "spawn", "socket_dir_failed", fmt.Errorf("create socket dir: %w", err))
	}

	me.sockPath = sockPath

	// Create listener.
	listener, address, err := ListenExtension(sockPath, nodeRuntime)
	if err != nil {
		return nil, newLoadError(me.config.Name, "spawn", "listen_failed", fmt.Errorf("listen %s: %w", sockPath, err))
	}
	defer func() { _ = listener.Close() }()

	if share, owner := me.processLink(); owner != nil {
		// pig additive (D20): the process that already holds this extension's modules re-invokes the factory, as Pi's loader does inside one runtime.
		entry, _ := nodeLauncherEntry(binPath)
		if err := share.send(factoryAdmission{Name: me.config.Name, Entry: entry, Socket: address, ReloadPass: reloadPass(ctx), Cwd: h.cwd, Group: h.Group()}); err != nil {
			return nil, newLoadError(me.config.Name, "spawn", "admit_failed", fmt.Errorf("admit %s to the running extension process: %w", me.config.Name, err))
		}
		return h.acceptExtConn(ctx, cancel, me, listener)
	}

	// Spawn the extension binary.
	harnessEnv, err := h.harnessEnv()
	if err != nil {
		cancel()
		return nil, newLoadError(me.config.Name, "spawn", "socket_dir_failed", fmt.Errorf("write harness arguments: %w", err))
	}
	cmd, err := h.lispCommand(ctx, extCtx, me.config.RuntimeLanguage, binPath)
	if err != nil {
		cancel()
		return nil, newLoadError(me.config.Name, "spawn", "build_failed", err)
	}
	if cmd == nil {
		cmd = buildExtCommandSelected(extCtx, binPath, me.config.RuntimeLanguage, runtime.GOOS, exec.LookPath, tsSelection)
	}
	cmd.Env = append(append(os.Environ(), harnessEnv...),
		fmt.Sprintf("PIG_EXT_SOCKET=%s", address),
		fmt.Sprintf("PIG_EXT_NAME=%s", me.config.Name),
	)
	cmd.Env = append(cmd.Env, h.hostInfoEnv()...)
	cmd.Env = append(cmd.Env, typeScriptRuntimeEnv(tsSelection, tsSet)...)
	if nodeRuntime {
		me.setNodeRealm()
		busRouted := h.busRoutedForSpawn()
		if busRouted {
			cmd.Env = append(cmd.Env, eventBusRoutedEnv)
		}
		h.noteNodeRealm(me, busRouted)
		cmd.Env = h.withNodeRuntimeEnv(cmd.Env)
	}
	if me.config.RuntimeLanguage == "python" || strings.HasSuffix(binPath, ".py") {
		// A binary that embeds no Python SDK stages none, so there is nothing to put first.
		if pythonSDK, err := pigsdklock.StagedSDKDir(h.builder.configRoot, "python"); err == nil {
			pythonPath := prependUniquePath(pythonSDK, os.Getenv("PYTHONPATH"))
			cmd.Env = slices.DeleteFunc(cmd.Env, func(value string) bool { return envHasKey(value, "PYTHONPATH") })
			cmd.Env = append(cmd.Env, "PYTHONPATH="+pythonPath)
		}
	}
	cmd.Dir = h.cwd
	// pig divergence (D56): after the host stops an extension, its output
	// pipes get this long to drain before they are closed; it never bounds
	// extension work.
	cmd.WaitDelay = h.processWaitDelay()
	// A factory launcher takes further generations of its factory on stdin.
	var admissionWriter io.WriteCloser
	entry, factoryLauncher := nodeLauncherEntry(binPath)
	if factoryLauncher {
		// The first generation keys Pi's factory cache by this Host's configured cwd, as every later admission does; the process's own cwd is the physical path.
		// pig additive (D232): a PIG_EXT_GROUP the user exported is not a group: only this Host's own group reaches the launcher.
		cmd.Env = slices.DeleteFunc(cmd.Env, func(value string) bool { return envHasKey(value, "PIG_EXT_GROUP") })
		cmd.Env = append(cmd.Env, h.factoryLauncherEnv()...)
		if admissionWriter, err = cmd.StdinPipe(); err != nil {
			cancel()
			return nil, newLoadError(me.config.Name, "spawn", "spawn_failed", fmt.Errorf("spawn %s: %w", binPath, err))
		}
	}
	cacheLease, err := runtimecell.AcquireArtifactUsageLease(binPath)
	if err != nil {
		cancel()
		return nil, newLoadError(me.config.Name, "spawn", "cache_lease_failed", fmt.Errorf("lease extension cache artifact %s: %w", binPath, err))
	}
	me.cacheLease = cacheLease
	if cacheLease != nil {
		// pig additive (D95): remember the cache cell this process runs, so an error can report that another pig pruned it.
		installchange.TrackFile(binPath)
	}
	// pig divergence (D56): retain stderr only when a subprocess failure diagnostic references it.
	stderrFile, _ := createExtLog(fmt.Sprintf("pig-ext-%s-*.log", fileNameComponent(me.config.Name)))
	var stderrSink io.Writer
	extLogPath := ""
	if stderrFile != nil {
		extLogPath = stderrFile.Name()
		me.stderrLogPath = extLogPath
		me.stderrLog = &processStderrLog{path: extLogPath, writer: stderrFile}
		stderrSink = me.stderrLog
	}
	cmd.Env = withExtLog(cmd.Env, extLogPath)
	cmd.Stdout, cmd.Stderr = h.extensionOutput(stderrSink)
	processTree, err := startProcessTree(cmd)
	releaseVerified(tsSelection)
	if err != nil {
		// No Cmd.Wait runs to close the writer the host-side copy owns.
		me.stderrLog.closeWriter()
	}
	if err != nil {
		if admissionWriter != nil {
			_ = admissionWriter.Close()
		}
		_ = me.cacheLease.Release()
		me.cacheLease = nil
		cancel()
		loadErr := newLoadError(me.config.Name, "spawn", "spawn_failed", fmt.Errorf("spawn %s: %w", binPath, err))
		loadErr.StderrLog = me.stderrLogPath
		return nil, loadErr
	}
	exitedCh := make(chan struct{})
	me.setProcessHandle(cmd.Process, processTree, cmd, exitedCh)

	// Reap the process in the background to prevent goroutine leaks.
	// exec.CommandContext spawns a watchCtx goroutine that blocks on
	// resultc until cmd.Wait() is called. Without this, each cancelled
	// extension leaves a leaked goroutine stuck in chan-send. The exit
	// status is captured so the crash path can tell a real crash
	// (non-zero/signal) from a clean, intentional exit(0).
	stderrLog := me.stderrLog
	go func() { //portlint:allow asyncorder the reaper waits for the child (cmd.Wait) and closes exitedCh, which the crash path and Shutdown join through me.exited(); Pi has no counterpart (Node reaps its children itself)
		me.waitErr = cmd.Wait()
		stderrLog.closeWriter()
		_ = processTree.Close()
		// The log of a process that outlived a connection goes here, once: no connection loop waits for the process (letGo).
		stderrLog.processExited()
		if me.cacheLease != nil {
			_ = me.cacheLease.Release()
			me.cacheLease = nil
		}
		me.reapedAt = time.Now()
		close(exitedCh)
	}()
	// The share becomes claimable by concurrent starts only once every process field it exposes is set.
	if admissionWriter != nil {
		share := newProcessShare("node-extension:"+me.config.Name+"\x00"+entry, me, exitedCh, admissionWriter, func() {
			cancel()
			if processTree != nil {
				_ = processTree.Kill()
			} else if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
		share.node = true
		share.tier = tierOf(tsSelection)
		me.setProcessShare(share)
		h.retention().register(share)
		// pig additive (D232): a Host that joined a CellRegistry offers this process to the other Hosts of the registry.
		if h.sharesCells(ctx) {
			h.cells.register(h.cellRegistryKey(share.key), share)
		}
	}

	return h.acceptExtConn(ctx, cancel, me, listener)
}

// adoptProcess makes me another extension of the process share's spawner. The process fields are the spawner's; a stop of me releases its reference instead of killing the process.
func (me *managedExt) adoptProcess(share *processShare) error {
	origin, ok := share.origin.(*managedExt)
	if !ok {
		share.release()
		return errors.New("retained process does not host an isolated extension")
	}
	origin.procMu.Lock()
	proc, tree, cmd := origin.proc, origin.processTree, origin.cmd
	origin.procMu.Unlock()
	me.joinProcess(share, origin, proc, tree, cmd, share.exitCh)
	me.stderrLog, me.stderrLogPath = origin.stderrLog, origin.stderrLogPath
	return nil
}

// exitErr is the exit status of the extension's process, valid once it has exited.
func (me *managedExt) exitErr() error {
	if owner := me.processOwner(); owner != nil {
		return owner.waitErr
	}
	return me.waitErr
}

// exitReapedAt is when the extension's process finished ending, valid once it has exited.
func (me *managedExt) exitReapedAt() time.Time {
	if owner := me.processOwner(); owner != nil {
		return owner.reapedAt
	}
	return me.reapedAt
}

// acceptExtConn waits for the extension to connect. Upstream awaits the extension factory
// with no deadline, and a Node factory runs before its runtime connects, so
// the wait ends only when the extension connects, its process exits, or the
// caller cancels. A connection the process made before it exited is honored
// first (awaitConnection), so a factory error the process reported before exiting is
// the load error.
func (h *Host) acceptExtConn(ctx context.Context, cancel context.CancelFunc, me *managedExt, listener net.Listener) (net.Conn, error) {
	rawConn, outcome, err := h.awaitConnection(ctx, listener, me.exited())
	switch outcome {
	case acceptFailed:
		cancel()
		loadErr := newLoadError(me.config.Name, "connect", "accept_failed", fmt.Errorf("accept: %w", err))
		loadErr.StderrLog = me.stderrLogPath
		loadErr.Hint = standaloneRebuildHint(me.config)
		return nil, loadErr
	case acceptProcessExited:
		cancel()
		exitErr := errors.New("extension process exited before connecting")
		if err := me.exitErr(); err != nil {
			exitErr = fmt.Errorf("extension process exited before connecting: %w", err)
		}
		// Upstream reports the loader's own error; lead with the cause the
		// process wrote to stderr.
		if cause := stderrCause(me.stderrLogPath, me.config.Name); cause != "" {
			exitErr = fmt.Errorf("%s (%w)", cause, exitErr)
		}
		loadErr := newLoadError(me.config.Name, "connect", "process_exited", exitErr)
		loadErr.StderrLog = me.stderrLogPath
		loadErr.Hint = standaloneRebuildHint(me.config)
		return nil, loadErr
	case acceptCancelled:
		cancel()
		loadErr := newLoadError(me.config.Name, "connect", "load_cancelled", fmt.Errorf("extension load cancelled before it connected: %w", err))
		loadErr.StderrLog = me.stderrLogPath
		return nil, loadErr
	}
	return rawConn, nil
}

// adoptConn runs the register/ready handshake over an established connection and
// builds the extension.Extension. Shared by the subprocess and fused
// in-process load paths.
func (h *Host) adoptConn(ctx context.Context, me *managedExt, rawConn net.Conn, extCtx context.Context, cancel context.CancelFunc, isRestart bool) (*extension.Extension, error) {
	// Wrap in managed connection.
	conn := NewConn(me.config.Name, rawConn)
	conn.awaitReady()
	// The process's exit ends the connection's read when the socket does not (peer_exit.go); the share's exit channel for a process other extensions share.
	conn.watchPeerExit(me.exited())
	h.observeXref(conn)
	// Adopt before Start so this connection's own close finds it as me's current connection.
	h.mu.Lock()
	released := h.forgetNativeProvidersLocked(me.connection())
	me.setConnLocked(conn)
	h.mu.Unlock()
	h.releaseProviderCallbacks(released)
	conn.Start(extCtx)

	// Wait for register message. Like connecting, registering has no host
	// deadline: it ends when the extension registers, its connection closes,
	// or the caller cancels.
	reg, err := h.waitForRegister(ctx, me, conn)
	if err != nil {
		_ = conn.Close("register failed")
		cancel()
		if factoryErr, ok := errors.AsType[*FactoryLoadError](err); ok {
			return nil, me.factoryLoadError(factoryErr)
		}
		regErr := fmt.Errorf("register handshake: %w", err)
		// A Go, Rust or Python extension that fails to load sends no error over the wire, so lead with the cause its process wrote to stderr, as the packed path does.
		awaitStderrDrained(ctx, me.exited())
		if cause := stderrCause(me.stderrLogPath, me.config.Name); cause != "" {
			regErr = fmt.Errorf("%s (%w)", cause, regErr)
		}
		loadErr := newLoadError(me.config.Name, "register", "register_failed", regErr)
		loadErr.StderrLog = me.stderrLogPath
		loadErr.Hint = standaloneRebuildHint(me.config)
		if loadErr.Hint == "" {
			loadErr.Hint = registerDecodeHint(err)
		}
		return nil, loadErr
	}

	if !me.config.acceptsRegisteredName(reg.Name) {
		_ = conn.Close("name mismatch")
		cancel()
		loadErr := registeredIdentityMismatch(me.config, reg.Name)
		loadErr.StderrLog = me.stderrLogPath
		return nil, loadErr
	}

	if err := validateRegisterPayload(me.config.Name, reg); err != nil {
		_ = conn.Close("invalid registration")
		cancel()
		loadErr := newLoadError(me.config.Name, "register", "invalid_registration", err)
		loadErr.StderrLog = me.stderrLogPath
		return nil, loadErr
	}

	registered := newRegisteredState(reg)
	me.setRegistration(registered)
	h.joinRoutedBus(ctx, me)

	// Send ready. sendReady fills the geometry.
	readyPayload := &ReadyPayload{
		Group:      h.Group(),
		Cwd:        h.cwd,
		Mode:       h.mode,
		SourceInfo: h.readySourceInfo(me),
	}
	var stateEpoch uint64
	if h.uiBridge != nil {
		readyPayload.ChildSessionDepth, readyPayload.MaxChildSessionDepth = h.uiBridge.ChildSessionDepth()
		stateEpoch = h.readyStateEpoch(conn)
		// Node's synchronous session API can read a persisted session directly.
		// Keep it unsubscribed until first use, then enroll at the local cursor.
		// A session with no file cannot be loaded locally, so send it in bounded
		// pages before the runtime handles requests.
		me.entryCursorMu.Lock()
		me.entryCursor = 0
		me.entryPairCursor = 0
		readyPayload.State = h.uiBridge.Snapshot(registered.flagNames, 0, false)
		if reg.WantsModelRegistry {
			readyPayload.Models = h.uiBridge.ModelCatalog()
		}
		if reg.WantsSessionLog && readyPayload.State.Session != nil && !readableSessionFile(readyPayload.State.Session.SessionFile) {
			h.mu.Lock()
			if h.sessionLogSubs == nil {
				h.sessionLogSubs = make(map[string]struct{})
			}
			h.sessionLogSubs[me.config.Name] = struct{}{}
			h.mu.Unlock()
			readyPayload.State = h.uiBridge.Snapshot(registered.flagNames, 0, true)
		}
		if readyPayload.State.Session != nil {
			me.entryCursor = readyPayload.State.Session.EntryCount
		}
		me.entryCursorMu.Unlock()
	}
	if err := h.sendReady(me, conn, &Envelope{
		Type:  MsgReady,
		Ready: readyPayload,
	}, stateEpoch); err != nil {
		cancel()
		loadErr := newLoadError(me.config.Name, "ready", "send_ready_failed", fmt.Errorf("send ready: %w", err))
		loadErr.StderrLog = me.stderrLogPath
		return nil, loadErr
	}
	if readyPayload.State != nil && readyPayload.State.Session != nil && readyPayload.State.Session.EntriesRemaining {
		if err := h.pushStateTo(ctx, me, conn); err != nil {
			cancel()
			loadErr := newLoadError(me.config.Name, "ready", "send_session_failed", fmt.Errorf("send session pages: %w", err))
			loadErr.StderrLog = me.stderrLogPath
			return nil, loadErr
		}
	}
	// A restarted extension is already in h.exts, where Extensions and the flag readers copy *me.ext under Host.mu, so adoption (which rewrites the held Extension's registries) holds it. A restart adopts into the Extension it holds and never stores the pointer again, because handleEventSubscription and the registration calls load it after they release Host.mu. The adoption runs before the loop that serves this connection's calls starts: a call the new process makes after its ready (registerTool, registerDeclaration, event.subscribe, ownThinkingRuns) writes into that Extension, and an adoption that ran after it would replace the registration it added with the one from the register payload.
	ext := h.buildExtension(me, reg)
	h.mu.Lock()
	adopted := isRestart && me.ext != nil
	if adopted {
		ext = adoptRestartedExtension(me.ext, ext)
	}
	h.mu.Unlock()

	// Reverse provider callbacks may call the host while registering.
	h.goHandleIncoming(me, conn)
	// On a crash restart the providers are already registered and their
	// handlers resolve the current connection at call time, so re-registering would duplicate
	// them. Same binary → same providers, so skip.
	for _, provider := range reg.Providers {
		if provider.Native != nil {
			if err := h.registerNativeProvider(ctx, me, conn, provider.Native, !isRestart); err != nil {
				return nil, err
			}
		}
	}
	if !isRestart {
		for _, provider := range reg.Providers {
			if provider.Native != nil {
				continue
			}
			var cfg extension.ProviderConfig
			if err := json.Unmarshal(provider.Config, &cfg); err != nil {
				_ = conn.Close("provider registration failed")
				cancel()
				loadErr := newLoadError(me.config.Name, "register", "provider_config_invalid", fmt.Errorf("provider %s: decode config: %w", provider.Name, err))
				loadErr.StderrLog = me.stderrLogPath
				return nil, loadErr
			}
			if err := h.queueLoadedProvider(me, conn, provider, cfg); err != nil {
				_ = conn.Close("provider registration failed")
				cancel()
				loadErr := newLoadError(me.config.Name, "register", "provider_config_invalid", err)
				loadErr.StderrLog = me.stderrLogPath
				return nil, loadErr
			}
		}
	}

	if !isRestart {
		if err := h.registerExtensionAPI(me, reg); err != nil {
			_ = conn.Close("registration failed")
			cancel()
			loadErr := newLoadError(me.config.Name, "register", "registration_invalid", err)
			loadErr.StderrLog = me.stderrLogPath
			return nil, loadErr
		}
	}

	if len(reg.Providers) > 0 {
		me.releaseLiveness = conn.holdLiveness()
	}
	if h.uiBridge != nil {
		h.uiBridge.RegisterExtConn(me.config.Name, conn, reg.WantsModelRegistry)
	}

	me.resetToolRenderers(reg.ToolRenderers)
	if !adopted {
		// The first registration stores the pointer before the extension is published. The call loop already runs, so a call that needs the Extension can find it not yet built.
		h.mu.Lock()
		me.ext = ext
		early := me.earlyOwnsThinkingRuns
		me.earlyOwnsThinkingRuns = nil
		h.mu.Unlock()
		if early != nil {
			ext.SetOwnsThinkingRuns(*early) // pig additive (D214): a call that arrived before the registration was applied
		}
	}
	me.supervisor.RecordSuccess()
	if isRestart && h.uiBridge != nil {
		// The ready frame of this restart carried the catalog of the previous generation (the live registry, which the adoption above replaced after the frame was built), and the adoption bumps neither hostStateEpoch nor runtimeStateGen: push the state now so the extension's replica holds the adopted catalog. The connection holds no cache yet, so the push is the full snapshot. A packed cell's member is started again as a new managed extension, so it has no such window. A failed push is the crash path's business, as for the other fire-and-forget pushers.
		_ = h.pushStateTo(ctx, me, conn)
	}

	return ext, nil
}

// waitForRegister reads messages until we get a register or context expires.
// A Node realm can take part in the shared event bus while its factory loads, before it registers; those calls are served here.
func (h *Host) waitForRegister(ctx context.Context, me *managedExt, conn *Conn) (*RegisterPayload, error) {
	lanes := newCallLanes()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case env, ok := <-conn.Incoming():
			if !ok {
				if failure := conn.failureError(); failure != nil {
					return nil, fmt.Errorf("connection closed before register: %w", failure)
				}
				return nil, errors.New("connection closed before register")
			}
			if env.barrier != nil {
				env.barrier.release()
				continue
			}
			if conn.applyHeld(env) {
				continue
			}
			if env.Type == MsgNotify && env.Notify != nil && env.Notify.Method == NotifyReportError {
				// An error reported while the extension loads is lost, as Pi's is (loader.ts createExtensionRuntime's `reportError: () => {}`); it still counts as applied.
				conn.reportApplied()
				continue
			}
			if env.Type == MsgRegister && env.Register != nil {
				return env.Register, nil
			}
			if env.Type == MsgCall && env.Call != nil && loadingBusCall(env.Call.Method) {
				h.queueCallDone(me, conn, lanes, env.ID, env.Call, env.ackCounted, env.afterAck, env.afterAckCancel, nil)
				continue
			}
			if env.Type == MsgCall {
				conn.dropReservedHostCall(env.ID)
			}
			if env.Type == MsgNotify && env.Notify != nil && env.Notify.Method == NotifyLoadFailed {
				var failure FactoryLoadError
				if err := json.Unmarshal(env.Notify.Args, &failure); err != nil || failure.Message == "" {
					return nil, fmt.Errorf("decode load failure: %s", env.Notify.Args)
				}
				return nil, &failure
			}
			// Ignore non-register messages during handshake.
		}
	}
}

// Ports packages/coding-agent/src/core/extensions/loader.ts
func validateRegisterPayload(expectedName string, reg *RegisterPayload) error {
	if reg == nil {
		return errors.New("missing register payload")
	}
	if strings.TrimSpace(reg.Name) == "" {
		return errors.New("register.name is required")
	}
	// upstream: packages/coding-agent/src/core/extensions/loader.ts:registerTool
	for _, tool := range reg.Tools {
		parameters := bytes.TrimSpace(tool.Parameters)
		if len(parameters) != 0 && !json.Valid(parameters) {
			return fmt.Errorf("tool %q has invalid parameters JSON", tool.Name)
		}
		if len(parameters) == 0 || parameters[0] != '{' {
			return fmt.Errorf(`Tool "%s" registered by extension "%s" must define an object parameter schema.`, tool.Name, expectedName)
		}
	}
	// upstream: packages/coding-agent/src/core/extensions/loader.ts:302-305 (#10054): every registration is validated before a later one replaces it.
	for _, command := range reg.Commands {
		if command.Name == "" {
			return fmt.Errorf(`Command registered by extension "%s" must have a non-empty string name. Use pi.registerCommand("name", { description, handler }).`, expectedName)
		}
	}
	// Upstream registration writes each name into a Map, so a repeated name
	// keeps its first position and its last definition.
	var err error
	if reg.Tools, err = lastRegistrationWins("tool", reg.Tools, func(t ToolDecl) string { return t.Name }); err != nil {
		return err
	}
	if reg.Commands, err = lastRegistrationWins("command", reg.Commands, func(c CommandDecl) string { return c.Name }); err != nil {
		return err
	}
	if reg.Shortcuts, err = lastRegistrationWins("shortcut", reg.Shortcuts, func(s ShortcutDecl) string { return s.Key }); err != nil {
		return err
	}
	reg.flagDefaults = make(map[string]any, len(reg.Flags))
	for _, flag := range reg.Flags {
		if len(flag.Default) == 0 {
			continue
		}
		var value any
		if err := json.Unmarshal(flag.Default, &value); err != nil {
			return fmt.Errorf("flag %q has an invalid default: %w", flag.Name, err)
		}
		kind := "object"
		switch value.(type) {
		case bool:
			kind = "boolean"
		case string:
			kind = "string"
		case float64:
			kind = "number"
		}
		if kind != flag.Type {
			return fmt.Errorf("Invalid default for flag %q: expected %s, got %s", flag.Name, flag.Type, kind)
		}
		if _, exists := reg.flagDefaults[flag.Name]; !exists {
			reg.flagDefaults[flag.Name] = value
		}
	}
	if reg.Flags, err = lastRegistrationWins("flag", reg.Flags, func(f FlagDecl) string { return f.Name }); err != nil {
		return err
	}
	// Pi queues every registerProvider call of the load in an array (loader.ts:221-231, where unregisterProvider also filters the name's entries out) and applies each in order through the registry (runner.ts:471-487, agent-session-services.ts:158-169), which merges defined values over the earlier registration (model-runtime.ts:965-986), so every declaration of a name is kept here and queued in order; only an empty name is refused. Tools, commands, shortcuts, flags and renderers are Maps in Pi's loader, hence lastRegistrationWins above and below.
	for _, provider := range reg.Providers {
		if provider.Name == "" {
			return errors.New("provider name is required")
		}
	}
	for _, provider := range reg.Providers {
		if provider.Native != nil && provider.Native.ID != provider.Name {
			return fmt.Errorf("native provider %q id %q does not match registration", provider.Name, provider.Native.ID)
		}
	}
	if reg.MessageRenderers, err = lastRegistrationWins("message renderer", reg.MessageRenderers, func(r MessageRendererDecl) string { return r.CustomType }); err != nil {
		return err
	}
	if reg.EntryRenderers, err = lastRegistrationWins("entry renderer", reg.EntryRenderers, func(r EntryRendererDecl) string { return r.CustomType }); err != nil {
		return err
	}
	if err := validateHandlerDeclarations(reg.Handlers); err != nil {
		return err
	}
	for _, tool := range reg.Tools {
		if len(tool.ConstrainedSampling) > 0 && !json.Valid(tool.ConstrainedSampling) {
			return fmt.Errorf("tool %q has invalid constrained_sampling JSON", tool.Name)
		}
		if len(tool.OutputSchema) > 0 && !json.Valid(tool.OutputSchema) {
			return fmt.Errorf("tool %q has invalid output_schema JSON", tool.Name)
		}
	}
	for _, provider := range reg.Providers {
		if len(provider.Config) > 0 && !json.Valid(provider.Config) {
			return fmt.Errorf("provider %q has invalid config JSON", provider.Name)
		}
	}
	return nil
}

func validateHandlerDeclarations(handlers []HandlerDecl) error {
	ids := make(map[int]struct{}, len(handlers))
	for _, handler := range handlers {
		if handler.Event == "" {
			return errors.New("event handler name is required")
		}
		if handler.HandlerID <= 0 {
			return fmt.Errorf("event handler %q requires a positive handler_id", handler.Event)
		}
		if _, duplicate := ids[handler.HandlerID]; duplicate {
			return fmt.Errorf("duplicate event handler id %d", handler.HandlerID)
		}
		ids[handler.HandlerID] = struct{}{}
	}
	return nil
}

// lastRegistrationWins applies upstream Map.set semantics to repeated
// registrations: each name keeps the position of its first registration and
// the value of its last. An empty name is an error.
func lastRegistrationWins[T any](kind string, values []T, nameOf func(T) string) ([]T, error) {
	index := make(map[string]int, len(values))
	out := values[:0:0]
	for _, value := range values {
		name := nameOf(value)
		if name == "" {
			return nil, fmt.Errorf("%s name is required", kind)
		}
		if at, ok := index[name]; ok {
			out[at] = value
			continue
		}
		index[name] = len(out)
		out = append(out, value)
	}
	return out, nil
}

// adoptRestartedExtension keeps the Extension a runner already holds for a restarted extension. Its handlers, tools, commands, flags, shortcuts, message and entry renderers and Markdown transformer become exactly the new registration, so what the new process registers reaches dispatch and what only the old process registered does not. Its tool renderer resolver is the same for every generation: it asks the process the managedExt runs now. An isolated restart and a packed cell's recovery adopt the same way.
func adoptRestartedExtension(previous, built *extension.Extension) *extension.Extension {
	previous.ReplaceEventHandlers(built)
	previous.ReplaceRegisteredTools(built)
	previous.ReplaceDeclarations(built)
	previous.SetOwnsThinkingRuns(built.OwnsThinkingRuns()) // pig additive (D214): the new process's own value, not the old one's
	return previous
}

// buildExtension translates a RegisterPayload into an extension.Extension struct
// suitable for inproc.Runner consumption.
func (h *Host) buildExtension(me *managedExt, reg *RegisterPayload) *extension.Extension {
	path, resolvedPath := extensionSourcePaths(me.config)
	ext := &extension.Extension{
		Name:             me.config.Name,
		Path:             path,
		ResolvedPath:     resolvedPath,
		SourceInfo:       h.extensionSourceInfo(me),
		Tools:            make(map[string]extension.RegisteredTool, len(reg.Tools)),
		Commands:         make(map[string]extension.RegisteredCommand, len(reg.Commands)),
		MessageRenderers: make(map[string]extension.MessageRenderer, len(reg.MessageRenderers)),
		EntryRenderers:   make(map[string]extension.EntryRenderer, len(reg.EntryRenderers)),
		Flags:            make(map[string]extension.ExtensionFlag, len(reg.Flags)),
		Shortcuts:        make(map[extension.KeyID]extension.ExtensionShortcut, len(reg.Shortcuts)),
		Handlers:         make(map[string][]extension.HandlerFn),
	}
	ext.InitializeEventHandlers()

	// Build tools.
	for _, td := range reg.Tools {
		tool := td // capture
		source := tool.Source
		if source == "" {
			source = me.config.Name // default: extension name (matches upstream sourceInfo stamping)
		}
		definition := extension.ToolDefinition{
			Name:                tool.Name,
			Label:               tool.Label,
			Description:         tool.Description,
			Parameters:          tool.Parameters,
			ConstrainedSampling: tool.ConstrainedSampling,
			PromptSnippet:       tool.PromptSnippet,
			PromptGuidelines:    tool.PromptGuidelines,
			ExecutionMode:       extension.ToolExecutionMode(tool.ExecutionMode),
			RenderShell:         extension.ToolRenderShell(tool.RenderShell),
			Execute:             h.makeToolExecuteFunc(me, tool.Name),
			BuiltInRenderers:    tool.BuiltInRenderers,
			OutputSchema:        tool.OutputSchema,
			Exposure:            extension.ToolExposure(tool.Exposure),
			Namespace:           tool.Namespace,
			Annotations:         tool.Annotations,
			DefaultActive:       tool.DefaultActive,
			LenientValidation:   tool.LenientValidation,
			IntentField:         tool.IntentField,
			StreamsPartialArgs:  tool.StreamsPartialArgs,
		}
		if tool.PreparesLoadout {
			definition.PrepareLoadout = h.makeToolPrepareLoadout(me, tool.Name)
		}
		if tool.ReachesTools {
			definition.ReachesTools = h.makeToolReachesTools(me, tool.Name)
		}
		if tool.PreparesArguments {
			definition.PrepareArguments = h.makeToolPrepareArguments(me, tool.Name)
		}
		if tool.StreamsPartialArgs {
			definition.OnPartialArgs = h.makeToolPartialArgs(me)
		}
		definition.ReserveCallOrder = toolCallOrder(me)
		definition.MayTakeFileMutationQueue = true
		if tool.RendersCall {
			definition.RenderCall = h.makeToolRenderCall(me, tool.Name)
		}
		if tool.RendersResult {
			definition.RenderResult = h.makeToolRenderResult(me, tool.Name)
		}
		ext.Tools[td.Name] = extension.RegisteredTool{Definition: definition, SourceInfo: h.extensionSourceInfo(me), Source: source}
		ext.ToolOrder = append(ext.ToolOrder, td.Name)
	}

	// Build commands.
	for _, cd := range reg.Commands {
		cmd := cd // capture
		registered := extension.RegisteredCommand{
			Name:        cmd.Name,
			Description: cmd.Description,
			SourceInfo:  ext.SourceInfo,
			Handler:     h.makeCommandHandler(me, cmd.Name),
		}
		if cmd.ArgumentCompletions {
			registered.GetArgumentCompletions = makeCommandArgumentCompletions(me, cmd.Name)
		}
		ext.SetRegisteredCommand(cd.Name, registered)
	}

	// Build shortcuts.
	for _, sd := range reg.Shortcuts {
		sc := sd // capture
		ext.SetRegisteredShortcut(extension.KeyID(sd.Key), extension.ExtensionShortcut{
			Shortcut:      extension.KeyID(sc.Key),
			Description:   sc.Description,
			Handler:       h.makeShortcutHandler(me, sc.Key),
			ExtensionPath: path,
			Action:        sc.Action,
			Global:        sc.Global,
		})
	}

	for _, fd := range reg.Flags {
		// Defaults are validated before construction. The declaration keeps its last default, while runtime values keep the first.
		var defaultValue any
		if len(fd.Default) > 0 {
			if err := json.Unmarshal(fd.Default, &defaultValue); err != nil {
				panic(fmt.Sprintf("validated flag default for %q: %v", fd.Name, err))
			}
		}
		ext.SetRegisteredFlag(fd.Name, extension.ExtensionFlag{
			Name:          fd.Name,
			Description:   fd.Description,
			Type:          extension.FlagType(fd.Type),
			Default:       defaultValue,
			ExtensionPath: path,
		})
	}

	for _, rd := range reg.MessageRenderers {
		customType := rd.CustomType
		ext.SetMessageRenderer(customType, h.makeMessageRenderer(me, customType))
	}

	for _, rd := range reg.EntryRenderers {
		customType := rd.CustomType
		ext.SetEntryRenderer(customType, h.makeEntryRenderer(me, customType))
	}

	ext.ToolRenderers = append(ext.ToolRenderers, h.makeToolRendererResolver(me))

	if reg.MarkdownTransformer {
		proxy := &markdownTransformProxy{conn: func() *Conn { return me.current().connection() }, inactivity: rendererInactivity}
		var messageTypes []extension.MarkdownMessageType
		if reg.MarkdownMessageTypes != nil {
			messageTypes = make([]extension.MarkdownMessageType, 0, len(*reg.MarkdownMessageTypes))
			for _, messageType := range *reg.MarkdownMessageTypes {
				messageTypes = append(messageTypes, extension.MarkdownMessageType(messageType))
			}
		}
		ext.MarkdownTransformer = extension.NewMarkdownTransformerRegistration(proxy.transform, messageTypes)
	}

	// Build event handlers.
	for _, hd := range reg.Handlers {
		h := hd // capture
		ext.AddJSONEventHandler(h.Event, h.HandlerID, me.makeEventHandler(h.Event, h.HandlerID))
	}
	if me.hostsNodeRuntime() {
		// pig additive (D19): Pi runs its tools on the extensions' event loop; a Node process takes one turn of its own before a tool's result reaches it.
		ext.EventLoopTurn = func(ctx context.Context) error {
			conn := me.connection()
			if conn == nil {
				return nil
			}
			return conn.awaitEventLoopTurn(ctx)
		}
	}

	ext.InitializeToolRegistry()
	ext.InitializeDeclarationRegistry()
	ext.InitializeThinkingRuns()
	ext.SetOwnsThinkingRuns(reg.OwnsThinkingRuns) // pig additive (D214): the register frame carries the extension's value at load
	return ext
}

// pig divergence (D56): renderer inactivity and transport heartbeat are separate host policy.
const rendererInactivity = 5 * time.Second

// makeEntryRenderer returns an extension.EntryRenderer that renders a custom
// session entry over the socket. Like makeMessageRenderer it hands back a lazy
// proxy: the render loop never blocks and IPC happens off the TUI loop.
func (h *Host) makeEntryRenderer(me *managedExt, customType string) extension.EntryRenderer {
	return func(entry extension.CustomEntry, options extension.EntryRenderOptions, _ extension.Theme) extension.Component {
		me := me.current()
		return newEntryRenderProxyComponent(
			me.config.Name,
			customType,
			entry,
			options,
			me.connection(),
			rendererInactivity,
			func() {
				if h.uiBridge != nil {
					h.uiBridge.Invalidate()
				}
			},
		)
	}
}

func (h *Host) makeMessageRenderer(me *managedExt, customType string) extension.MessageRenderer {
	return func(message extension.CustomMessage, options extension.MessageRenderOptions, _ extension.Theme) extension.Component {
		me := me.current()
		return newRenderProxyComponent(
			me.config.Name,
			customType,
			message,
			options,
			me.connection(),
			rendererInactivity,
			func() {
				if h.uiBridge != nil {
					h.uiBridge.Invalidate()
				}
			},
		)
	}
}

// makeToolExecuteFunc returns a ToolExecuteFunc that dispatches tool calls
// over the socket to the subprocess extension.
//
// Tools intentionally do not get a host completion or inactivity timeout, for the
// same reason commands do not. Upstream awaits ToolDefinition.execute with no
// host-imposed deadline and passes the tool the same ExtensionContext.ui that
// commands receive, so a tool may legitimately host a long-lived interactive
// overlay via ctx.ui.custom() and block on a human for as long as it takes.
// A host deadline here surfaced as `context deadline exceeded` on the tool
// result, which the model reads as a failure and reasons past, silently
// discarding the answer the user was still typing. The caller-owned ctx
// remains authoritative for cancellation.
func (h *Host) makeToolExecuteFunc(me *managedExt, toolName string) extension.ToolExecuteFunc {
	return h.toolExecuteFunc(toolName, toolTarget{
		connection: func() *Conn { return me.current().connection() },
		syncState:  func(ctx context.Context, conn *Conn) error { return h.pushStateTo(ctx, me.current(), conn) },
	})
}

// toolTarget is where a tool's execute runs: the connection that serves it, the state the extension holds before it runs, and the child agent session whose customTools define it ("" for a registered tool).
type toolTarget struct {
	connection   func() *Conn
	syncState    func(context.Context, *Conn) error
	childSession string
}

// toolExecuteFunc returns the ToolExecuteFunc that dispatches tool calls over target's connection; see makeToolExecuteFunc.
func (h *Host) toolExecuteFunc(toolName string, target toolTarget) extension.ToolExecuteFunc {
	return func(
		ctx context.Context,
		toolCallID string,
		params json.RawMessage,
		onUpdate extension.AgentToolUpdateCallback,
	) (extension.AgentToolResult, error) {
		conn := target.connection()
		if conn == nil {
			return extension.AgentToolResult{}, errors.New("extension not connected")
		}

		// upstream: agent-loop.ts:619-647, 820-837 (executeToolCallsParallel, executePreparedToolCall): a batch's calls reach
		// tool.execute in source order. The extension starts a call when its request arrives, so the call writes its state and its
		// request only after every earlier call of the batch wrote its request, and then hands its place on.
		if order, ok := extension.CallOrderFromContext(ctx); ok {
			order.Wait()
			defer order.Release()
			ctx = withRequestIssued(ctx, order.Release)
		}
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		// upstream: agent-loop.ts executeToolCallsParallel: a call's tool_execution_end follows its own execute promise, which settles in the order the extension's runtime answers. The read loop reads the answers in that order, so it records the call's place before the goroutine that waits for the answer runs.
		// The calls the extension made before it answered are dispatched before the result continues: a held call is then in the hold when the agent moves on to tool_execution_end, as its position in Pi's chain requires (jsloop.Turns).
		var dispatched atomic.Pointer[dispatchMark]
		arrived := func() { dispatched.Store(conn.dispatchBarrier(reqCtx)) }
		if slot := agent.ToolSettleFromContext(ctx, toolCallID); slot != nil {
			arrived = func() { dispatched.Store(conn.dispatchBarrier(reqCtx)); slot.Settle() }
		}
		reqCtx = withRequestArrived(reqCtx, arrived)
		// upstream: agent-loop.ts:619-647: the edit and write calls after this one in the batch register in the file mutation queue once this tool's synchronous
		// prefix is over, which the extension may spend taking the queue itself (withFileMutationQueue). The host sees the end of the prefix when it applies the
		// request's first host call that returns a Promise in Pi, or when the runtime reports the handler blocked on something else, and the call's end closes the window.
		if window := agent.ToolStartWindowFromContext(ctx, toolCallID); window != nil {
			defer window.Close()
			reqCtx = withRequestWindow(reqCtx, window)
			reqCtx = withRequestEarlierWindows(reqCtx, agent.ToolEarlierStartWindowsFromContext(ctx, toolCallID))
		}
		stateCtx, endedCall := reqCtx, false
		if reqCtx.Err() != nil && conn.takesCalls() {
			// pig divergence (D111): a call whose context ended before it reached the host still reaches the extension, with its signal aborted, as Pi runs tool.execute with an aborted signal: the state it runs against and its request are written under one bound, ToolAbortGrace. A connection that is closing or closed takes no call: a call that reaches it after a shutdown or a replacement began ends as before.
			sent, stop := abortedCallSendContext(reqCtx)
			defer stop()
			stateCtx, endedCall = sent, true
			reqCtx = withAbortedCallSend(reqCtx, sent)
		}
		if target.syncState != nil {
			if err := target.syncState(stateCtx, conn); err != nil {
				if endedCall && errors.Is(context.Cause(stateCtx), ErrToolAborted) {
					return extension.AgentToolResult{}, ErrToolAborted
				}
				return extension.AgentToolResult{}, fmt.Errorf("sync extension state for tool %s: %w", toolName, err)
			}
		}
		// A nested call made by an extension on this same connection carries its executeTool id: executeIds are per connection, so no other caller's id may reach this runtime.
		executeID := ""
		if caller, ok := ctx.Value(nestedCallerKey{}).(nestedCaller); ok && caller.conn == conn {
			executeID = caller.executeID
		}

		resp, err := conn.requestWithUpdates(reqCtx, &Envelope{
			Type: MsgRequest,
			Request: &RequestPayload{
				Method:        MethodToolCall,
				Tool:          toolName,
				ToolCallID:    toolCallID,
				Batch:         agent.ToolBatchFromContext(ctx, toolCallID),
				ToolCallIndex: toolCallIndexOf(ctx, toolCallID),
				Args:          params,
				OwnSignal:     extension.OwnsSignal(ctx),
				ExecuteID:     executeID,
				ChildSession:  target.childSession,
			},
		}, toolUpdateSink(onUpdate))
		awaitReplyDispatch(conn, dispatched.Load())
		if errors.Is(err, ErrToolAborted) {
			return extension.AgentToolResult{}, err
		}
		if err != nil {
			return extension.AgentToolResult{}, fmt.Errorf("tool %s: %w", toolName, err)
		}

		if resp.Response != nil && resp.Response.Error != nil {
			return extension.AgentToolResult{}, resp.Response.Error.ToError()
		}

		// Convert subprocess ToolResult → agent.AgentToolResult so
		// the bridge layer's type assertion succeeds.
		if resp.Response != nil && resp.Response.Result != nil {
			raw := resp.Response.Result
			var result ToolResult
			if err := json.Unmarshal(raw, &result); err != nil {
				if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
					return extension.AgentToolResult{}, fmt.Errorf("tool %s: %w", toolName, err)
				}
				// Extension returned a plain value (string, number, etc.)
				// instead of a {content, details, is_error} object.
				// Unwrap JSON string or use raw JSON as content.
				var plain string
				if uerr := json.Unmarshal(raw, &plain); uerr != nil {
					plain = string(raw)
				}
				result.Content = []ai.ToolResultMessageContent{ai.TextContent{Text: plain}}
			}
			return agent.AgentToolResult{
				MemberOrder:       result.MemberOrder,
				Content:           result.Content,
				Details:           orderedjson.Value(result.Details),
				StructuredContent: result.StructuredContent,
				IsError:           result.IsError,
				Usage:             result.Usage,
				Terminate:         result.Terminate,
				Preview:           result.Preview,
			}, nil
		}

		return extension.AgentToolResult{}, nil
	}
}

// toolCallIndexOf is the position of the call among the tool calls of the assistant message that issued it, which agent-loop.ts executes as one batch; nil when no assistant message issued the call.
func toolCallIndexOf(ctx context.Context, toolCallID string) *int {
	hook, ok := agent.ToolCallHookContextFrom(ctx)
	if !ok || hook.AssistantMessage == nil {
		return nil
	}
	index := 0
	for _, block := range hook.AssistantMessage.Content {
		call, isCall := block.(ai.ToolCall)
		if !isCall {
			continue
		}
		if call.ID == toolCallID {
			return &index
		}
		index++
	}
	return nil
}

// toolCallOrder reserves a call's place in the order the tool_call requests of the extension's connection are written. A
// connection that is gone reserves nothing: the call then fails as not connected.
func toolCallOrder(me *managedExt) func(json.RawMessage) *extension.CallOrder {
	return func(json.RawMessage) *extension.CallOrder {
		conn := me.current().connection()
		if conn == nil {
			return nil
		}
		place := conn.toolOrder.Reserve()
		return &extension.CallOrder{Wait: place.Wait, Release: place.Release}
	}
}

// makeToolPartialArgs returns a fire-and-forget notifier for partial tool arguments streamed during an assistant turn.
func (h *Host) makeToolPartialArgs(me *managedExt) extension.ToolPartialArgsFunc {
	return func(_ context.Context, evt extension.ToolPartialArgsEvent) {
		conn := me.current().connection()
		if conn == nil {
			return
		}
		raw, err := json.Marshal(evt)
		if err != nil {
			return
		}
		_ = conn.Send(&Envelope{Type: MsgNotify, Notify: &NotifyPayload{Method: NotifyToolPartialArgs, Args: raw}})
	}
}

// makeToolPrepareArguments returns a tool's prepareArguments, which runs in the extension: the host validates the arguments the
// hook returns, as upstream's prepareToolCall does (agent-loop.ts:707-716). An error the extension answers is the hook's throw, and
// its message is the tool call's error result. Like upstream's synchronous hook it has no call context, so the extension's load
// context bounds it.
func (h *Host) makeToolPrepareArguments(me *managedExt, toolName string) extension.ToolPrepareArgumentsFunc {
	return func(args json.RawMessage) (json.RawMessage, error) {
		me := me.current()
		conn := me.connection()
		if conn == nil {
			return nil, errors.New("extension not connected")
		}
		ctx := me.ownerContext()
		if ctx == nil {
			ctx = context.Background()
		}
		resp, err := conn.Request(ctx, &Envelope{Type: MsgRequest, Request: &RequestPayload{Method: RequestPrepareArguments, Tool: toolName, Args: args}})
		if err != nil {
			return nil, fmt.Errorf("tool %s: %w", toolName, err)
		}
		if resp.Response == nil {
			return nil, nil
		}
		if resp.Response.Error != nil {
			return nil, resp.Response.Error.ToError()
		}
		return resp.Response.Result, nil
	}
}

// makeToolReachesTools returns a tool's reachesTools, which runs in the extension. A request the connection could not deliver reaches no tools. An error the extension answers is the hook's throw: it panics with that error, as the loadout hook does, and the caller (an extension's tool_call handler) reports it as its own failure. Like upstream's synchronous hook it has no call context, so the extension's load context bounds it.
//
// upstream: types.ts:621 (reachesTools)
func (h *Host) makeToolReachesTools(me *managedExt, toolName string) extension.ToolReachesToolsFunc {
	return func(input json.RawMessage) extension.ToolReach {
		me := me.current()
		conn := me.connection()
		if conn == nil {
			return extension.ToolReach{}
		}
		ctx := me.ownerContext()
		if ctx == nil {
			//portlint:allow ctxbackground Pi's reachesTools is synchronous and takes no signal (types.ts:621); an extension with no load context has nothing to bound the call
			ctx = context.Background()
		}
		resp, err := conn.Request(ctx, &Envelope{Type: MsgRequest, Request: &RequestPayload{Method: RequestReachesTools, Tool: toolName, Args: input}})
		if err != nil || resp.Response == nil {
			return extension.ToolReach{}
		}
		if resp.Response.Error != nil {
			panic(resp.Response.Error.ToError())
		}
		var all string
		if json.Unmarshal(resp.Response.Result, &all) == nil {
			return extension.ToolReach{All: all == "all"}
		}
		var words []string
		if json.Unmarshal(resp.Response.Result, &words) != nil {
			return extension.ToolReach{}
		}
		return extension.ToolReach{Words: words}
	}
}

// toolUpdateSink adapts the agent's update callback to wire partial results.
// Upstream passes every tool an onUpdate; a nil or foreign callback drops
// updates, as the agent has nowhere to show them.
func toolUpdateSink(onUpdate extension.AgentToolUpdateCallback) func(json.RawMessage) {
	return func(raw json.RawMessage) {
		if onUpdate == nil {
			return
		}
		var partial ToolResult
		if err := json.Unmarshal(raw, &partial); err != nil {
			return
		}
		onUpdate(agent.AgentToolResult{
			MemberOrder:       partial.MemberOrder,
			Content:           partial.Content,
			Details:           orderedjson.Value(partial.Details),
			StructuredContent: partial.StructuredContent,
			IsError:           partial.IsError,
			Usage:             partial.Usage,
			Terminate:         partial.Terminate,
			Preview:           partial.Preview,
		})
	}
}

// invocationError keeps transport failure propagation separate from diagnostic ownership.
func (h *Host) invocationError(err error) error {
	if h.crashHandler() == nil {
		return err
	}
	_, transport := errors.AsType[*TransportError](err)
	_, heartbeat := errors.AsType[*ExtensionUnresponsiveError](err)
	// pig divergence (D56): the lifecycle handler owns a connection failure's diagnostic, while callers still receive the typed error.
	if transport || heartbeat {
		return &invocation.LifecycleError{Err: err}
	}
	return err
}

// makeCommandHandler returns a CommandHandler that dispatches commands over
// the socket to the subprocess extension.
//
// Commands intentionally do not get a host completion or inactivity timeout.
// Unlike tool/event responses, extension commands are allowed to host
// long-lived interactive UIs via ctx.ui.custom() and can legitimately stay
// open for minutes. Applying the 5s default timeout here makes an interactive
// command exit with `context deadline exceeded` after its overlay closes.
// The caller-owned ctx remains authoritative for cancellation.
func (h *Host) makeCommandHandler(me *managedExt, cmdName string) extension.CommandHandler {
	return func(ctx context.Context, args string) error {
		me := me.current()
		conn := me.connection()
		if conn == nil {
			return errors.New("extension not connected")
		}

		argsJSON, err := json.Marshal(args)
		if err != nil {
			return fmt.Errorf("marshal command args: %w", err)
		}

		if err := h.pushStateTo(ctx, me, conn); err != nil {
			return me.dispatchError(fmt.Errorf("sync extension state for command %s: %w", cmdName, h.invocationError(err)))
		}

		me.commands.begin()
		defer me.commands.end()
		flight := h.beginCommandFlight(me)
		defer h.endCommandFlight(flight)
		ctx = h.withCommandSuspension(ctx, flight)
		if !flight.node {
			// pig divergence (D86): a command of a runtime that cannot report its waits is suspended once it outlives the quantum, so Pi's next stdin line is admitted.
			ctx = withRequestQuantum(ctx, nil)
		}
		resp, err := conn.Request(ctx, &Envelope{
			Type: MsgRequest,
			Request: &RequestPayload{
				Method: "command",
				Tool:   cmdName,
				Args:   argsJSON,
			},
		})
		if err != nil {
			return me.dispatchError(fmt.Errorf("command %s: %w", cmdName, h.invocationError(err)))
		}

		if h.heldAfterInputEnd(flight) {
			// pig additive (D19): Pi exits before a suspended command's continuation can respond once stdin ended, unless a suspended session_shutdown handler keeps it alive.
			h.commandFlightMu.Lock()
			alive := h.quitSuspended()
			h.commandFlightMu.Unlock()
			select {
			case <-alive:
			default:
				h.setCommandHeld(flight, true)
				select {
				case <-alive:
					h.setCommandHeld(flight, false)
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		if resp.Response != nil && resp.Response.Error != nil {
			return me.answerError(resp.Response.Error)
		}

		return nil
	}
}

// makeCommandArgumentCompletions asks the extension for a command's
// getArgumentCompletions. The caller runs it off the TUI loop, as upstream
// awaits it.
func makeCommandArgumentCompletions(me *managedExt, cmdName string) extension.ArgumentCompletionsFunc {
	return func(prefix string) ([]extension.AutocompleteItem, error) {
		me := me.current()
		conn := me.connection()
		if conn == nil {
			return nil, errors.New("extension not connected")
		}
		args, err := json.Marshal(prefix)
		if err != nil {
			return nil, err
		}
		resp, err := conn.Request(context.Background(), &Envelope{
			Type:    MsgRequest,
			Request: &RequestPayload{Method: RequestCommandArgumentCompletions, Tool: cmdName, Args: args},
		})
		if err != nil {
			return nil, fmt.Errorf("command %s argument completions: %w", cmdName, err)
		}
		if resp.Response == nil {
			return nil, nil
		}
		if resp.Response.Error != nil {
			return nil, resp.Response.Error.ToError()
		}
		var items []extension.AutocompleteItem
		if len(resp.Response.Result) > 0 {
			if err := json.Unmarshal(resp.Response.Result, &items); err != nil {
				return nil, fmt.Errorf("command %s argument completions: %w", cmdName, err)
			}
		}
		return items, nil
	}
}

// makeShortcutHandler returns a ShortcutHandler that dispatches shortcuts
// over the socket to the subprocess extension.
func (h *Host) makeShortcutHandler(me *managedExt, key string) extension.ShortcutHandler {
	return func(ctx context.Context) error {
		me := me.current()
		conn := me.connection()
		if conn == nil {
			return errors.New("extension not connected")
		}
		if err := h.pushStateTo(ctx, me, conn); err != nil {
			return me.dispatchError(fmt.Errorf("sync extension state for shortcut %s: %w", key, h.invocationError(err)))
		}

		resp, err := conn.Request(ctx, &Envelope{
			Type: MsgRequest,
			Request: &RequestPayload{
				Method: "shortcut",
				Tool:   key,
			},
		})
		if err != nil {
			return me.dispatchError(fmt.Errorf("shortcut %s: %w", key, h.invocationError(err)))
		}

		if resp.Response != nil && resp.Response.Error != nil {
			return me.answerError(resp.Response.Error)
		}

		return nil
	}
}

func (h *Host) handleEventSubscription(me *managedExt, call *CallPayload) (*CallResultPayload, error) {
	var request struct {
		Event     string `json:"event"`
		HandlerID int    `json:"handlerId"`
	}
	if err := json.Unmarshal(call.Args, &request); err != nil {
		return nil, fmt.Errorf("parse %s args: %w", call.Method, err)
	}
	if request.Event == "" || request.HandlerID <= 0 {
		return nil, fmt.Errorf("%s requires event and handlerId", call.Method)
	}
	h.mu.Lock()
	registered := h.exts[me.config.Name]
	h.mu.Unlock()
	if registered != me || me.ext == nil {
		return nil, errors.New("extension registration is no longer active")
	}
	if call.Method == "event.subscribe" {
		me.ext.AddJSONEventHandler(request.Event, request.HandlerID, me.makeEventHandler(request.Event, request.HandlerID))
	} else {
		me.ext.RemoveEventHandler(request.Event, request.HandlerID)
	}
	return &CallResultPayload{}, nil
}

// beforeEventSignal is the AbortSignal of a session_before_compact or session_before_tree event (types.ts SessionBeforeCompactEvent.signal, SessionBeforeTreeEvent.signal), nil for any other event or an event without one.
func beforeEventSignal(event any) context.Context {
	switch e := event.(type) {
	case extension.SessionBeforeCompactEvent:
		return e.Signal
	case *extension.SessionBeforeCompactEvent:
		if e != nil {
			return e.Signal
		}
	case extension.SessionBeforeTreeEvent:
		return e.Signal
	case *extension.SessionBeforeTreeEvent:
		if e != nil {
			return e.Signal
		}
	}
	return nil
}

// runAwaitsEvent reports the events whose handlers Pi's run awaits with no race against its abort: tool_call (agent-loop.ts:738 beforeToolCall = agent-session.ts:719-729 = runner.ts:1256-1274 emitToolCall), tool_result and context. The request is sent without the run's cancel and the abort reaches the handler as its signal, as for session_before_compact and session_before_tree.
func runAwaitsEvent(event string) bool {
	return event == "tool_call" || event == "tool_result" || event == "context"
}

// unawaitedFirstSuspension reports the events whose caller goes on at the first handler's first suspension: input and before_agent_start (rpcAwaitHandler holds the prompt's stdin line through them, and Pi's loop reads the next line while they await I/O: agent-session.ts prompt() awaits emitInput and emitBeforeAgentStart, rpc-mode.ts starts every line with `void handleInputLine`) and the two events Pi emits with `void this._extensionRunner.emit(...)` and does not await, session_info_changed (agent-session.ts:4122) and thinking_level_select (agent-session.ts:2801).
func unawaitedFirstSuspension(event string) bool {
	return event == "input" || event == "before_agent_start" || event == "session_info_changed" || event == "thinking_level_select"
}

// reloadChainEvent reports whether args carry an event Pi's reload awaits in its chain: session_shutdown, session_start or resources_discover with reason reload.
func reloadChainEvent(args []any) bool {
	if len(args) == 0 {
		return false
	}
	switch event := args[0].(type) {
	case extension.SessionShutdownEvent:
		return event.Reason == "reload"
	case extension.SessionStartEvent:
		return event.Reason == "reload"
	case extension.ResourcesDiscoverEvent:
		return event.Reason == "reload"
	}
	return false
}

// makeEventHandler returns a HandlerFn that dispatches events over the socket.
//
//pig:hotpath
func (me *managedExt) makeEventHandler(event string, handlerID int) extension.HandlerFn {
	return func(args ...any) (any, error) {
		conn := me.connection()
		if conn == nil {
			return nil, errors.New("extension not connected")
		}

		parent := context.Background()
		if len(args) > 1 {
			if dispatchContext, ok := args[1].(context.Context); ok && dispatchContext != nil {
				parent = dispatchContext
			}
		}
		// A handler of the dispatch that assigned event.input left the next handlers a different input than the call's own.
		if event == "tool_call" && len(args) > 0 {
			if detached, ok := eventwire.FromContext(parent).Detached().(extension.CustomToolCallEvent); ok {
				args = append([]any{detached}, args[1:]...)
			}
		}
		if event == "mcp_servers_change" {
			// The registration that fired the event waits for its first handler's acknowledgment (inproc Runner.onMcpServersChange). A handler in another process acknowledges here, before a frame is written, so a registration never waits on extension IPC; the request is still sent and its failure reported. Upstream runs that handler's synchronous part inside the registration (runner.ts:465-468).
			invocation.Acknowledge(parent)
		}
		boundaryWire := boundarywire.FromContext(parent)
		if boundaryWire != nil {
			boundaryWire.HandlerStarted()
		}

		var argsJSON json.RawMessage
		var update *extension.MessageUpdateEvent
		var toolUpdate *extension.ToolExecutionUpdateEvent
		if len(args) > 0 {
			update = streamedMessageUpdate(event, args[0], boundaryWire)
			toolUpdate = streamedToolUpdate(event, args[0], boundaryWire)
		}
		// A member an earlier handler of the dispatch left on the event is written over this request's payload. A message_update request that carries members is sent whole, outside the delta stream, and the extension's next delta is a keyframe (message_update_delta.go: a request the stream cannot carry leaves the extension's copy as it is).
		var members []extension.EventMember
		if memberEvent(event) {
			if members = extension.EventMembers(parent); members != nil && update != nil {
				update = nil
				me.messageUpdates.invalidate()
			}
		}
		streamed := update != nil || toolUpdate != nil
		// The dispatch's event, unchanged since an earlier handler encoded it, has that handler's encoding.
		var eventWire *eventwire.Dispatch
		if event == "before_agent_start" || event == "tool_call" || event == "context" || event == "context_with_system" {
			eventWire = eventwire.FromContext(parent)
		}
		var encoded bool
		if eventWire != nil && len(args) > 0 {
			argsJSON, encoded = eventWire.Args()
		}
		if len(args) > 0 && !streamed && !encoded {
			var err error
			argsJSON, err = marshalEventWireIn(parent, boundaryEventWire(wireEventPayload(args[0]), boundaryWire))
			if err != nil {
				return nil, fmt.Errorf("marshal event args: %w", err)
			}
		}
		if members != nil && len(args) > 0 {
			var err error
			if argsJSON, err = applyEventMembers(argsJSON, members); err != nil {
				return nil, fmt.Errorf("marshal event args: %w", err)
			}
		}
		if event == "before_agent_start" && !encoded {
			var err error
			argsJSON, err = promptOptionsEventArgs(parent, argsJSON)
			if err != nil {
				return nil, err
			}
		}
		if eventWire != nil && len(args) > 0 && !encoded {
			eventWire.StoreArgs(argsJSON)
		}
		// The event and session state are read here, in the handler's synchronous prefix. Only the wait for the extension process is a suspension.
		// An agent_before_settle or agent_settled handler runs on the tail from agent_end to agent_settled, and a session_shutdown, session_start or resources_discover handler with reason reload runs inside Pi's reload (agent-session.ts:3815-3861): Pi awaits each in a chain of microtasks, so its loop reads stdin there only while such a handler waits on a timer or I/O.
		var tail *tailFlight
		if event == "agent_before_settle" || event == "agent_settled" || reloadChainEvent(args) {
			tail = me.host.beginTailFlight(me)
			defer me.host.endTailFlight(tail)
		}
		if event == "session_shutdown" {
			dispatch := parent
			parent = withRequestSuspension(parent, func(suspended bool) {
				if suspended {
					if tail != nil {
						me.host.setTailSuspended(tail)
					}
					me.host.setQuitHandlerSuspended()
					handleryield.Report(dispatch)
				}
			}, me.host.inputHasEnded)
			if !me.hostsNodeRuntime() {
				// A Go, Python or Rust handler reports no window. Its Promise-shaped host call (waitForIdle, exec, setModel, a dialog) is where Pi's handler awaits and its loop turns, so the call reports the yield, as a command flight counts it (commandFlight.calls). Without it a handler that waits on the held run never returns.
				parent = withRequestHostCalls(parent, func(_ bool, delta int) {
					if delta > 0 {
						handleryield.Report(dispatch)
					}
				})
			}
		}
		if tail != nil {
			if event != "session_shutdown" {
				// The response never waits for the report: the stdin gate only opens on it.
				parent = withRequestSuspension(parent, func(suspended bool) {
					if suspended {
						me.host.setTailSuspended(tail)
					}
				}, func() bool { return false })
			}
			if !tail.node {
				// pig divergence (D86): a handler of a runtime that cannot report its waits is waiting once it outlives the quantum.
				parent = withRequestQuantum(parent, func() { me.host.setTailSuspended(tail) })
			}
		} else if unawaitedFirstSuspension(event) && !me.hostsNodeRuntime() && invocation.Bound(parent) {
			// pig divergence (D86): a handler whose caller waits for its first suspension (rpcAwaitHandler for input and before_agent_start; Session.dispatchUnawaitedEvent for the two events Pi emits with `void emit`) is suspended once it outlives the quantum. No other event carries the option: the others' callers wait for the handler's completion in Pi too.
			parent = withRequestQuantum(parent, nil)
		}
		// The state push and the request are one stretch of outstanding work, so the heartbeat sees one idle/busy transition per dispatch rather than one per frame.
		conn.beginWork()
		defer conn.endWork()
		stateCtx := parent
		awaited := runAwaitsEvent(event) && parent.Done() != nil
		if awaited {
			// The state push of a handler Pi awaits through the abort is part of the awaited dispatch: the abort must not end it either; the request below reuses this context, which also carries the abort as the handler's signal.
			stateCtx = &signalOnlyCtx{Context: parent, signal: parent}
		}
		if err := me.host.pushStateTo(stateCtx, me, conn); err != nil {
			return nil, me.dispatchError(fmt.Errorf("sync extension state for event %s: %w", event, me.host.invocationError(err)))
		}

		var resp *Envelope
		var err error
		// dispatched holds, for a session_start only, where the read loop leaves the marker that closes once the host dispatched the frames the handler sent before its reply (see the session_start case below). The request can end before its reply is read, so the read loop and this goroutine share it through an atomic.
		var dispatched *atomic.Pointer[dispatchMark]
		request := func() error {
			payload := &RequestPayload{
				Method:      "event",
				Event:       event,
				HandlerID:   handlerID,
				Args:        argsJSON,
				encodedArgs: !streamed,
			}
			// pig divergence (D541): the numbers name messages for the objects of this process only; another process holds its own object for a number.
			// Only a Node runtime shares message objects between its payloads; numbering a message for another SDK would cost a Session allocations it has no use for.
			if (event == "message_start" || event == "message_end" || event == "turn_end" || event == "agent_end") && me.hostsNodeRuntime() {
				payload.MessageSeqs = extension.MessageSequences(parent)
			}
			envelope := &Envelope{Type: MsgRequest, Request: payload}
			switch {
			case update != nil:
				resp, err = conn.requestOrdered(parent, envelope, me.messageUpdates.order(&me.host.messageUpdateShare, conn, *update, payload, args[0], boundaryWire))
			case toolUpdate != nil:
				resp, err = conn.requestOrdered(parent, envelope, me.toolUpdates.order(conn, *toolUpdate, payload, args[0], boundaryWire))
			default:
				requestCtx := parent
				if awaited {
					requestCtx = stateCtx
				}
				if started := extension.DispatchStartedFromContext(parent); started != nil {
					// The request is the handler's start: the process runs requests in the order they arrive.
					requestCtx = withRequestIssued(requestCtx, started)
				}
				if len(args) > 0 && !awaited {
					if signal := beforeEventSignal(args[0]); signal != nil {
						// runner.ts emit awaits every handler with event.signal aborted: the abort reaches the handler as its cancel, not as the end of the wait.
						requestCtx = withRequestSignal(requestCtx, signal)
					}
				}
				if event == "session_start" {
					// Pi's emit returns once the handler has run, and what it did synchronously (an editor it installed with setEditorComponent) is in place. The editor's
					// install is a notice, which the read loop passes to the dispatcher in order but the reply does not wait for: the reply holds until the notices
					// the handler sent before it are dispatched, so the bind that follows the emit finds the editor installed.
					// The escaping closure captures a slot of its own, so no other event pays a heap object for it.
					slot := new(atomic.Pointer[dispatchMark])
					dispatched = slot
					requestCtx = withRequestArrived(requestCtx, func() { slot.Store(conn.dispatchBarrier(parent)) })
				}
				resp, err = conn.Request(requestCtx, envelope)
			}
			return nil
		}
		if observation := ai.StreamObservationFromContext(parent); observation != nil {
			// Pi awaits the handler while the provider keeps running; a Go caller that holds the stream's continuation queue across this wait would freeze it. The process reply settles like an I/O callback.
			_ = observation.AwaitExternal(request)
		} else {
			_ = request()
		}
		if dispatched != nil {
			awaitReplyDispatch(conn, dispatched.Load())
		}
		// The reply's frame is reused once the handler holds nothing of it: what leaves is a copy of its result.
		defer releaseResponse(resp)
		if streamed && (err != nil || resp.Response == nil || resp.Response.Error != nil) {
			// The runtime may not hold the payload this frame carried: the next one is a keyframe.
			if update != nil {
				me.messageUpdates.invalidate()
			} else {
				me.toolUpdates.invalidate()
			}
		}
		if err != nil {
			return nil, me.dispatchError(fmt.Errorf("event %s: %w", event, me.host.invocationError(err)))
		}

		if resp.Response != nil {
			if event == "before_agent_start" && len(args) > 0 && len(resp.Response.Result) > 0 && strings.TrimSpace(string(resp.Response.Result)) != "null" {
				reply := resp.Response.Result
				if result, repeated := eventWire.Repeated(reply); repeated {
					// The options already hold every value this reply assigns.
					resp.Response.Result = result
				} else {
					var mutation BeforeAgentStartResponsePayload
					//portlint:allow hotpathjson runs for before_agent_start only (once per prompt, not per event), and only when the reply is not a repeat of the options
					if err := json.Unmarshal(reply, &mutation); err != nil {
						return nil, fmt.Errorf("decode prompt section response: %w", err)
					}
					// runner.ts:1339 hands every handler the same options object; write the handler's values back into the per-run options the next handler receives.
					if target := extension.BeforeAgentStartOptions(parent); target != nil {
						if target.Sections != nil {
							*target.Sections = mutation.Sections
						}
						extension.SetBeforeAgentStartSelectedTools(parent, mutation.SelectedTools)
						if err := applyPromptOptionEdits(target, mutation.Options); err != nil {
							eventWire.Changed()
							return nil, fmt.Errorf("decode prompt options response: %w", err)
						}
						eventWire.Applied(reply, mutation.Result)
					}
					resp.Response.Result = mutation.Result
				}
			}
			// upstream: runner.ts emitToolCall hands every handler the one event object and the agent loop runs the tool with its input, so a handler's in-place edit of event.input reaches the call and the next handler. An extension process cannot share the object: its reply carries the input it left when that differs from the one it received, even when the handler fails.
			if event == "tool_call" && len(args) > 0 && len(resp.Response.Result) > 0 && strings.TrimSpace(string(resp.Response.Result)) != "null" {
				var reply ToolCallResponsePayload
				if err := json.Unmarshal(resp.Response.Result, &reply); err != nil {
					if hint := standaloneRebuildHint(me.config); hint != "" {
						return nil, fmt.Errorf("decode tool_call response: %w: %s", err, hint)
					}
					return nil, fmt.Errorf("decode tool_call response: %w", err)
				}
				if len(reply.Input) > 0 {
					eventWire.Changed()
					if err := applyToolCallInput(args[0], reply.Input); err != nil {
						return nil, fmt.Errorf("decode tool_call input: %w", err)
					}
				}
				// upstream: a handler that assigns a new object to event.input leaves that object in the one event the next handlers receive, and the tool runs with the args object the event carried (agent-loop.ts prepareToolCall), so the assignment reaches the next handlers only. The dispatch keeps a copy of the event with that input; every later handler receives it, and its own edits and assignments apply to it, as they apply to the object it replaced in Pi.
				if len(reply.EventInput) > 0 {
					detached, err := detachToolCallInput(args[0], reply.EventInput)
					if err != nil {
						return nil, fmt.Errorf("decode tool_call event input: %w", err)
					}
					if detached != nil {
						eventWire.Changed()
						eventWire.Detach(*detached)
					}
				}
				resp.Response.Result = reply.Result
			}
			// upstream: runner.ts emit hands every message_start, message_end and agent_end handler the one event, and emitMessageEnd the one event.message, and agent-session.ts stores those objects, so a handler's in-place edit of a message is what the later handlers, turn_end, agent_end, the saved entry and the next request hold. An extension process cannot share the object: every SDK's reply carries the messages it left, when they differ from the ones it received, even if the handler failed.
			if (event == "message_start" || event == "message_end" || event == "agent_end") && len(args) > 0 && len(resp.Response.Result) > 0 {
				result, err := unwrapEventReply(parent, event, args[0], resp.Response.Result)
				if err != nil {
					return nil, err
				}
				resp.Response.Result = result
			}
			// pig divergence (D541): a message_update handler's in-place edit of the partial's content is not looked for (a snapshot and a compare per delta cost 11 to 24 % per delta); only an assigned member of the event is read.
			// The reply of a message_update, turn_start or agent_start handler is read only when it carries edits of members: another reply of these events is a result nobody reads. An edit from a handler on the delta stream leaves the extension's copy of the stream as the handler saw it, so its next delta is a keyframe.
			if (event == "message_update" || event == "turn_start" || event == "agent_start") && len(args) > 0 && len(resp.Response.Result) > 0 && bytes.Contains(resp.Response.Result, eventEditsMember) {
				result, err := unwrapEventReply(parent, event, args[0], resp.Response.Result)
				if err != nil {
					return nil, err
				}
				if update != nil {
					me.messageUpdates.invalidate()
				}
				resp.Response.Result = result
			}
			// upstream: runner.ts emitToolResult hands every handler the one currentEvent and agent-session.ts _afterToolCall reads the caller's result back, so a handler's in-place edit of content, details or isError is what the next handler sees and, for an edit to the object the caller handed over, what the caller keeps, also when the handler throws. An extension process cannot share the event: its reply names the members it left changed. The Runner holds the chain, so the edits go to the sink the event carries.
			if event == "tool_result" && len(args) > 0 && len(resp.Response.Result) > 0 {
				result, err := unwrapToolResultReply(args[0], resp.Response.Result)
				if err != nil {
					return nil, err
				}
				resp.Response.Result = result
			}
			// pig additive (D19): both actionable boundaries return mutated proposals even when their handler fails.
			if (event == "agent_before_settle" || event == "turn_end") && len(args) > 0 && len(resp.Response.Result) > 0 && strings.TrimSpace(string(resp.Response.Result)) != "null" {
				var boundary struct {
					Entries []extension.SessionBoundaryDraft `json:"_pigBoundaryEntries"`
					Result  json.RawMessage                  `json:"_pigBoundaryResult"`
					// Edits are the messages a turn_end handler edited in place (agent-session.ts _dispatchTurnEndBoundary hands the turn's message objects to every handler), by position in [assistant message, ...tool results]. A malformed member is a refused reply, as in any other event's reply.
					Edits []EventEdit `json:"_pigEventEdits"`
				}
				if err := json.Unmarshal(resp.Response.Result, &boundary); err != nil {
					return nil, fmt.Errorf("decode boundary response: %w", err)
				}
				if event == "turn_end" {
					if len(boundary.Edits) > 0 {
						if err := decodeBoundaryEditsStrictly(resp.Response.Result); err != nil {
							return nil, fmt.Errorf("decode boundary response: %w", err)
						}
					}
					if err := applyEventEdits(parent, args[0], boundary.Edits); err != nil {
						return nil, fmt.Errorf("apply turn_end response: %w", err)
					}
				}
				switch target := args[0].(type) {
				case *extension.AgentBeforeSettleEvent:
					target.Entries = boundary.Entries
				case extension.TurnEndEvent:
					if target.BoundaryState != nil {
						target.Entries = boundary.Entries
					}
				}
				resp.Response.Result = boundary.Result
			}
			if resp.Response.Error != nil {
				// upstream: runner.ts emitBeforeProviderRequest and emitBeforeProviderHeaders hand every handler the one payload or headers object and catch a handler's error with the object as the handler left it, so an in-place edit that precedes the throw stays in the request; runner.ts emitContext hands a context handler a filtered copy of the list over the one set of message objects, so an edit to a message stays after a throw. The extension's reply carries the object, or the messages, it left beside its error.
				if (event == "before_provider_request" || event == "before_provider_headers" || event == "context") && len(resp.Response.Result) > 0 && strings.TrimSpace(string(resp.Response.Result)) != "null" {
					//portlint:allow hotpathalloc the reply frame returns to the connection when this handler returns (releaseResponse) and the result outlives it; one copy of the object or messages a failed handler left, once per provider request or context emit
					return slices.Clone(resp.Response.Result), resp.Response.Error.ToError()
				}
				return nil, me.answerError(resp.Response.Error)
			}
			// A user_bash reply that names a BashOperations object the extension holds becomes the object Pi's runner holds.
			if event == "user_bash" && len(resp.Response.Result) > 0 {
				//portlint:allow hotpathalloc the reply frame returns to the connection when this handler returns (releaseResponse) and the result outlives it; one copy per user_bash operation, not per streamed event
				if typed, ok := userBashOperationsResult(conn, bytes.Clone(resp.Response.Result)); ok {
					return typed, nil
				}
			}
			// A handler that returns undefined (Node), None (Python) or no
			// value sends JSON null. Upstream treats undefined as "no result",
			// so null never reaches the Runner as a result value.
			if result := resp.Response.Result; len(result) > 0 && strings.TrimSpace(string(result)) != "null" {
				// Return raw JSON for the Runner to interpret.
				//portlint:allow hotpathalloc the reply frame returns to the connection when this handler returns (releaseResponse) and the result outlives it; one copy of a non-null handler result
				return slices.Clone(result), nil
			}
		}

		return nil, nil
	}
}

// incomingLoop is the Host's record of one running read loop. ended closes once its goroutine has done everything it does for the connection, the crash report, the restart and the exit included. shut is set once Shutdown has closed the connection; loopsMu guards it.
type incomingLoop struct {
	ended chan struct{}
	shut  bool
}

// goHandleIncoming starts handleIncoming for conn on its own goroutine and registers the loop with the Host before it runs, so Shutdown closes the connection and waits for the loop whether or not an extension holds the connection as its current one (closeIncomingLoops, awaitIncomingLoops).
func (h *Host) goHandleIncoming(me *managedExt, conn *Conn) {
	ended := make(chan struct{})
	h.loopsMu.Lock()
	if h.loops == nil {
		h.loops = make(map[*Conn]incomingLoop)
	}
	h.loops[conn] = incomingLoop{ended: ended}
	h.loopsMu.Unlock()
	//portlint:allow golifetime the loop ends with its connection, which Shutdown closes (closeIncomingLoops) and whose loop it waits for (awaitIncomingLoops)
	go func() { //portlint:allow asyncorder the loop is registered before it runs, and Shutdown joins it through the registry
		// The goroutine's last acts, in this order: the loop leaves the registry, then its end is announced.
		defer close(ended)
		defer h.forgetIncomingLoop(conn)
		h.handleIncoming(me, conn)
	}()
}

// forgetIncomingLoop removes the loop of conn from the registry.
func (h *Host) forgetIncomingLoop(conn *Conn) {
	h.loopsMu.Lock()
	delete(h.loops, conn)
	h.loopsMu.Unlock()
}

// closeIncomingLoops closes the connection of every read loop the Host runs and marks each loop as closed by Shutdown, which awaitIncomingLoops then waits for. A loop registered after this call is not one of them. Close returns at once for a connection that is closing already.
func (h *Host) closeIncomingLoops(reason string) {
	for {
		conn := h.takeLoopToClose()
		if conn == nil {
			return
		}
		// Outside loopsMu: a loop's last acts take it.
		_ = conn.Close(reason)
	}
}

// takeLoopToClose marks one read loop that Shutdown has not closed yet as closed and returns its connection; it returns nil when there is none.
func (h *Host) takeLoopToClose() *Conn {
	h.loopsMu.Lock()
	defer h.loopsMu.Unlock()
	for conn, loop := range h.loops {
		if !loop.shut {
			loop.shut = true
			h.loops[conn] = loop
			return conn
		}
	}
	return nil
}

// closedLoop returns the end signal of one read loop that Shutdown closed and that still runs, and how many such loops run. The signal is nil when none does.
func (h *Host) closedLoop() (ended chan struct{}, running int) {
	h.loopsMu.Lock()
	defer h.loopsMu.Unlock()
	for _, loop := range h.loops {
		if loop.shut {
			ended = loop.ended
			running++
		}
	}
	return ended, running
}

// awaitIncomingLoops waits until every read loop that closeIncomingLoops closed has ended, for at most the bound of a process's stop, and says on stderr when the bound ended the wait with loops still running.
func (h *Host) awaitIncomingLoops() {
	ended, running := h.closedLoop()
	if ended == nil {
		return
	}
	bound := h.processWaitDelay()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	for ended != nil {
		select { //portlint:allow golifetime the wait is bounded by the timer, and each loop it waits for ends with its closed connection
		case <-ended:
		case <-timer.C:
			fmt.Fprintf(os.Stderr, "pig: %d extension connection loop(s) did not end within %s\n", running, bound)
			return
		}
		ended, running = h.closedLoop()
	}
}

// handleIncoming processes extension→host messages (calls, widget pushes) from conn, one connection of me.
// When the connection closes (extension crashed/exited), this goroutine
// invokes the crash supervisor and optionally restarts.
func (h *Host) handleIncoming(me *managedExt, conn *Conn) {
	// Capture this generation before an automatic restart replaces the managed extension's process fields.
	log, exited := me.stderrLog, me.exited()
	// The log goes when the process has ended and this loop has reported what it has to. A reload keeps the process of an unchanged
	// extension and runs its factory again over a new connection, so this loop can end long before the process does: it leaves the
	// removal to the goroutine that reaps the process and does not wait for it.
	if exited != nil {
		log.hold()
	}
	defer func() {
		if exited == nil {
			log.remove()
			return
		}
		log.letGo()
	}()
	lanes := newCallLanes()
	if !me.hostsNodeRuntime() {
		// A request's handler in a Go, Rust or Python extension may await a call the host holds for the loop's turn; it runs before the request does (Turns.Release).
		release := func() { h.timerTurns.Load().Release(conn) }
		conn.onRequestStart.Store(&release)
		// The runtime reports no event loop: a command it has not answered is what holds a quit (Conn.holdsLoop), so the quit is evaluated again when a request of it ends. The request's goroutine may be one the owner's exit waits for, so the evaluation runs apart from it.
		ended := func() {
			if h.loopDrainPending.Load() {
				h.goDrainTask(h.evaluateLoopDrain)
			}
		}
		conn.onRequestEnd.Store(&ended)
	}
	for env := range conn.Incoming() {
		if env.barrier != nil {
			env.barrier.release()
			continue
		}
		// A frame the read loop held behind a report (a response, a quiesce): it is acted on after the report ahead of it was applied.
		if conn.applyHeld(env) {
			continue
		}
		if env.Type == MsgNotify && env.Notify != nil && env.Notify.Method == NotifyReportError {
			h.applyReportError(me, conn, env.Notify.Args)
			continue
		}
		if !h.acceptsNodeGeneration(me) {
			// A generation a reload replaces still runs its command, and until the commit every handler that was in flight when the reload began; runCall answers each of its calls with Pi's stale error instead of leaving the handler that waits for the call blocked.
			if env.Type == MsgCall && env.Call != nil && (me.replaced.Load() || h.supersedes(me)) {
				h.queueCallDone(me, conn, lanes, env.ID, env.Call, env.ackCounted, env.afterAck, env.afterAckCancel, nil)
				continue
			}
			if env.Type == MsgRequestState && env.RequestState != nil {
				conn.settleSuspension(env.RequestState.RequestID)
			}
			if env.Type == MsgNotify && env.Notify != nil && isRuntimeDrainNotify(env.Notify.Method) {
				if h.runtimeCommandsDrained(conn, lanes, env) {
					h.evaluateLoopDrain()
					continue
				}
				// The report of a generation the host no longer accepts still orders that connection's earlier frames. Its calls apply before it counts, as on the accepted path.
				lanes.barrier()
				if h.noteRuntimeDrain(me, conn, env.Notify.Method, false) {
					h.applyRuntimeDrain(me, env.Notify.Method)
				}
			}
			if env.Type == MsgCall {
				conn.dropReservedHostCall(env.ID)
				if env.Call != nil && env.ackCounted {
					// The read loop counted it for its request's acknowledgment hold (holdAckForCall); the host runs none of it.
					conn.hostCallApplied(env.Call.ParentRequestID, false)
				}
			}
			continue
		}
		switch env.Type {
		case MsgRequestState:
			// pig additive (D19): Pi applies a command's calls, such as writing a dialog request, before the process can exit, so the command counts as suspended only after the calls received before its report applied their synchronous parts. The wait runs off the read loop because those calls can need later frames.
			if env.RequestState != nil {
				state := *env.RequestState
				// A report that ends a tool's start window waits for the calls the extension sent before it, not for the call its handler sends after it: the calls
				// are marked now, in the order the frames were read.
				applied := lanes.barrier
				if state.State != "suspended" {
					applied = lanes.barrierMark()
				}
				go func() {
					applied()
					conn.deliverRequestState(state)
					if state.State == "suspended" {
						conn.settleSuspension(state.RequestID)
					} else {
						// The handler of a tool_call request awaited something that is not a host call: Pi's next call starts (conn.endsStartWindow).
						conn.endRequestWindowByReport(state.RequestID)
					}
				}()
			}

		case MsgCall:
			if env.Call == nil {
				continue
			}
			call := env.Call
			if h.uiBridge != nil {
				h.uiBridge.reserveAutocompleteCall(conn, call)
			}
			if h.uiBridge != nil && call.Method == CallUICustom {
				h.uiBridge.reserveCustomOverlay(me.config.Name, conn, call.Args)
			}
			// Calls apply in arrival order per lane off the read loop, so the
			// host keeps receiving notifications, widget pushes, and nested
			// calls the same extension sends while an earlier call runs.
			if call.Timer {
				if turns := h.timerTurns.Load(); turns != nil {
					// A Go, Rust or Python extension marks every call made through a context whose request returned, whoever makes it. A request of the connection that is still in flight may be awaiting this very call (a handler that keeps an earlier request's context), and the loop turn the hold waits for waits for that handler, so such a call runs on arrival: while a handler is pending, Pi's loop is turning. Only a Node runtime knows a callback from a handler's own call (timer-origin.mjs).
					native := !me.hostsNodeRuntime()
					if holdsForLoopTurn(call.Method) && (!native || !conn.requestsInFlight()) {
						switch {
						case call.Tick:
							turns.Tick(call.OriginToolCallID, func(done func()) {
								h.queueCallDone(me, conn, lanes, env.ID, call, env.ackCounted, env.afterAck, env.afterAckCancel, done)
							})
						case native:
							turns.MacrotaskDoneFor(conn, func(done func()) {
								h.queueCallDone(me, conn, lanes, env.ID, call, env.ackCounted, env.afterAck, env.afterAckCancel, done)
							})
						default:
							turns.MacrotaskDone(func(done func()) {
								h.queueCallDone(me, conn, lanes, env.ID, call, env.ackCounted, env.afterAck, env.afterAckCancel, done)
							})
						}
						continue
					}
					// The caller waits for the answer, so the call cannot wait; it runs behind the calls held before it.
					turns.Turn()
				}
			}
			h.queueCallDone(me, conn, lanes, env.ID, call, env.ackCounted, env.afterAck, env.afterAckCancel, nil)

		case MsgWidgetPush:
			if env.WidgetPush == nil {
				continue
			}
			pending := h.slotCalls.register("widgets", func() {
				select {
				case <-conn.Done():
					return
				default:
				}
				if !h.acceptsNodeGeneration(me) || h.uiBridge == nil {
					return
				}
				defer func() {
					if r := recover(); r != nil {
						fmt.Fprintf(os.Stderr, "panic in HandleWidgetPush for %s: %v\n", me.config.Name, r)
					}
				}()
				h.uiBridge.HandleWidgetPush(me.config.Name, conn, env.WidgetPush)
			})
			// A separate lane lets width-handler pushes run while a host call waits.
			lanes.push(MsgWidgetPush, func() { h.runSlotCall("widgets", pending) })

		case MsgNotify:
			// Node→Go fire-and-forget notification. Used by the TS
			// shim runtime to push render frames or close events to
			// host-side overlay surfaces (e.g. ui.custom). Errors
			// are intentionally swallowed because the producer does
			// not expect a response.
			if env.Notify == nil {
				continue
			}
			// pig additive (D19): a subprocess event-loop drain is a process-exit observation, not a completed handler.
			if isRuntimeDrainNotify(env.Notify.Method) {
				if h.runtimeCommandsDrained(conn, lanes, env) {
					// The process holds nothing any more: a quit that waited for it is evaluated again.
					h.evaluateLoopDrain()
					continue
				}
				// The runtime sent its earlier calls first. Their synchronous parts, such as writing a dialog request, happen before the owner exits.
				lanes.barrier()
				if h.noteRuntimeDrain(me, conn, env.Notify.Method, true) {
					h.applyRuntimeDrain(me, env.Notify.Method)
				}
				continue
			}
			if env.Notify.Method == NotifyHandlerYielded {
				h.endSyncRunHoldOf(conn, env.Notify.Args)
				// A send the runtime did not wait for may still be queued: the reports of its run are made once the calls queued before the report have run.
				var payload HandlerYieldedPayload
				if json.Unmarshal(env.Notify.Args, &payload) == nil && payload.Token != "" {
					applied := lanes.barrierMark()
					h.goDrainTask(func() {
						applied()
						h.syncReports.endToken(conn, payload.Token)
					})
				}
				continue
			}
			if env.Notify.Method == NotifyEventLoopTurned {
				// pig additive (D19): a turn counts once the calls the runtime sent before it applied their synchronous parts, as for a request_state report. The wait runs off the read loop because those calls can need later frames.
				args := env.Notify.Args
				h.goDrainTask(func() {
					lanes.barrier()
					conn.settleEventLoopTurn(args)
				})
				continue
			}
			if env.Notify.Method == notifyOAuthSignalRelease {
				conn.handleOAuthSignalRelease(env.Notify.Args)
				continue
			}
			if h.uiBridge != nil && env.Notify.Method == "ui.autocomplete.release" {
				h.uiBridge.releaseAutocompleteReference(conn, env.Notify.Args)
				continue
			}
			if env.Notify.Method == NotifyToolRenderers {
				me.setToolRendererCount(env.Notify.Args)
				continue
			}
			if env.Notify.Method == NotifyToolRenderInvalidate {
				var card ToolRenderCardPayload
				if json.Unmarshal(env.Notify.Args, &card) == nil {
					me.toolRenders.invalidate(conn, card.Card)
				}
				continue
			}
			if h.uiBridge == nil {
				continue
			}
			h.uiBridge.HandleNotifyFrom(me.config.Name, conn, env.Notify)
		}
	}

	// pig additive (D214): the extension no longer draws anything, so it owns no thinking runs. Its earlier calls apply first, or a late
	// ownThinkingRuns(true) would restore what the exit withdrew; once Shutdown has joined this loop and waits for the drain tasks no call is left to apply.
	if !h.goDrainTask(func() {
		lanes.barrier()
		h.dropOwnedThinkingRuns(me, conn)
	}) {
		h.dropOwnedThinkingRuns(me, conn)
	}

	// A process that ended holds nothing: a quit that waited for it is evaluated again.
	if h.loopDrainPending.Load() {
		h.goDrainTask(h.evaluateLoopDrain)
	}
	if completed := h.noteRuntimeConnClosed(me, conn); len(completed) > 0 {
		// The connection's earlier calls apply before the drain acts, as on the report path; a call's handler can wait, so this does not delay the close handling below. The connection owns the wait: its close cancels the host calls it applies, and Shutdown joins the task.
		h.goDrainTask(func() {
			lanes.barrier()
			for _, method := range completed {
				h.applyRuntimeDrain(me, method)
			}
		})
	}

	// Connection closed: extension exited.
	if h.deathGate != nil {
		defer h.deathGate(deathSeenByConnection, me.config.Name)()
	}
	// Only record a crash if this wasn't a graceful shutdown (of this
	// extension or the whole host).
	if me.shuttingDown.Load() || h.shuttingDown.Load() {
		return // Graceful exit: don't record crash.
	}

	// If the context the extension was started under is cancelled, the owner
	// (app shutdown, /reload, or a test tearing down) initiated the exit. That
	// is intentional teardown, not a crash, so do not record or restart.
	if me.ownerEnded() {
		return
	}
	if me.packedProcess != nil && me.packedProcess.stopping.Load() {
		return
	}
	// The host did not close this connection. A killed process still takes control lines until it is reaped, so neither its exit channel nor a claim's probe can tell that it is gone: withdraw it from retention claims now, whether it is a packed cell or an isolated Node factory process.
	me.withdrawProcessFromRetention()

	if unresponsive, ok := errors.AsType[*ExtensionUnresponsiveError](conn.failureError()); ok {
		if unresponsive.ReloadDeadline > 0 {
			// The running reload ended this connection, replaces the generation and reports it (supersedeGenerations, ReloadReport.Unacknowledged): the host records no crash, schedules no restart and detaches no packed member, so no extension of the process is reported as crashed or disabled. An isolated process stops here; a process that several generations share ends when the reload's commit retires them.
			if me.packedCellKey == "" {
				me.cancelStart()
				me.killProcess()
			}
			return
		}
		h.handleUnresponsiveExtension(me, unresponsive)
		return
	}

	// Distinguish a crash from a clean, intentional exit. Only a non-zero or
	// signal exit is a crash worth restarting. Both outcomes are reported: the
	// extension's tools and commands stay registered and would otherwise fail
	// with "connection closed" and no explanation.
	if me.exited() != nil {
		h.awaitClosedProcess(me)
		if me.exitErr() == nil {
			if h.uiBridge != nil {
				h.uiBridge.ClearExtensionConn(me.config.Name, conn)
			}
			if report := h.crashHandler(); report != nil {
				report(me.config.Name, 0, true, "the extension process exited with status 0; its tools and commands are unavailable until /reload")
			}
			return
		}
	}

	if me.packedCellKey != "" {
		if me.packedProcess != nil {
			// A shared process that ends is its watcher's to report (watchPackedProcess), once for each member and in load order: it restarts the members of a
			// Node cell, blames the one member a native trace names and restarts the others, or stops the whole cell. The end reaches the host twice, as this
			// closed connection and as the reaped process, in either order. Detaching the member here first would report one end twice for it, and tell a member
			// that is about to restart to run /reload; so this loop waits for the process, and reports nothing when it ended.
			if h.sharedProcessEnded(me.packedProcess) {
				return
			}
			// The process outlived the heartbeat deadline: this member's connection closed alone. The member is not restarted automatically, so the notice
			// names the recovery. It does not say that the process is alive, which the deadline does not prove.
			h.disablePackedMember(me, "packed member connection closed; /reload restarts it")
			return
		}
		h.quarantinePackedCell(me.packedCellKey, fmt.Sprintf("extension %s connection closed", me.config.Name))
		return
	}

	if me.supervisor != nil && !me.supervisor.IsDisabled() {
		// If the host had just sent a frame too large for a binary built
		// against an older SDK, attribute the disconnect to frame-cap skew
		// instead of reporting a bare crash.
		size, recent := conn.RecentOversizedFrame()
		hint := frameSkewHint(me.config, size, recent)
		delay, err := me.supervisor.RecordCrash()
		if err != nil {
			// Circuit breaker tripped.
			if h.uiBridge != nil {
				h.uiBridge.ClearExtensionConn(me.config.Name, conn)
			}
			if report := h.crashHandler(); report != nil {
				reason := me.supervisor.DisableReason()
				if hint != "" {
					reason += "; " + hint
				}
				report(me.config.Name, 0, true, withStderrLog(reason, me.retainStderrLog()))
			}
			return
		}
		if report := h.crashHandler(); report != nil {
			report(me.config.Name, delay, false, withStderrLog(hint, me.retainStderrLog()))
		}
		// Relaunch after the supervisor's backoff. The "restart in %s" notice
		// above is only truthful because of this call.
		h.scheduleRestart(me, delay)
	}
}

// awaitClosedProcess waits for the process behind a closed connection to exit.
// A process that closed its socket can no longer serve, so one that has not
// exited within the heartbeat deadline is stopped and its exit is a crash.
func (h *Host) awaitClosedProcess(me *managedExt) {
	exited := me.exited()
	select {
	case <-exited:
		return
	default:
	}
	// pig divergence (D56): the heartbeat deadline also bounds how long a
	// process may outlive its closed connection.
	timer := time.NewTimer(defaultHeartbeatTimeout)
	defer timer.Stop()
	select {
	case <-exited:
	case <-timer.C:
		if proc, _ := me.processHandle(); proc != nil {
			_ = proc.Kill()
		}
		<-exited
	}
}

// deathGateFunc lets a test order the two ways the end of a packed process reaches the host, which a loaded machine orders either way: each member's connection
// loop sees its connection close (deathSeenByConnection, with the member's name) and the process's watcher sees the process reaped (deathSeenByWatcher, with the
// cell's key). Each calls the gate before it acts on what it saw, and calls the function the gate returned once it has acted. An isolated extension's process is
// seen by its connection loop alone.
type deathGateFunc func(seenBy deathObserver, name string) (acted func())

type deathObserver string

const (
	deathSeenByConnection deathObserver = "connection"
	deathSeenByWatcher    deathObserver = "watcher"
)

// sharedProcessEnded reports whether the process a packed member shares, a native cell's or a Node cell's, ended within the heartbeat deadline that bounds how
// long a process may outlive a closed connection (D56), after one of its members' connections closed. It never stops the process, which serves the other
// members: one that is still running after the deadline closed this member's connection alone. A state without a process has nothing to wait for.
func (h *Host) sharedProcessEnded(p *packedProcessState) bool {
	if p.spawner().cmd == nil {
		return false
	}
	exited := p.startWait()
	select {
	case <-exited:
		return true
	default:
	}
	timer := time.NewTimer(defaultHeartbeatTimeout)
	defer timer.Stop()
	select {
	case <-exited:
		return true
	case <-timer.C:
		return false
	}
}

func (h *Host) disablePackedMember(me *managedExt, reason string) {
	h.mu.Lock()
	conn := me.connection()
	released := h.forgetNativeProvidersLocked(conn)
	if h.exts[me.config.Name] != me || (me.packedProcess != nil && me.packedProcess.stopping.Load()) {
		h.mu.Unlock()
		h.releaseProviderCallbacks(released)
		return
	}
	// Reserve the diagnostic before detaching the member so process cleanup cannot remove its log first.
	logPath := ""
	if h.crashHandler() != nil {
		logPath = me.retainStderrLog()
	}
	delete(h.exts, me.config.Name)
	h.mu.Unlock()
	h.releaseProviderCallbacks(released)
	me.releaseLivenessOwner()
	if me.sockPath != "" {
		_ = os.Remove(me.sockPath)
	}
	if h.uiBridge != nil {
		h.uiBridge.ClearExtensionConn(me.config.Name, conn)
	}
	for _, name := range me.providerNames {
		h.dropProviderConfigRef(name)
		if h.providerRuntime != nil {
			h.providerRuntime.UnregisterProvider(name)
		}
		if h.uiBridge != nil {
			h.uiBridge.ForgetProviderRegistration(name)
		}
	}
	h.unregisterOAuthProviders(me, nil)
	if h.providerRuntime != nil {
		h.releaseExtensionAPI(me, nil)
	}
	if report := h.crashHandler(); report != nil {
		report(me.config.Name, 0, true, withStderrLog(reason, logPath))
	}
}

func (h *Host) handleUnresponsiveExtension(me *managedExt, failure *ExtensionUnresponsiveError) {
	reason := failure.Error()
	if me.packedCellKey != "" {
		h.disablePackedMember(me, reason)
		return
	}
	me.cancelStart()
	me.killProcess()
	if me.supervisor == nil || me.supervisor.IsDisabled() {
		return
	}
	delay, err := me.supervisor.RecordCrash()
	if err != nil {
		if report := h.crashHandler(); report != nil {
			report(me.config.Name, 0, true, withStderrLog(me.supervisor.DisableReason()+"; "+reason, me.retainStderrLog()))
		}
		return
	}
	if report := h.crashHandler(); report != nil {
		report(me.config.Name, delay, false, withStderrLog(reason, me.retainStderrLog()))
	}
	h.scheduleRestart(me, delay)
}

// scheduleRestart relaunches a crashed extension after the supervisor's backoff
// delay. Every tool/command/event handler resolves the current connection at call time, so
// restarting in place (same managedExt, fresh connection) restores the
// extension's capabilities without re-registering anything with the agent.
// Packed cells are excluded upstream of this call: they are quarantined.
//
// The wait is a task Shutdown joins: Shutdown cancels the recovery context first, which ends the wait, so no backoff
// goroutine outlives the Host. A restart scheduled once Shutdown waits does not run.
func (h *Host) scheduleRestart(me *managedExt, delay time.Duration) {
	h.goDrainTask(func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			h.attemptRestart(me)
		case <-h.recoveryContext.Done():
		}
	})
}

func (h *Host) attemptRestart(me *managedExt) {
	// A restart starts a process and admits this slot's generation to it, as Load and Reload do. Serialized with them, a /reload never claims or replaces a process whose restart is still registering: the replaced generation's failed start would kill the process the successor runs in.
	h.transitionMu.Lock()
	defer h.transitionMu.Unlock()
	if h.shuttingDown.Load() || me.shuttingDown.Load() {
		return
	}
	// Bail if a /reload or Load already replaced this instance in the slot.
	h.mu.Lock()
	current := h.exts[me.config.Name]
	h.mu.Unlock()
	if current != me {
		return
	}
	// The dead process is gone: give back the reference me holds so reap ends its state.
	me.releaseShare()
	me.reap()

	// Release the dead process's context before spawning a fresh one so the
	// old cancel func and its watcher goroutine don't leak.
	me.releaseStart()

	// Shutdown waits for transitionMu after it cancels the recovery context, so a start waiting on a process that never connects ends; the restarted process runs under the same context and ends with the Host.
	if _, err := h.startExt(h.recoveryContext, me, true); err != nil {
		// The relaunch itself failed: the fresh handleIncoming never started,
		// so nothing else will retry unless we drive it here. Count it against
		// the same circuit breaker and back off or give up.
		if me.supervisor == nil {
			return
		}
		nextDelay, breakerErr := me.supervisor.RecordCrash()
		if breakerErr != nil {
			if h.uiBridge != nil {
				h.uiBridge.ClearExtensionConn(me.config.Name, me.connection())
			}
			if report := h.crashHandler(); report != nil {
				report(me.config.Name, 0, true, withStderrLog(me.supervisor.DisableReason(), me.retainStderrLog()))
			}
			return
		}
		if report := h.crashHandler(); report != nil {
			report(me.config.Name, nextDelay, false, "restart failed: "+err.Error())
		}
		h.scheduleRestart(me, nextDelay)
		return
	}
	// Success: startExt restarted handleIncoming and called RecordSuccess, so a
	// subsequent crash is detected and handled again.
}

// resolveSocketDir returns the platform-appropriate socket directory. Windows
// uses its per-user temporary directory without a Unix uid. Unix prefers
// $XDG_RUNTIME_DIR/pig and otherwise uses $TMPDIR/pig-<uid>.
func resolveSocketDir() string {
	return resolveSocketDirForGOOS(
		runtime.GOOS,
		os.Getenv("XDG_RUNTIME_DIR"),
		os.Getenv("TMPDIR"),
		os.TempDir(),
		currentUserID(),
	)
}

// extensionOutput is where an extension process writes, whatever its runtime.
// Pi runs its extensions in its own process, so their console output reaches
// Pi's terminal: stdout in interactive mode, and stderr otherwise, where Pi has
// taken stdout over for its own output (main.ts takeOverStdout; print, json
// and rpc). Pi writes interactive-mode stderr to the same terminal as the UI
// and does not intercept it, so neither does PiG. Stderr also goes to the
// extension's log, which load and crash diagnostics read.
//
// Both are writers rather than PiG's own files, so the process gets pipes
// the host copies from: Node makes its stdio pipes non-blocking, which on a
// descriptor shared with PiG would turn PiG's own writes into EAGAIN errors,
// and the host's copy is where the log's head and tail bounds apply.
func (h *Host) extensionOutput(log io.Writer) (stdout, stderr io.Writer) {
	terminal := os.Stderr
	if h.mode == "tui" {
		terminal = os.Stdout
	}
	stdout = extensionConsole{terminal: terminal}
	stderr = extensionConsole{terminal: os.Stderr}
	if log != nil {
		stderr = extensionConsole{terminal: os.Stderr, log: log}
	}
	if h.mode != "tui" {
		// os/exec gives equal writers one shared pipe, preserving Pi's stdout-to-stderr console ordering.
		stdout = stderr
	}
	return stdout, stderr
}

// extensionConsole copies an extension's output to PiG's terminal and, for
// stderr, its log. A failed write drops that copy and keeps the pipe
// draining, so an unwritable terminal never blocks or kills the extension.
type extensionConsole struct {
	terminal io.Writer
	log      io.Writer
}

func (c extensionConsole) Write(p []byte) (int, error) {
	if c.log != nil {
		_, _ = c.log.Write(p)
	}
	_, _ = c.terminal.Write(p)
	return len(p), nil
}

// buildExtCommand constructs the exec.Cmd for launching an extension process.
// Python extensions are launched via an explicit interpreter rather than
// relying on the shebang line. When uv is available, "uv run" provides
// faster startup and deterministic Python resolution; otherwise Pig uses the
// interpreter toolchain.PythonExecutable resolves: python or python3 on Windows,
// preferring either over the Microsoft Store alias shim, and python3 on Unix.
// Go and Rust extensions are
// compiled binaries and run directly.
func buildExtCommand(ctx context.Context, binPath, runtimeLanguage string) *exec.Cmd {
	return buildExtCommandSelected(ctx, binPath, runtimeLanguage, runtime.GOOS, exec.LookPath, nodeSelection)
}

func buildExtCommandForGOOS(
	ctx context.Context,
	binPath, runtimeLanguage, goos string,
	lookPath func(string) (string, error),
) *exec.Cmd {
	return buildExtCommandSelected(ctx, binPath, runtimeLanguage, goos, lookPath, nodeSelection)
}

// buildExtCommandSelected is buildExtCommandForGOOS for a Node launcher that runs on the selected TypeScript runtime.
func buildExtCommandSelected(
	ctx context.Context,
	binPath, runtimeLanguage, goos string,
	lookPath func(string) (string, error),
	sel tsruntime.Selection,
) *exec.Cmd {
	if runtimeLanguage == "python" || strings.HasSuffix(strings.ToLower(binPath), ".py") {
		if uvPath, err := lookPath("uv"); err == nil {
			return linkerexec.CommandContext(ctx, uvPath, "run", binPath)
		}
		return linkerexec.CommandContext(ctx, toolchain.PythonExecutable(goos, lookPath), binPath)
	}
	if cmd, ok := nodeLauncherCommand(ctx, binPath, sel); ok {
		return cmd
	}
	// Windows cannot execute a script, so a Node script standalone runs through
	// node there; elsewhere its shebang selects the interpreter.
	if runtimeLanguage == "node" && goos == "windows" {
		node, err := lookPath("node")
		if err != nil {
			node = "node"
		}
		return linkerexec.CommandContext(ctx, node, binPath)
	}
	return linkerexec.CommandContext(ctx, binPath)
}

// stoppedByOwner reports whether the host stopped this extension: a graceful
// shutdown of it or of the host, its owner's context ending, or its packed
// process being stopped.
func (me *managedExt) stoppedByOwner() bool {
	return me.shuttingDown.Load() ||
		(me.host != nil && me.host.shuttingDown.Load()) ||
		me.ownerEnded() ||
		(me.packedProcess != nil && me.packedProcess.stopping.Load())
}

// dispatchError marks a failed handler call as cut short by the host when
// the host stopped the extension, so runners do not report it as the
// handler's failure (extension.ErrHandlerStopped).
func (me *managedExt) dispatchError(err error) error {
	if err != nil && me.stoppedByOwner() {
		return fmt.Errorf("%w: %w", extension.ErrHandlerStopped, err)
	}
	return err
}

// answerError is the error an extension's error answer stands for. An answer the connection made up because the host closed it while the request was pending (ErrorInfo.closedByHost) is no failure of the handler: for a call whose transport failure dispatchError already classifies, it is marked as cut short by the host when the host stopped the extension, as that transport failure is, so the runner does not report it. The extension's own error answer, whatever its text, is returned as it is.
func (me *managedExt) answerError(info *ErrorInfo) error {
	err := info.ToError()
	if info.closedByHost {
		return me.dispatchError(err)
	}
	return err
}

// processHandle returns the extension's process and process tree as of now.
func (me *managedExt) processHandle() (*os.Process, *processTree) {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	return me.proc, me.processTree
}

// exited returns the channel the process reaper closes, or nil when the extension has no process.
func (me *managedExt) exited() <-chan struct{} {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	return me.exitedCh
}

func (me *managedExt) setProcessHandle(proc *os.Process, tree *processTree, cmd *exec.Cmd, exited <-chan struct{}) {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	me.proc, me.processTree, me.cmd, me.exitedCh = proc, tree, cmd, exited
}

// clearProcess forgets the process handle and the link to the process me ran in, in one critical section, so a reader never pairs the handle of the process that ended with the link its successor makes.
func (me *managedExt) clearProcess() {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	me.proc, me.processTree, me.cmd, me.exitedCh = nil, nil, nil, nil
	me.share, me.procOwner = nil, nil
}

// joinProcess records that me runs in the process share of origin, the extension that spawned it, with that process's handle, in one critical section.
func (me *managedExt) joinProcess(share *processShare, origin *managedExt, proc *os.Process, tree *processTree, cmd *exec.Cmd, exited <-chan struct{}) {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	me.proc, me.processTree, me.cmd, me.exitedCh = proc, tree, cmd, exited
	me.share, me.procOwner = share, origin
}

// setProcessShare records the share of the process me spawned.
func (me *managedExt) setProcessShare(share *processShare) {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	me.share = share
}

// processShare returns the share of the process me runs in, or nil when it runs alone.
func (me *managedExt) processShare() *processShare {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	return me.share
}

// processOwner returns the extension that spawned the process me runs in, or nil when me spawned it or runs alone.
func (me *managedExt) processOwner() *managedExt {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	return me.procOwner
}

// processLink returns the share and the spawner as one pair, for a reader that needs both.
func (me *managedExt) processLink() (share *processShare, owner *managedExt) {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	return me.share, me.procOwner
}

// setNodeRuntime records whether the isolated extension's process is the Node runtime.
func (me *managedExt) setNodeRuntime(node bool) {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	me.nodeRuntime = node
}

// setNodeRealm records that me's Node process is one xref realm.
func (me *managedExt) setNodeRealm() {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	me.nodeRealm = true
}

// inNodeRealm reports whether me's process is a Node realm.
func (me *managedExt) inNodeRealm() bool {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	return me.nodeRealm
}

// setStartContext records the contexts a start gives the process: cancel ends the one it runs under, and owner is the context whose end means the host stopped the extension, so the process's exit is not a crash. The pair changes in one critical section, so a reader never pairs the new cancel with the old owner.
func (me *managedExt) setStartContext(cancel context.CancelFunc, owner context.Context) {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	me.cancel, me.parentCtx = cancel, owner
}

// ownerContext returns the context the extension was started under, or nil when it has none.
func (me *managedExt) ownerContext() context.Context {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	return me.parentCtx
}

// ownerEnded reports whether the context the extension was started under has ended: its owner stopped it. The context is read under procMu and asked after it is released.
func (me *managedExt) ownerEnded() bool {
	owner := me.ownerContext()
	return owner != nil && owner.Err() != nil
}

// cancelStart ends the context the process runs under. The function is read under procMu and called after it is released.
func (me *managedExt) cancelStart() {
	me.procMu.Lock()
	cancel := me.cancel
	me.procMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// releaseStart ends the context the process runs under and forgets it, so a restart's start finds none left to leak.
func (me *managedExt) releaseStart() {
	me.procMu.Lock()
	cancel := me.cancel
	me.cancel = nil
	me.procMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// killProcess kills the process tree, or the process when it has no tree.
func (me *managedExt) killProcess() {
	proc, tree := me.processHandle()
	if tree != nil {
		_ = tree.Kill()
	} else if proc != nil {
		_ = proc.Kill()
	}
}

// setProcess records the process of a packed member, whose tree, command and exit channel belong to the packed process state.
func (me *managedExt) setProcess(proc *os.Process) {
	me.procMu.Lock()
	defer me.procMu.Unlock()
	me.proc = proc
}
