package workers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/chord"
	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/host"
	"github.com/MichaelKinsy/PiG/chord/next/state"
	"github.com/MichaelKinsy/PiG/chord/next/store"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

// Ports packages/chord/src/node/workers/workers.ts. The workers component (slice 10 §3, §4; decision "Slice 10's
// points"): a worker process per address of one host kind, started on demand by the route it owns, stopped when idle,
// never restarted by itself (R2): a crash, a `fatal` or a failed start leaves the address failed until `Retry` or a
// rollout. A running worker's lost link is a stop its holders start a new worker after, once a minute (decision "A lost
// worker link is recovered from"). Per address, a child's events are recorded on that child as they happen;
// starts and stops run one after another.
//
// Forced Go differences. The component's state is Pi's single JavaScript thread: a `Loop` of its own runs every synchronous
// part of a Pi function as one section (`loop.Run`), and the microtask `queueMicrotask` is `loop.Queue`. An awaited Promise
// is a blocking call that enters the loop for each synchronous part; a Promise stored and awaited by several parties
// (`started`, `ready`, an address's start, a reload's reply) is a once-settled `outcome` (workers_outcome.go). The
// per-address queue (`routed.queue`, `queue.then(operation)`) is a chain of `done` channels, one owned goroutine per
// operation, joined by Close. `setTimeout` is `clock.AfterFunc` (the loop's own unless a test gives one), `setInterval` a
// timer its callback re-arms, `Date.now()` is `clock.Now()` in milliseconds. A thrown error is a returned one: `authorize`,
// `principal`, `start`, `lock` and the plugins' `Scripts` return errors where Pi's throw, and the component keeps each
// inside the boundary Pi's try/catch draws. `Workers<K>`'s kind parameter is type-level: addresses are contracts.Address.
// `idleMs` is a time.Duration. `Close` waits for the goroutines the component owns, a start's call into the app's `start`
// excepted: an app hook that ignores its context and never returns is the app's, abandoned when Close aborts the wait.

// workersEnvironment is the workers' environment: Env, with NODE_COMPILE_CACHE from CompileCache unless Env sets it
// (`compileCache === undefined ? env : { NODE_COMPILE_CACHE: compileCache, ...env }`).
func workersEnvironment(options WorkersOptions) map[string]string {
	if options.CompileCache == "" {
		return options.Env
	}
	environment := map[string]string{"NODE_COMPILE_CACHE": options.CompileCache}
	maps.Copy(environment, options.Env)
	return environment
}

// WorkersOptions is what CreateWorkers takes. Kind, Entry, ExecArgv and Env are bootstrap; the functions are called per use.
type WorkersOptions struct {
	// Kind is the facet kind its workers load ("worker"), shipped by the plugins component.
	Kind string
	// Entry is the worker's executable (it calls WorkerMain), ExecArgv its arguments and Env its environment.
	Entry    string
	ExecArgv []string
	Env      map[string]string
	// BaseDir is the private directory the worker base's copy of Entry is written into at the first fork: the component's own while
	// it is open (emptied first, removed at Close, never touched after it, so a later start may own it then); none: a new temporary
	// directory. One that stays the same between starts is the kit's (`cache/workers/<kind>/`).
	BaseDir string
	// CompileCache is Node's compile cache for the workers (`NODE_COMPILE_CACHE` in their environment unless Env sets it): none, the
	// server's environment decides. A Go worker is no Node module; the variable reaches the Node processes it starts (its plugins'
	// host), which inherit its environment (Pi's `compileCache`: forks load the base and its packages from compiled code).
	CompileCache string
	// Authorize is the route's `authorize`: whether principal may reach address.
	Authorize func(principal data.Principal, address contracts.Address) (bool, error)
	// Admit is the route's admission (`RouteOptions.Admit`, slice 14 §2.3), passed through: no worker starts for a principal
	// the decision does not allow. It reads only contracts the app's API owns (base code never reloads). Nil: none.
	Admit host.RouteAdmit
	// Principal is who the worker at address is (stamped on its link).
	Principal func(address contracts.Address) (data.Principal, error)
	// Start is the worker's start data (JSON), before each start; abortable (`Close`), an error fails the start.
	Start func(address contracts.Address, ctx context.Context) (delta.JsonValue, error)
	// Lock is the lock one live worker of address holds (across processes).
	Lock func(address contracts.Address) (string, error)
	// IdleMs is how long a worker idles before it is stopped: 5 minutes by default.
	IdleMs func() time.Duration
	// Store is the server host's store, the one its `CreateHost` got: a worker's exit is published once the commits queued in it
	// before the exit settled. Pi's `store` is required (`Store | undefined`), so it is not forgotten: nil only for a host without a
	// store (nothing is waited for then).
	Store   store.Store
	Plugins *plugins.Plugins
	// OnOutput is a worker's output; without it, mirrored to this process's own.
	OnOutput func(address contracts.Address, stream string, chunk []byte)
	OnError  func(err WorkersError)
	// Forgotten is called, on the component's loop (it must not block), once an address has no worker, no operation and no failure
	// left: the app's per-address bookkeeping made at Start ends there. Pi has no such hook (its app keeps the entries it made at start for
	// the process's life); this is a Go addition that changes nothing observable.
	Forgotten func(address contracts.Address)

	// clock is the clock of the component's timers; the loop's own by default. Tests give one with virtual timers.
	clock clock
}

// clock is what the component asks of time: `Date.now()` and `setTimeout`. *host.Loop is one.
type clock interface {
	Now() int64
	AfterFunc(d time.Duration, job func()) host.Timer
}

// WorkerStatus is where a worker stands.
type WorkerStatus string

const (
	WorkerStarting WorkerStatus = "starting"
	WorkerRunning  WorkerStatus = "running"
	WorkerStopping WorkerStatus = "stopping"
	WorkerFailed   WorkerStatus = "failed"
)

// WorkerState is one address's worker (R5): running or on its way, or failed (until `Retry` or a rollout) with a public
// error: a fixed message (`worker failed to start`, `worker exited (SIGSEGV)`) or the child's redacted `fatal`. Pid and
// StartedAt are set for a worker that lives, Error and At for a failed one. Incarnation is the incarnation of the host at the
// worker's end of its link, once the link's handshake completed (the route's `opened`): empty before it and for a failed one;
// a worker's next run has another.
type WorkerState struct {
	Status      WorkerStatus
	Pid         int
	StartedAt   int64
	Incarnation string
	Error       CrossedError
	At          int64
}

// WorkersError is what the component reports (and the state's watch listeners that threw): one of WorkerFailedError,
// AuthorizeFailedError, WorkerExitedError, WorkerLinkLostError and BatchWorkersError.
type WorkersError interface{ workersError() }

// WorkerFailedError (`worker_failed`): Error is the full error (a start's throw, a crash, the child's `fatal`), for the app's
// logs, never public.
type WorkerFailedError struct {
	Address    string
	Error      error
	StderrTail string
}

// AuthorizeFailedError (`authorize_failed`): the app's `authorize` failed: the hold is refused (`forbidden`), the error stays
// private.
type AuthorizeFailedError struct {
	Address string
	Error   error
}

// WorkerExitedError (`worker_exited`): an exit nobody asked for.
type WorkerExitedError struct {
	Address string
	Code    *int
	Signal  *string
}

// WorkerLinkLostError (`worker_link_lost`): a running worker's link was lost (the heartbeat, a protocol error): it was stopped,
// its holders start anew.
type WorkerLinkLostError struct {
	Address string
	Error   error
}

// BatchWorkersError is a `BatchError` of the state's batch.
type BatchWorkersError struct{ state.BatchError }

func (WorkerFailedError) workersError()    {}
func (AuthorizeFailedError) workersError() {}
func (WorkerExitedError) workersError()    {}
func (WorkerLinkLostError) workersError()  {}
func (BatchWorkersError) workersError()    {}

// WorkersBuilt is how a worker kind's base build ended, Pi's `{ kind: "built"; inputs } | { kind: "failed"; error }`
// (workers.ts:103-105): a WorkersBuiltBuilt (the file it was built from with its bytes' hash) or a WorkersBuiltFailed (why it
// did not build). A Go worker's base is a private copy of its own executable, which holds its code already (no bundle: see the
// worker base note in doc.go); its build checks that Entry is a program that can be started and copies it. Switch on the
// variant: nil is Pi's `undefined`, a build that did not end (`Built`) or a wait a close ended (awaitBuild).
type WorkersBuilt interface {
	workersBuilt()
	// Kind is Pi's `kind`: "built" or "failed".
	Kind() string
}

// WorkersBuiltBuilt is `{ kind: "built"; inputs }`: the base was built.
type WorkersBuiltBuilt struct {
	// Inputs is the file the base was built from with the hash of the bytes copied: the app's base code for its workers, an edit
	// of it outdates the base.
	Inputs model.BaseInputs
}

// WorkersBuiltFailed is `{ kind: "failed"; error }`: the base did not build; every start fails while it did.
type WorkersBuiltFailed struct {
	// Error is why it did not build (Pi's `unknown`).
	Error error
}

func (WorkersBuiltBuilt) workersBuilt()  {}
func (WorkersBuiltFailed) workersBuilt() {}

// Kind is "built".
func (WorkersBuiltBuilt) Kind() string { return "built" }

// Kind is "failed".
func (WorkersBuiltFailed) Kind() string { return "failed" }

// Build copies the worker's entry into the base's private directory and records its bytes, once (a start waits for it, and starts
// it when nothing did); Pi's `build` bundles the worker base in memory and writes it at the first fork. A program cannot be held in
// memory: the copy is the base, and what an edit of the entry afterwards does is what Pi's edit of a bundled source does, nothing
// to a worker. It returns how it ended: every start fails while it failed.
//
// The copy is shared by every waiter and owned by no caller: a caller's wait ends with the caller, a start's with the component's
// close (`start`), and `Close` does not wait for it, as Pi's does not wait for the bundle's build. What the copy finishes after the
// close is dropped: it is written beside the base's directory and becomes the base only while the component is open (commitBase),
// so a close never leaves it holding a directory the kit's next start owns (the kit releases the data directory's lock after the
// close).
func (c *Workers) Build() WorkersBuilt {
	c.startBuild()
	<-c.buildDone
	return *c.built.Load()
}

// startBuild starts the build when nothing did.
func (c *Workers) startBuild() {
	c.buildOnce.Do(func() {
		//portlint:allow golifetime the build is shared by every waiter and ends with the copy of the entry, which cannot be cancelled (a read of a program on a slow or stalled file system); Close does not wait for it and what it finishes after the close is dropped, as upstream's
		go func() { //portlint:allow asyncorder Pi's `#built()` is one shared Promise: its ordering point is buildDone, closed once the outcome is stored, which Build and awaitBuild wait on
			var built WorkersBuilt
			// A component that closed copies nothing; a named directory's staged leftovers of an earlier process go first.
			found, staged, err := c.stageBase("")
			if err == nil {
				err = c.commitBase(staged)
			}
			if err != nil {
				built = WorkersBuiltFailed{Error: err}
			} else {
				c.entryPath = found
				built = WorkersBuiltBuilt{Inputs: model.BaseInputs{found: staged.hash}}
			}
			c.built.Store(&built)
			close(c.buildDone)
		}()
	})
}

// Built is how the build ended, once it did (nil before: Pi's `undefined`).
func (c *Workers) Built() WorkersBuilt {
	if built := c.built.Load(); built != nil {
		return *built
	}
	return nil
}

// awaitBuild waits for the base's build, started when nothing did, as long as the component is open (Pi's
// `awaitWithContext(this.#built(), this.#closingContext)` in a start): false when the close ended the wait.
func (c *Workers) awaitBuild() (WorkersBuilt, bool) {
	c.startBuild()
	select {
	case <-c.buildDone:
		// Pi's closing re-check after the await: both ready at once is a close.
		return *c.built.Load(), !c.isClosing()
	case <-c.closingCtx.Done():
		return nil, false
	}
}

// stagedBase is a copy of the entry written and not yet the component's base: the directory holding it, the copy in it, and the
// hash of the bytes written.
type stagedBase struct {
	dir, copied, hash string
}

// stageBase copies the entry (resolved from Options.Entry, or the resolved path given) into a new private directory: beside
// Options.BaseDir when there is one (the same file system: the commit is a rename), else a new temporary directory, which is the
// base's own. It takes no lock and touches nothing that is not its own new directory. It returns the resolved entry.
func (c *Workers) stageBase(resolved string) (found string, staged stagedBase, err error) {
	if c.isClosing() {
		return "", stagedBase{}, closed()
	}
	found = resolved
	if found == "" {
		if found, err = exec.LookPath(c.options.Entry); err == nil {
			found, err = filepath.Abs(found)
		}
		if err != nil {
			return "", stagedBase{}, fmt.Errorf("workers: the worker entry cannot be started: %w", err)
		}
	}
	if resolved == "" {
		removeStaleStages(c.options.BaseDir)
	}
	staged, err = stageWorkerBase(found, c.options.BaseDir)
	if err != nil {
		return "", stagedBase{}, fmt.Errorf("workers: the worker base cannot be made from %s: %w", found, err)
	}
	return found, staged, nil
}

// commitBase makes staged the component's base, while the component is open: in the named directory, emptied first (the files of
// an earlier build go), or the temporary one it was written in. A component that closed drops it: nothing but staged's own
// directory is touched then.
func (c *Workers) commitBase(staged stagedBase) error {
	c.baseMu.Lock()
	defer c.baseMu.Unlock()
	if c.isClosing() {
		_ = os.RemoveAll(staged.dir)
		return closed()
	}
	dir, copied := staged.dir, staged.copied
	if named := c.options.BaseDir; named != "" {
		dir, copied = named, filepath.Join(named, filepath.Base(staged.copied))
		if err := os.RemoveAll(named); err != nil {
			_ = os.RemoveAll(staged.dir)
			return fmt.Errorf("workers: the worker base cannot be made in %s: %w", named, err)
		}
		if err := os.Rename(staged.dir, named); err != nil {
			_ = os.RemoveAll(staged.dir)
			return fmt.Errorf("workers: the worker base cannot be made in %s: %w", named, err)
		}
	} else if c.baseDir != "" && c.baseDir != dir {
		// The copy this one replaces (a cleaner of temporary files removed it): its directory goes too.
		_ = os.RemoveAll(c.baseDir)
	}
	c.baseDir, c.baseCopy = dir, copied
	return nil
}

// baseFile is the file every worker is forked from: the base's copy, made again from the entry when it is gone (a cleaner of
// temporary files) if the entry has the bytes the base was built with. A component that closed gives none.
func (c *Workers) baseFile() (string, error) {
	c.baseMu.Lock()
	copied := c.baseCopy
	c.baseMu.Unlock()
	if copied != "" {
		if _, err := os.Stat(copied); err == nil {
			return copied, nil
		}
	}
	built, _ := (*c.built.Load()).(WorkersBuiltBuilt)
	_, staged, err := c.stageBase(c.entryPath)
	if err != nil {
		return "", err
	}
	if want := built.Inputs[c.entryPath]; staged.hash != want {
		_ = os.RemoveAll(staged.dir)
		c.removeBase()
		return "", fmt.Errorf("workers: the worker base is gone and %s changed since it was built", c.entryPath)
	}
	if err := c.commitBase(staged); err != nil {
		return "", err
	}
	c.baseMu.Lock()
	defer c.baseMu.Unlock()
	return c.baseCopy, nil
}

// removeBase removes the directory this component wrote its base copy into, once it wrote one.
func (c *Workers) removeBase() {
	c.baseMu.Lock()
	defer c.baseMu.Unlock()
	if c.baseDir != "" {
		_ = os.RemoveAll(c.baseDir)
	}
	c.baseDir, c.baseCopy = "", ""
}

// stagePrefix is the name a staged directory beside base starts with: `.<base>+build-`. `+` is the separator no kind name has (names
// are `[a-z0-9@/._~-]`, contracts.CheckName), so another kind's staging directory (`-` can be in a name: kind `a-build-x` beside
// kind `a`) never looks like a leftover of this one.
func stagePrefix(base string) string { return "." + filepath.Base(base) + "+build-" }

// removeStaleStages removes the staged directories (`.<base>+build-*`) an earlier start left beside the named base directory: a
// build that outlived its component's close and the process ended before it dropped its copy. The first build of a component does
// it, once the app holds the data directory's lock (nothing else writes there). Nothing without a named directory.
func removeStaleStages(base string) {
	if base == "" {
		return
	}
	// The directory's entries, not a glob: the path can hold `[`, `*` and `?`.
	parent, prefix := filepath.Dir(base), stagePrefix(base)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, each := range entries {
		if strings.HasPrefix(each.Name(), prefix) {
			_ = os.RemoveAll(filepath.Join(parent, each.Name()))
		}
	}
}

// stageWorkerBase copies the executable at path into a new private directory (mode 0700, the copy 0700): beside base when it is
// not empty, else in a new temporary one. The program is opened first: a read that waits leaves nothing on disk.
func stageWorkerBase(path, base string) (staged stagedBase, err error) {
	source, err := os.Open(path)
	if err != nil {
		return stagedBase{}, err
	}
	defer func() { _ = source.Close() }()
	var dir string
	if base == "" {
		dir, err = os.MkdirTemp("", "chord-workers-base-")
	} else if parent := filepath.Dir(base); true {
		if err = os.MkdirAll(parent, 0o700); err == nil {
			dir, err = os.MkdirTemp(parent, stagePrefix(base))
		}
	}
	if err != nil {
		return stagedBase{}, err
	}
	copied := filepath.Join(dir, "worker"+filepath.Ext(path))
	target, err := os.OpenFile(copied, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	var hash string
	if err == nil {
		sum := sha256.New()
		_, err = io.Copy(io.MultiWriter(target, sum), source)
		if closeErr := target.Close(); err == nil {
			err = closeErr
		}
		hash = hex.EncodeToString(sum.Sum(nil))
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return stagedBase{}, err
	}
	return stagedBase{dir: dir, copied: copied, hash: hash}, nil
}

// CreateWorkers creates the workers component on h: it routes kind itself (`host.Route`, before `Load`). Its worker base is not
// built yet (Build).
func CreateWorkers(h host.Host, kind *contracts.HostKind, options WorkersOptions, ctx context.Context) (*Workers, error) {
	component := newWorkers(options, ctx)
	route, err := h.Route(kind, host.RouteOptions{
		Authorize: func(principal data.Principal, address contracts.Address) (bool, error) {
			// An error would reach the holder as the hold's failure: the app's error stays private.
			admitted, err := options.Authorize(principal, address)
			if err != nil {
				options.OnError(AuthorizeFailedError{Address: address.Key, Error: err})
				return false, nil
			}
			return admitted, nil
		},
		Resolve: component.resolve,
		Admit:   options.Admit,
	}, ctx)
	if err != nil {
		return nil, err
	}
	component.route = route
	return component, nil
}

// failure is what an address keeps until `Retry` or a rollout: what the public sees (a fixed message, or the child's
// redacted `fatal`; decision "Slice 10 fix round, worker errors in public") and when.
type failure struct {
	err CrossedError
	at  int64
}

// cause is why a child fails when it exits, recorded as it happens: a start that failed, a `fatal`, a lost link. err is the
// full error (`OnError` only); public is what holders and `State` get (a fixed one from the exit when nil).
type cause struct {
	err    error
	public *CrossedError
	// killed: the component ended the child itself (a failed start): its exit is no `worker_exited`.
	killed bool
	// lost: a running child's link was lost: its address may recover (recovers) instead of failing.
	lost bool
}

// ended is how a child's reloads end once it is gone: stopped cleanly (a stop's exit) or with an error.
type ended struct {
	stopped bool
	err     error
}

// child is one worker process of an address, with what its events recorded.
type child struct {
	process *WorkerProcess
	status  WorkerStatus
	// incarnation is its host's incarnation, from its link's handshake on (the route's `opened`); empty before it.
	incarnation string
	// stopping: a stop was asked for: its exit is no crash.
	stopping bool
	cause    *cause
	// started: the app's host listens on its link.
	started *outcome[struct{}]
	// ready: its load report; rejected when it exits before.
	ready *outcome[CrossedReport]
	// idle: it is idle (from `ready`), since idleSince (unix milliseconds); not while busy or before `ready`.
	idle      bool
	idleSince int64
	// idleStop: an idle stop is queued (checked again when it runs).
	idleStop bool
	// runs is what the child runs, as a rollout's turn decides from it (ERNDL-1296).
	runs childRuns
	// gone is closed once its exit was published (left): its address's next start may go on.
	gone     chan struct{}
	goneOnce sync.Once
	// reloaded is the waiter of its outstanding reload.
	reloaded func(reply FromWorker)
	// ended is set once its link is gone or it exited: every reload queued behind settles with it.
	ended *ended
	// grace is the timer of a stop or of a lost link.
	grace host.Timer
	// lock is the lock its start message named; cleared after its exit when it was killed holding it.
	lock string
}

type childRunsKind uint8

const (
	childRunsReading childRunsKind = iota
	childRunsStarting
	childRunsSaid
)

type childRuns struct {
	kind    childRunsKind
	digests Runs
	failed  map[*model.BuiltFacet]struct{}
	said    Runs
}

// starting is a start queued and not settled, and the stop state the route decides for it (ERNDL-1293, D120, D131).
type starting struct {
	started *outcome[host.ResolvedLink]
	// scripts is the set it loads when a rollout recovered its address (D150); nil reads the newest at fork.
	scripts    []plugins.PluginScript
	hasScripts bool
	stopAsked  bool
	refused    bool
	child      *child
	// routeDecided is closed once the route has handled the resolved link (taken or refused) or once the start failed
	// without returning a link, mirroring Pi's microtask ordering where route's await continuation runs before stopMarked.
	routeDecided chan struct{}
	decidedOnce  sync.Once
}

func (s *starting) markRouteDecided() {
	s.decidedOnce.Do(func() { close(s.routeDecided) })
}

// routed is one address: its operations in a queue, its child, its failure. Kept while it has any of them.
type routed struct {
	address contracts.Address
	// queue is closed when the last queued operation (and its bookkeeping) is done.
	queue chan struct{}
	// turns is closed when the last rollout turn for this address settled (ERNDL-1296).
	turns   chan struct{}
	pending int
	child   *child
	failure *failure
	// starting is a start queued and not settled.
	starting *starting
	// recovering is set only while a rollout recovers this address: the set that recovery's start loads (D150).
	recovering    []plugins.PluginScript
	hasRecovering bool
	// recovered is when it last recovered from a lost link (recovers); nil: never.
	recovered *int64
}

const (
	// recoveryWindow is how long after a recovered lost link another one fails the address: 1 minute.
	recoveryWindow = 60 * time.Second
	// startTimeout is what a worker may take until `started` (fork, lock, connect): 60 s.
	startTimeout = 60 * time.Second
	// grace is how long a stopping worker (or one whose link is gone) gets before its tree is killed: 5 s.
	grace = 5 * time.Second
	// idleCheck is how often idle workers are looked for: every second.
	idleCheck = time.Second
	// defaultIdle is how long a worker idles before it is stopped unless `IdleMs` says otherwise: 5 minutes.
	defaultIdle = 5 * time.Minute
)

// startFailed is the public error of a start that failed.
var startFailed = CrossedError{Message: "worker failed to start", Code: "unavailable"}

// Workers is the workers component.
type Workers struct {
	// route is set by CreateWorkers once the route exists.
	route   host.RouteHandle
	state   *workersState
	options WorkersOptions
	// environment is the workers' environment: Env, with NODE_COMPILE_CACHE from CompileCache unless Env sets it (Pi's `#environment`).
	environment map[string]string
	loop        *host.Loop
	// store is the server host's store, if it has one (Pi's `#store`: `openStore`'s, the one maker of a `Store`).
	store *store.ChordStore
	clock clock

	// addresses is Pi's `Map<string, Routed>`, in insertion order; guarded by the loop.
	addresses map[string]*routed
	order     []string
	// closingCtx is aborted at `Close`: starts waiting in the app's `start` or for `started` end.
	closingCtx context.Context
	closing    func(cause error)
	// routing: whether the route's context closes it already (its first `resolve` attached that).
	routing   bool
	idleTimer host.Timer
	tasks     taskGroup
	// beforeForkSection is a test seam: `start` calls it, outside any section, just before the section that checks that the component
	// is open and forks the address's worker, the window in which a `Close` can land between a start's last look at the component and
	// its fork.
	beforeForkSection func()
	// lingering are the processes of workers that exited whose output or channel is still read: a process outside such a
	// worker's tree holds it (WorkerProcess.Exited). One whose streams ended goes at the next exit; Close releases the rest.
	// Guarded by the loop.
	lingering []*WorkerProcess
	// built is how the build ended, once it did; buildOnce runs it; entryPath is the entry it resolved.
	// buildDone closes when it did.
	built     atomic.Pointer[WorkersBuilt]
	buildOnce sync.Once
	buildDone chan struct{}
	entryPath string
	// baseMu guards the base copy: baseDir is the directory this component wrote it into, baseCopy the copy ("" before the
	// Build and after the removal).
	baseMu   sync.Mutex
	baseDir  string
	baseCopy string
	// released are the processes of workers that exited whose streams the component released as it closed (those that were
	// lingering, and those that exited while it closed): Close waits for their readers. Guarded by the loop.
	released []*WorkerProcess
}

func newWorkers(options WorkersOptions, ctx context.Context) *Workers {
	// One spelling of the named directory: its staging directory is made beside it (`Dir`, `Base`) and the commit replaces it.
	if options.BaseDir != "" {
		options.BaseDir = filepath.Clean(options.BaseDir)
	}
	c := &Workers{options: options, environment: workersEnvironment(options), loop: host.NewLoop(), addresses: map[string]*routed{}, buildDone: make(chan struct{})}
	c.store, _ = options.Store.(*store.ChordStore)
	c.clock = options.clock
	if c.clock == nil {
		c.clock = c.loop
	}
	c.closingCtx, c.closing = chordctx.WithCancel(chordctx.Background())
	batch := state.NewBatch(func(err state.BatchError) { options.OnError(BatchWorkersError{err}) }, nil).
		UseMicrotasks(c.loop.Queue).UseSection(c.loop.Run, c.loop.InSection)
	c.state = newWorkersState(c, batch)
	c.closeWith(ctx)
	return c
}

// State is per address key its WorkerState; no entry when stopped or never started. A JSON watchable.
func (c *Workers) State() chord.Watchable[delta.JsonValue] { return host.Expose(c.state) }

// Inputs are the files its worker base was built from, with their bytes' hashes: the app's base code for its workers (Pi's
// `inputs`, `base.inputs` of the base `createWorkers` built before it returned). Go builds the base lazily (Build): it is built
// here when nothing did, and none when the build failed (Pi's `createWorkers` rejects then).
func (c *Workers) Inputs() model.BaseInputs {
	built, _ := c.Build().(WorkersBuiltBuilt)
	return built.Inputs
}

// isClosing reports whether `Close` was called.
func (c *Workers) isClosing() bool { return c.closingCtx.Err() != nil }

// timer is `setTimeout`: job runs as a section of the component's loop.
func (c *Workers) timer(d time.Duration, job func()) host.Timer {
	return c.clock.AfterFunc(d, func() { c.loop.Run(job) })
}

// task runs fn as a goroutine the component owns; Close joins it.
func (c *Workers) task(fn func()) {
	c.tasks.add()
	//portlint:allow golifetime the component's own tasks end with their work and Close joins them
	go func() { //portlint:allow asyncorder workers.ts:233 `void started.then(...)` and :562 `void this.#enqueue(...)` start owned unawaited work; operations are chained by their done channels, not by this hand-off
		defer c.tasks.done()
		fn()
	}()
}

// resolve is the route's `resolve`: a failed address returns at once its (public) failure, nothing forks; otherwise a
// start, after the previous child's exit was published.
func (c *Workers) resolve(address contracts.Address, routing context.Context) (host.ResolvedLink, error) {
	var started *outcome[host.ResolvedLink]
	var record *routed
	var immediate error
	c.loop.Run(func() {
		if !c.routing {
			c.routing = true
			c.closeWith(routing)
		}
		record = c.routedOf(address)
		if record.failure != nil {
			immediate = c.rejection(record, record.failure)
			return
		}
		if c.isClosing() {
			immediate = closed()
			return
		}
		// The start has settled when its address's bookkeeping is done, before whoever awaits it resumes (the first reaction
		// Pi registers on it).
		startRec := &starting{routeDecided: make(chan struct{}), scripts: record.recovering, hasScripts: record.hasRecovering}
		started = enqueue(c, record, func() (host.ResolvedLink, error) {
			link, err := c.start(record, startRec, routing)
			if err != nil {
				startRec.markRouteDecided()
			}
			return link, err
		}, func() { c.settled(record, startRec) })
		startRec.started = started
		record.starting = startRec
	})
	if immediate != nil {
		return host.ResolvedLink{}, immediate
	}
	// The synchronous part is done: what follows waits for a worker, not for a section.
	chordctx.Suspend(routing)
	return started.wait()
}

// recordedRejection is what a `resolve` rejects with when it reports a failure its address recorded (workers.ts #resolve :370, and #start
// :486-487): the failure's public error, and the answer to the question the route asks when a `retry` entered while the resolve ran (the
// unexported `supersedable` of chord/next/host, which a type of this package satisfies by its method names): has that failure ended since
// the resolve read it? `Retry` and `Rollout` end it BEFORE they call the route, so a retry the route saw was preceded by the end of the
// failure and the answer, given in the route's section that handles the rejection, is that it ended; a retry that reaches the route
// after that section finds no resolve running and takes the route's plain path. A call of the route's own `retry` that the workers did
// not make ends no failure of theirs: the answer is false and the retry is gone with the rejection, as in Pi.
type recordedRejection struct {
	// error is the failure's public error, as `uncrossed` made it: what the route reports and fails its holders with.
	error
	workers  *Workers
	record   *routed
	recorded *failure
}

// rejection is the rejection of a `resolve` that read the failure recorded of record.
func (c *Workers) rejection(record *routed, recorded *failure) error {
	return &recordedRejection{error: uncrossed(recorded.err), workers: c, record: record, recorded: recorded}
}

// Unwrap is the public error of the failure.
func (r *recordedRejection) Unwrap() error { return r.error }

// Superseded reports whether the address's failure is no longer the one this rejection reports: a retry or a rollout ended it (or a
// later failure replaced it). It enters the workers' loop from the route's section, as the route's `resolve` does (the host's loop is
// held first, the workers' second, as for every call the route makes into the workers).
func (r *recordedRejection) Superseded() bool {
	var ended bool
	r.workers.loop.Run(func() { ended = r.record.failure != r.recorded })
	return ended
}

// unrejected is err as the start returned it: the error a recorded rejection carries, for a caller that is not the route.
func unrejected(err error) error {
	if rejection, ok := errors.AsType[*recordedRejection](err); ok {
		return rejection.error
	}
	return err
}

// Stop suspends address while it has holders (`RouteHandle.Suspend`), then stops its worker: one a start under way forks
// too (the route refuses the link it returns while the address is still suspended), as a stop, never a failure (ERNDL-1293).
func (c *Workers) Stop(address contracts.Address, ctx context.Context) error {
	suspended := c.route.Suspend(address)
	var stopped *outcome[struct{}]
	c.loop.Run(func() {
		record := c.addresses[address.Key]
		if record == nil {
			return
		}
		// Only a suspension the route holds marks the start under way (the route then decides its outcome); a stop of an
		// address nobody holds stops, at its turn, whatever child that start leaves (D131).
		var marked *starting
		if suspended {
			marked = record.starting
		}
		if marked != nil {
			marked.stopAsked = true
			if marked.child != nil {
				marked.child.stopping = true
			}
		}
		if marked == nil {
			stopped = c.enqueue(record, func() (struct{}, error) { return struct{}{}, c.stop(record) })
		} else {
			stopped = c.enqueue(record, func() (struct{}, error) { return struct{}{}, c.stopMarked(record, marked) })
		}
	})
	if stopped == nil {
		return nil
	}
	_, err := stopped.await(ctx)
	return err
}

// Retry clears address's failure and suspension: it starts again now if held (`RouteHandle.Retry`).
func (c *Workers) Retry(address contracts.Address, _ context.Context) error {
	c.loop.Run(func() {
		if record := c.addresses[address.Key]; record != nil {
			record.failure = nil
			c.state.refresh()
			c.forget(record)
		}
	})
	c.route.Retry(address)
	return nil
}

// Step is a rollout step shipping the kind's current set to every worker, one result per worker (§4).
func (c *Workers) Step(name string) plugins.RolloutStep {
	return plugins.RolloutStep{Name: name, Kinds: []string{c.options.Kind}, Reload: func(_ *plugins.Built, applied map[string][]plugins.PluginScript, ctx context.Context) (plugins.StepResult, error) {
		hosts, err := c.Rollout(applied[c.options.Kind], ctx)
		return plugins.StepResult{Hosts: hosts}, err
	}}
}

// Close cancels starts, stops every worker; new starts reject `released/closed`.
func (c *Workers) Close(ctx context.Context) error {
	if err := c.close(ctx); err != nil {
		return err
	}
	// Shutdown draining: the component's own goroutines end with their work, as far as ctx lets Close wait for them.
	return c.tasks.wait(ctx)
}

func (c *Workers) close(ctx context.Context) error {
	var stops []*outcome[struct{}]
	var records []*routed
	var lingering []*WorkerProcess
	c.loop.Run(func() {
		if !c.isClosing() {
			c.closing(closed())
		}
		lingering, c.lingering = c.lingering, nil
		c.released = append(c.released, lingering...)
		if c.idleTimer != nil {
			c.idleTimer.Stop()
			c.idleTimer = nil
		}
		for _, key := range slices.Clone(c.order) {
			record := c.addresses[key]
			records = append(records, record)
			stops = append(stops, c.enqueue(record, func() (struct{}, error) { return struct{}{}, c.stop(record) }))
		}
	})
	// What is still read of workers that exited before ends here; a worker that exits from now on is released at its exit.
	for _, process := range lingering {
		process.release()
	}
	// Each stop, then what its exit queued (the clear of a killed child's lock file).
	exited := func(ctx context.Context) error {
		for index, stop := range stops {
			if _, err := stop.await(ctx); err != nil {
				return err
			}
			var queue chan struct{}
			c.loop.Run(func() { queue = records[index].queue })
			select {
			case <-queue:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		return nil
	}
	// The base's copy stays until every child exited or was killed (a stopping worker may still need it), also when ctx ends the
	// wait first: nothing forks once closing, and only the directory this component wrote goes. The kit releases the data
	// directory's lock only after this close resolved.
	err := exited(ctx)
	if err != nil {
		c.task(func() {
			_ = exited(chordctx.Background())
			c.removeBase()
		})
		return err
	}
	c.removeBase()
	// What was released is read no more: a reader may be in the app's OnOutput or in a listener of a link with what it read
	// before, which Close does not leave running. The streams are closed, so only such a call holds a reader, and ctx ends the
	// wait of one that does not return.
	var released []*WorkerProcess
	c.loop.Run(func() { released = slices.Clone(c.released) })
	for _, process := range released {
		if err := process.awaitReaders(ctx); err != nil {
			return err
		}
	}
	return nil
}

// closeWith: ctx's abort closes the component (the route's is aborted when the host closes).
func (c *Workers) closeWith(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	context.AfterFunc(ctx, func() {
		c.task(func() { _ = c.close(chordctx.Background()) })
	})
}

// routedOf is the record of address, made by its first use.
func (c *Workers) routedOf(address contracts.Address) *routed {
	record := c.addresses[address.Key]
	if record == nil {
		queue := make(chan struct{})
		close(queue)
		turns := make(chan struct{})
		close(turns)
		record = &routed{address: address, queue: queue, turns: turns}
		c.addresses[address.Key] = record
		c.order = append(c.order, address.Key)
	}
	return record
}

// enqueue runs operation after the address's earlier ones. Call it in a section.
func (c *Workers) enqueue(record *routed, operation func() (struct{}, error)) *outcome[struct{}] {
	return enqueue(c, record, operation, nil)
}

// enqueue is Workers.enqueue for any result; after, if not nil, runs in the section that ends the operation's bookkeeping.
func enqueue[T any](c *Workers, record *routed, operation func() (T, error), after func()) *outcome[T] {
	record.pending++
	previous := record.queue
	next := make(chan struct{})
	record.queue = next
	run := newOutcome[T]()
	c.task(func() {
		<-previous
		value, err := operation()
		// The address's bookkeeping first, then whoever awaits the operation, then the next operation.
		c.loop.Run(func() {
			c.done(record)
			if after != nil {
				after()
			}
		})
		run.settle(value, err)
		close(next)
	})
	return run
}

// done: an operation ended.
func (c *Workers) done(record *routed) {
	record.pending--
	c.forget(record)
}

// settled: a start settled: no longer starting.
func (c *Workers) settled(record *routed, startRec *starting) {
	if record.starting == startRec {
		record.starting = nil
	}
}

// forget forgets an address with no operation, no child and no failure.
func (c *Workers) forget(record *routed) {
	if record.pending == 0 && record.child == nil && record.failure == nil {
		delete(c.addresses, record.address.Key)
		c.order = slices.DeleteFunc(c.order, func(key string) bool { return key == record.address.Key })
		if c.options.Forgotten != nil {
			c.options.Forgotten(record.address)
		}
	}
}

// start is a start: the app's start data, the fork, the start message with the kind's current set, then `started` within
// the start timer (fork, lock and connect only). Its failure fails the address; `Close` ends it at any of its waits (an
// app's `Start` that ignores its context too), a forked child is stopped.
func (c *Workers) start(record *routed, startRec *starting, routing context.Context) (host.ResolvedLink, error) {
	address := record.address
	// After the previous child's exit was published (`gone`; its link is closed before): a crash recorded meanwhile fails this start.
	var exited <-chan struct{}
	c.loop.Run(func() {
		if record.child != nil {
			exited = record.child.gone
		}
	})
	if exited != nil {
		<-exited
	}
	var crashed *failure
	var closing bool
	c.loop.Run(func() { crashed, closing = record.failure, c.isClosing() })
	if crashed != nil {
		return host.ResolvedLink{}, c.rejection(record, crashed)
	}
	if closing {
		return host.ResolvedLink{}, closed()
	}
	// The kind's worker base: a start builds it when nothing did, and fails while it failed.
	built, open := c.awaitBuild()
	if !open {
		return host.ResolvedLink{}, closed()
	}
	if failed, ok := built.(WorkersBuiltFailed); ok {
		return host.ResolvedLink{}, c.failLocked(record, cause{err: failed.Error, public: &startFailed}, "")
	}
	// One start timer covers the app's Start hook, fork, lock, and connect (ERNDL-1296, D151).
	expiredCtx, expire := chordctx.WithCancel(chordctx.Background())
	defer expire(nil)
	var timer host.Timer
	c.loop.Run(func() {
		timer = c.timer(startTimeout, func() {
			expire(fmt.Errorf("worker %s: did not start within %d s", address.Key, int(startTimeout/time.Second)))
		})
	})
	defer c.loop.Run(func() { timer.Stop() })
	startSignal := chordctx.WithAbortSignal(c.closingCtx, expiredCtx)
	own, release := chordctx.WithCancel(routing)
	defer release(nil)
	ctx := chordctx.WithAbortSignal(own, startSignal)
	work := make(chan chordctx.Settled[delta.JsonValue], 1)
	// The app's start may ignore ctx and never return: it is not joined, its outcome is dropped once startSignal aborts.
	//portlint:allow golifetime a call into the app's start hook, which may never return; the wait is bounded by startSignal
	go func() {
		data, err := c.options.Start(address, ctx)
		work <- chordctx.Settled[delta.JsonValue]{Value: data, Err: err}
	}()
	data, err := chordctx.Await(startSignal, work)
	if err != nil {
		if c.isClosing() {
			return host.ResolvedLink{}, closed()
		}
		return host.ResolvedLink{}, c.failLocked(record, cause{err: err, public: &startFailed}, "")
	}
	if c.beforeForkSection != nil {
		c.beforeForkSection()
	}
	// Pi checks that the component is not closing and forks in one synchronous step, the fork writing the base's files
	// (workers.ts:504-509): the check, the base's file and the fork are one section here (`loop.Run` is the owner section: workers has no Batch), so a Close cannot land between them.
	var forked *child
	var shutting bool
	var forkErr error
	c.loop.Run(func() {
		if shutting = c.isClosing(); shutting {
			return
		}
		entry, err := c.baseFile()
		if err != nil {
			forkErr = err
			return
		}
		forked, forkErr = c.fork(record, startRec, entry)
	})
	if shutting {
		return host.ResolvedLink{}, closed()
	}
	if forkErr != nil {
		return host.ResolvedLink{}, c.failLocked(record, cause{err: forkErr, public: &startFailed}, "")
	}
	spawned := forked
	// Every app hook of the start runs in here: what one fails with stays private (`worker_failed`), its holders and
	// `State` get the fixed public message (Astra's recheck R3: `principal` threw through to a guest).
	link, err := c.startChild(record, startRec, spawned, data, ctx, startSignal)
	if err == nil {
		return link, nil
	}
	// Closing is a stop (no failure); anything else fails the start.
	c.loop.Run(func() {
		if c.isClosing() {
			spawned.stopping = true
		} else if spawned.cause == nil {
			spawned.cause = &cause{err: err, public: &startFailed, killed: true}
		}
		spawned.process.Kill()
	})
	<-spawned.gone
	var final *failure
	c.loop.Run(func() { final = record.failure })
	if c.isClosing() {
		return host.ResolvedLink{}, closed()
	}
	if final != nil {
		return host.ResolvedLink{}, uncrossed(final.err)
	}
	return host.ResolvedLink{}, uncrossed(startFailed)
}

// startChild is the app hooks and the waits of a start after the fork: the shipped scripts, the lock, the start message,
// `started`, the principal.
func (c *Workers) startChild(record *routed, startRec *starting, spawned *child, data delta.JsonValue, ctx, startSignal context.Context) (host.ResolvedLink, error) {
	address := record.address
	var scripts []plugins.PluginScript
	var err error
	if startRec.hasScripts {
		scripts = startRec.scripts
	} else {
		scripts, err = c.options.Plugins.Scripts(c.options.Kind, ctx)
		if err != nil {
			return host.ResolvedLink{}, err
		}
	}
	c.loop.Run(func() { spawned.runs = startingOf(scripts) })
	lock, err := c.options.Lock(address)
	if err != nil {
		return host.ResolvedLink{}, err
	}
	// A worker killed without its exit hooks (SIGKILL), maybe by an earlier server, left its socket file, which fails its
	// successors closed. The component is the one clearer of its addresses' locks, in the address's queue: one clear at a
	// time (decision "Stale lock files are cleared by the starter"). A live holder (an old worker still exiting) is kept and
	// waited for.
	if _, err := ClearStaleLock(lock, ctx); err != nil {
		return host.ResolvedLink{}, err
	}
	c.loop.Run(func() {
		spawned.lock = lock
		spawned.process.Send(ToWorker{Kind: ToWorkerStart, Address: address, Start: data, Scripts: scripts, Lock: lock})
	})
	if _, err := spawned.started.await(startSignal); err != nil {
		return host.ResolvedLink{}, err
	}
	principal, err := c.options.Principal(address)
	if err != nil {
		return host.ResolvedLink{}, err
	}
	return host.ResolvedLink{
		Link:      spawned.process.Link,
		Principal: principal,
		Trusted:   true,
		Opened: func(incarnation string) {
			c.loop.Run(func() { c.opened(record, spawned, incarnation) })
		},
		// The route did not take the link: the stop queued behind this start stops its child (ERNDL-1293).
		Refused: func() {
			c.loop.Run(func() { startRec.refused = true })
		},
		Settled: startRec.markRouteDecided,
	}, nil
}

// opened: child's link completed its handshake with its host's incarnation (the route's `opened`): in the state before anything
// else that host sent is handled, so a handler of its first call finds its `ctx.Incarnation()` there. It runs in a section.
func (c *Workers) opened(record *routed, child *child, incarnation string) {
	child.incarnation = incarnation
	if record.child == child {
		c.state.refresh()
	}
}

// fork forks the address's worker and records its events on it as they happen. It runs in a section.
func (c *Workers) fork(record *routed, startRec *starting, entry string) (*child, error) {
	address := record.address
	var spawned *child
	options := ForkOptions{Entry: entry, ExecArgv: c.options.ExecArgv, Env: c.environment}
	if output := c.options.OnOutput; output != nil {
		options.OnOutput = func(stream string, chunk []byte) { output(address, stream, chunk) }
	}
	process, err := NewWorkerProcess(options, ProcessEvents{
		Control:    func(message FromWorker) { c.loop.Run(func() { c.control(record, spawned, message) }) },
		LinkLost:   func() { c.loop.Run(func() { c.linkLost(spawned) }) },
		LinkClosed: func() { c.loop.Run(func() { c.linkClosed(spawned) }) },
		Exited: func(exit Exit) {
			var release *WorkerProcess
			c.loop.Run(func() {
				c.exited(record, spawned, exit)
				if c.linger(spawned.process) {
					release = spawned.process
				}
			})
			if release != nil {
				release.release()
			}
		},
	})
	if err != nil {
		return nil, err
	}
	spawned = &child{
		process: process,
		status:  WorkerStarting,
		// A stop asked while its start ran (before this fork): the child's end is that stop (ERNDL-1293).
		stopping: startRec.stopAsked,
		started:  newOutcome[struct{}](),
		ready:    newOutcome[CrossedReport](),
		runs:     childRuns{kind: childRunsReading},
		gone:     make(chan struct{}),
	}
	startRec.child = spawned
	record.child = spawned
	c.state.refresh()
	c.watchIdle()
	return spawned, nil
}

// linger keeps process, whose exit was just told, while its output or its channel is still read (a process outside its tree
// holds it), for Close to release; those whose streams ended since are dropped. Pi has no such list: Node's handles of a
// child end with the server's process. A component that is closing keeps it only for Close to wait for its readers: the
// caller releases process (true), out of the section, as release tells the link's listener.
func (c *Workers) linger(process *WorkerProcess) (release bool) {
	c.lingering = slices.DeleteFunc(c.lingering, func(each *WorkerProcess) bool { return !each.stillRead() })
	if !process.stillRead() {
		return false
	}
	if c.isClosing() {
		c.released = append(c.released, process)
		return true
	}
	c.lingering = append(c.lingering, process)
	return false
}

// control is a control message of child. One that comes after child's exit (a process outside its tree holds its channel)
// is recorded on child like any other, as Pi's listener is the same closure before and after `exit`: it reaches neither the
// address's record, which no longer has child, nor a worker started after it.
func (c *Workers) control(record *routed, child *child, message FromWorker) {
	switch message.Kind {
	case FromWorkerStarted:
		child.started.resolve(struct{}{})
	case FromWorkerReady:
		child.status = WorkerRunning
		child.idle = message.Idle
		if message.Idle {
			child.idleSince = c.clock.Now()
		}
		child.runs = childRuns{kind: childRunsSaid, said: message.Runs}
		child.ready.resolve(*message.Report)
		if record.child == child {
			c.state.refresh()
		}
	case FromWorkerIdle:
		if message.Idle {
			if !child.idle {
				child.idle, child.idleSince = true, c.clock.Now()
			}
		} else {
			child.idle = false
		}
	case FromWorkerFatal:
		// Redacted by the child's `Redact`: public as it is.
		if child.cause == nil {
			public := *message.Error
			child.cause = &cause{err: uncrossed(public), public: &public}
		}
		child.started.reject(uncrossed(*message.Error))
		child.process.Kill()
	case FromWorkerReloaded, FromWorkerReloadFailed:
		child.runs = childRuns{kind: childRunsSaid, said: message.Runs}
		if child.reloaded != nil {
			child.reloaded(message)
		}
	}
}

// linkLost: this side closed child's link (the heartbeat, a protocol error): its child is stopped, its exit a lost link.
func (c *Workers) linkLost(child *child) {
	c.ended(child)
	if child.stopping {
		return
	}
	if child.cause == nil {
		child.cause = lostLink(child)
	}
	c.shutdown(child)
	c.state.refresh()
}

// linkClosed: the child's side closed its link (it is exiting, or it closed its IPC and lives on): its reloads end; one
// that does not exit within the grace is killed, its exit a lost link unless a stop was asked by then (read when the
// grace ends: a stop asked after the close is that stop too) (ERNDL-1293).
func (c *Workers) linkClosed(child *child) {
	c.ended(child)
	if child.grace != nil {
		return
	}
	child.grace = c.timer(grace, func() {
		if !child.stopping && child.cause == nil {
			child.cause = lostLink(child)
		}
		child.process.Kill()
	})
}

// exited: child exited, its link closed before this was told (WorkerProcess): what it sent and was not handled yet is dropped
// and the calls it made are aborted, so a transaction of theirs not yet at its commit is refused. Its waiters end now; its
// exit is published (left) once the commits queued in the server's store before now settled (the only changes of its calls that
// can still land: a queued commit ignores its caller's abort). Until then the state still shows it, and its address's next
// start waits (child.gone).
func (c *Workers) exited(record *routed, child *child, exit Exit) {
	if child.grace != nil {
		child.grace.Stop()
	}
	// Read now: what its events recorded up to its exit.
	clean := child.stopping && child.cause == nil
	why := child.cause
	if why == nil {
		why = &cause{err: exitError(record.address, exit, child)}
	}
	public := publicExit(exit, child)
	if why.public != nil {
		public = *why.public
	}
	var failure *cause
	if !clean {
		failure = &cause{err: why.err, public: &public, killed: why.killed, lost: why.lost}
	}
	child.started.reject(uncrossed(public))
	child.ready.reject(uncrossed(public))
	c.ended(child)
	// A child a signal ended (SIGKILL) ran no exit hooks: its socket file would stay until the address's next start. Cleared
	// in the queue, like a start's clear; a failure here is the next start's to report (it clears again).
	if lock := child.lock; lock != "" && exit.Signal != nil {
		c.enqueue(record, func() (struct{}, error) {
			_, _ = ClearStaleLock(lock, chordctx.Background())
			return struct{}{}, nil
		})
	}
	// `(this.#store?.settled() ?? Promise.resolve()).then(...)` (workers.ts:683): `settled` never rejects, and a host without a store
	// waits for nothing (the publication is then in this section, where Pi's `then` continues in the next microtask: nothing of
	// this component runs in between).
	if c.store == nil {
		c.left(record, child, exit, failure)
		child.publish()
		return
	}
	settled := c.store.Settled()
	c.task(func() {
		<-settled
		c.loop.Run(func() {
			c.left(record, child, exit, failure)
			child.publish()
		})
	})
}

// publish closes gone, once for a child however many paths publish its exit (Pi's `gone` is a Promise, which settles once).
func (c *child) publish() { c.goneOnce.Do(func() { close(c.gone) }) }

// left publishes child's exit: a stop's exit (no failure) forgets it, as does a lost link the address recovers from
// (`worker_link_lost`: its holders' route resolves again, a start after this); any other is a crash that fails the address
// (`worker_exited` and `worker_failed` once, the full error and stderr tail for the app's logs only), except once the component
// closes. It runs in a section.
func (c *Workers) left(record *routed, child *child, exit Exit, failure *cause) {
	if record.child != child {
		return
	}
	record.child = nil
	if failure != nil && !c.isClosing() {
		if failure.lost && c.recovers(record) {
			c.options.OnError(WorkerLinkLostError{Address: record.address.Key, Error: failure.err})
		} else {
			// A failed start's kill is the component's own act (Opus's second recheck): only `worker_failed`.
			if !failure.killed {
				c.options.OnError(WorkerExitedError{Address: record.address.Key, Code: exit.Code, Signal: exit.Signal})
			}
			c.fail(record, *failure, child.process.StderrTail())
		}
	}
	c.state.refresh()
	c.forget(record)
}

// recovers is whether record recovers from its running child's lost link, recorded when it does: not within a minute of the
// last recovery, so a worker that loses every link fails instead of restarting in a loop. It runs in a section.
func (c *Workers) recovers(record *routed) bool {
	now := c.clock.Now()
	if record.recovered != nil && time.Duration(now-*record.recovered)*time.Millisecond < recoveryWindow {
		return false
	}
	record.recovered = &now
	return true
}

// ended: child's link is gone or it exited (the first of these): its outstanding reload and every one queued behind it
// settle, `stopped` when a stop asked for it, else failed.
func (c *Workers) ended(child *child) {
	if child.ended != nil {
		return
	}
	if child.stopping && child.cause == nil {
		child.ended = &ended{stopped: true}
	} else {
		child.ended = &ended{err: data.NewChordError(data.ChordErrorInit{Code: data.CodeUnavailable, Message: "worker: its link is gone"}, nil)}
	}
	if child.reloaded != nil {
		child.reloaded(FromWorker{Kind: FromWorkerReloadFailed, Error: &CrossedError{Message: "worker: its link is gone"}})
	}
}

// fail fails record with why (`worker_failed` once, with the full error and stderrTail). It runs in a section.
func (c *Workers) fail(record *routed, why cause, stderrTail string) {
	record.failure = &failure{err: *why.public, at: c.clock.Now()}
	c.options.OnError(WorkerFailedError{Address: record.address.Key, Error: why.err, StderrTail: stderrTail})
	c.state.refresh()
}

// failLocked is fail from outside a section; it returns the public error a start fails with.
func (c *Workers) failLocked(record *routed, why cause, stderrTail string) error {
	c.loop.Run(func() { c.fail(record, why, stderrTail) })
	return uncrossed(*why.public)
}

// stopMarked is a stop whose suspension marked startRec, at its turn (after the start settled and the route answered
// it). A refused link runs the stop; otherwise the route took the link (suspension lifted for a holder) or the start
// ended before its link, so the stop is dropped and the mark cleared (ERNDL-1293, D120, D131).
func (c *Workers) stopMarked(record *routed, startRec *starting) error {
	// Wait until the route has decided whether to take or refuse startRec's link (if start succeeded), matching Pi's
	// single-event-loop microtask ordering where route.#completed runs before the queued #stopMarked turn.
	select {
	case <-startRec.routeDecided:
	case <-c.closingCtx.Done():
		return c.stop(record)
	}
	var refused bool
	c.loop.Run(func() {
		refused = startRec.refused
		if !refused && startRec.child != nil {
			startRec.child.stopping = false
		}
	})
	if refused {
		return c.stop(record)
	}
	return nil
}

// stop is a stop: `shutdown`, the grace, then the tree killed; it returns once its exit was published (`gone`).
func (c *Workers) stop(record *routed) error {
	var exited <-chan struct{}
	c.loop.Run(func() {
		child := record.child
		if child == nil {
			return
		}
		child.stopping = true
		c.shutdown(child)
		c.state.refresh()
		exited = child.gone
	})
	if exited != nil {
		<-exited
	}
	return nil
}

// shutdown asks child to shut down and kills its tree after the grace.
func (c *Workers) shutdown(child *child) {
	child.status = WorkerStopping
	child.process.Send(ToWorker{Kind: ToWorkerShutdown})
	if child.grace != nil {
		child.grace.Stop()
	}
	child.grace = c.timer(grace, func() { child.process.Kill() })
}

// watchIdle starts the idle check (every second) while any worker exists. It runs in a section.
func (c *Workers) watchIdle() {
	if c.idleTimer != nil {
		return
	}
	var arm func()
	arm = func() {
		c.idleTimer = c.timer(idleCheck, func() {
			c.idleTimer = nil
			if c.checkIdle() {
				arm()
			}
		})
	}
	arm()
}

// checkIdle queues a stop for every worker idle since `IdleMs`; it reports whether any worker is left.
func (c *Workers) checkIdle() bool {
	idleFor := c.idleFor()
	now := c.clock.Now()
	workers := 0
	for _, key := range slices.Clone(c.order) {
		record := c.addresses[key]
		child := record.child
		if child == nil {
			continue
		}
		workers++
		if child.idleStop || child.status != WorkerRunning {
			continue
		}
		if !child.idle || time.Duration(now-child.idleSince)*time.Millisecond < idleFor {
			continue
		}
		child.idleStop = true
		enqueue(c, record, func() (struct{}, error) { return struct{}{}, c.idleStop(record, child) }, nil)
	}
	return workers > 0
}

// idleStop is an idle stop when it runs: only if child is still the address's and still idle (a hold may have come since).
func (c *Workers) idleStop(record *routed, child *child) error {
	var skip bool
	c.loop.Run(func() {
		child.idleStop = false
		if record.child != child || !child.idle {
			skip = true
			return
		}
		if time.Duration(c.clock.Now()-child.idleSince)*time.Millisecond < c.idleFor() {
			skip = true
		}
	})
	if skip {
		return nil
	}
	return c.stop(record)
}

// idleFor is how long a worker idles before it is stopped.
func (c *Workers) idleFor() time.Duration {
	if c.options.IdleMs != nil {
		return c.options.IdleMs()
	}
	return defaultIdle
}

// Rollout is the rollout step (§4), for an app that ships the set itself (without a plugins component, p2's compiled-in
// plugins): scripts is the set as this rollout applied it (Pi reads `plugins.current(kind)` in the
// same synchronous section as the rollout's ship; the component hands it over); the
// failures recorded before it cleared and the held ones retried (listed once ready or failed); the set shipped to every
// worker whose last applied set differs, in parallel. ctx's abort ends only this wait: the entries still waiting are listed
// with its error.
type rolloutTarget struct {
	child    *child
	starting *starting
}

func targetOf(record *routed) *rolloutTarget {
	if record.child != nil {
		if record.child.status == WorkerStopping {
			return nil
		}
		return &rolloutTarget{child: record.child}
	}
	if record.starting != nil && record.starting.hasScripts {
		return &rolloutTarget{starting: record.starting}
	}
	return nil
}

func endedEntry(hostName string, e *ended) plugins.RolloutHost {
	if e.stopped {
		return plugins.RolloutHost{Kind: plugins.RolloutStopped, Host: hostName}
	}
	return plugins.RolloutHost{Kind: plugins.RolloutFailed, Host: hostName, Error: e.err}
}

func (c *Workers) Rollout(scripts []plugins.PluginScript, ctx context.Context) ([]plugins.RolloutHost, error) {
	type entry struct {
		host  string
		entry *outcome[*plugins.RolloutHost]
	}
	var entries []entry
	// Collect addresses with failures (either immediately recoverable or waiting on an unwinding failing start)
	// and non-recovered active/starting targets.
	type failedItem struct {
		record  *routed
		failing *starting
	}
	var failed []failedItem
	recovered := map[*routed]bool{}
	c.loop.Run(func() {
		for _, name := range slices.Clone(c.order) {
			record := c.addresses[name]
			if record == nil || record.failure == nil {
				continue
			}
			recovered[record] = true
			failed = append(failed, failedItem{record: record, failing: record.starting})
		}
	})
	for _, item := range failed {
		if item.failing == nil {
			if e := c.recover(item.record, scripts); e != nil {
				entries = append(entries, entry{item.record.address.Key, e})
			}
		} else {
			entries = append(entries, entry{item.record.address.Key, c.recoverAfter(item.record, item.failing, scripts)})
		}
	}
	c.loop.Run(func() {
		for _, name := range slices.Clone(c.order) {
			record := c.addresses[name]
			if record == nil || recovered[record] {
				continue
			}
			target := targetOf(record)
			if target == nil {
				continue
			}
			entries = append(entries, entry{record.address.Key, c.turn(record, target, scripts)})
		}
	})
	hosts := make([]plugins.RolloutHost, 0, len(entries))
	for _, each := range entries {
		if hostEntry := boundedOptional(each.host, each.entry, ctx); hostEntry != nil {
			hosts = append(hosts, *hostEntry)
		}
	}
	return hosts, nil
}

// recover clears record's failure and recovers it: the start the route resolves loads scripts (D150).
func (c *Workers) recover(record *routed, scripts []plugins.PluginScript) *outcome[*plugins.RolloutHost] {
	c.loop.Run(func() {
		record.failure = nil
		c.state.refresh()
		record.recovering = scripts
		record.hasRecovering = true
	})
	c.route.Recover(record.address)
	var started *outcome[host.ResolvedLink]
	c.loop.Run(func() {
		record.recovering = nil
		record.hasRecovering = false
		if record.starting != nil {
			started = record.starting.started
		} else {
			c.forget(record)
		}
	})
	if started == nil {
		return nil
	}
	return c.retried(record, started)
}

// recoverAfter waits for failing's start (and route rejection) to settle before recovering record, or taking a turn
// if another rollout recovered it meanwhile (ERNDL-1296).
func (c *Workers) recoverAfter(record *routed, failing *starting, scripts []plugins.PluginScript) *outcome[*plugins.RolloutHost] {
	result := newOutcome[*plugins.RolloutHost]()
	c.task(func() {
		_, _ = failing.started.wait()
		<-failing.routeDecided
		var hasFailure bool
		var target *rolloutTarget
		c.loop.Run(func() {
			hasFailure = record.failure != nil
			if !hasFailure {
				target = targetOf(record)
			}
		})
		var next *outcome[*plugins.RolloutHost]
		if hasFailure {
			next = c.recover(record, scripts)
		} else if target != nil {
			c.loop.Run(func() { next = c.turn(record, target, scripts) })
		}
		if next == nil {
			result.resolve(nil)
			return
		}
		val, err := next.wait()
		if err != nil {
			result.reject(err)
			return
		}
		result.resolve(val)
	})
	return result
}

// retried is a retried address's entry: its start's load report once ready, or its error.
func (c *Workers) retried(record *routed, started *outcome[host.ResolvedLink]) *outcome[*plugins.RolloutHost] {
	entry := newOutcome[*plugins.RolloutHost]()
	hostName := record.address.Key
	c.task(func() {
		if _, err := started.wait(); err != nil {
			h := plugins.RolloutHost{Kind: plugins.RolloutFailed, Host: hostName, Error: unrejected(err)}
			entry.resolve(&h)
			return
		}
		var ready *outcome[CrossedReport]
		c.loop.Run(func() {
			if record.child != nil {
				ready = record.child.ready
			}
		})
		if ready == nil {
			h := plugins.RolloutHost{Kind: plugins.RolloutFailed, Host: hostName, Error: errors.New("worker: exited")}
			entry.resolve(&h)
			return
		}
		report, err := ready.wait()
		if err != nil {
			h := plugins.RolloutHost{Kind: plugins.RolloutFailed, Host: hostName, Error: err}
			entry.resolve(&h)
			return
		}
		h := plugins.RolloutHost{Kind: plugins.RolloutReloaded, Host: hostName, Report: uncrossedReport(report)}
		entry.resolve(&h)
	})
	return entry
}

// turn reserves record's next rollout turn in arrival order; must be called in a section (ERNDL-1296).
func (c *Workers) turn(record *routed, target *rolloutTarget, scripts []plugins.PluginScript) *outcome[*plugins.RolloutHost] {
	result := newOutcome[*plugins.RolloutHost]()
	previous := record.turns
	next := make(chan struct{})
	record.turns = next
	hostName := record.address.Key
	c.task(func() {
		defer close(next)
		<-previous
		result.resolve(c.decide(hostName, target, scripts))
	})
	return result
}

// decide runs at this address's rollout turn: ships scripts only if the worker does not already run them (ERNDL-1296, D144/D164).
func (c *Workers) decide(hostName string, target *rolloutTarget, scripts []plugins.PluginScript) *plugins.RolloutHost {
	var ch *child
	if target.starting != nil {
		if _, err := target.starting.started.wait(); err != nil {
			h := plugins.RolloutHost{Kind: plugins.RolloutFailed, Host: hostName, Error: unrejected(err)}
			return &h
		}
		c.loop.Run(func() { ch = target.starting.child })
	} else {
		ch = target.child
	}
	var reading bool
	var started *outcome[struct{}]
	c.loop.Run(func() {
		reading = ch.runs.kind == childRunsReading
		started = ch.started
	})
	if reading {
		if _, err := started.wait(); err != nil {
			var end *ended
			c.loop.Run(func() { end = ch.ended })
			if end == nil {
				h := plugins.RolloutHost{Kind: plugins.RolloutFailed, Host: hostName, Error: err}
				return &h
			}
		}
	}
	var (
		endedState *ended
		already    bool
		shipped    *outcome[plugins.RolloutHost]
	)
	c.loop.Run(func() {
		if ch.ended != nil {
			endedState = ch.ended
			return
		}
		if runsSet(ch.runs, scripts) {
			already = true
			return
		}
		shipped = newOutcome[plugins.RolloutHost]()
		ch.reloaded = func(reply FromWorker) {
			ch.reloaded = nil
			switch {
			case reply.Kind == FromWorkerReloaded:
				shipped.resolve(plugins.RolloutHost{Kind: plugins.RolloutReloaded, Host: hostName, Report: uncrossedReport(*reply.Report)})
			case ch.ended != nil:
				shipped.resolve(endedEntry(hostName, ch.ended))
			default:
				shipped.resolve(plugins.RolloutHost{Kind: plugins.RolloutFailed, Host: hostName, Error: uncrossed(*reply.Error)})
			}
		}
		ch.process.Send(ToWorker{Kind: ToWorkerReload, Scripts: scripts})
	})
	if endedState != nil {
		h := endedEntry(hostName, endedState)
		return &h
	}
	if already {
		return nil
	}
	res, _ := shipped.wait()
	return &res
}

// closed is what new starts reject with once the component closes.
func closed() error {
	return data.NewChordError(data.ChordErrorInit{Code: data.CodeReleased, Reason: data.ReasonClosed, Message: "workers: closed"}, nil)
}

// linkLostPublic is the public error of a running worker's lost link that fails its address (a second one within the window).
var linkLostPublic = CrossedError{Message: "worker lost its link", Code: "unavailable"}

// lostLink is the cause of child's lost link (the heartbeat, a protocol error, its own close of its link) while it lives:
// after `ready`, one its address may recover from; before it, a failed start.
func lostLink(child *child) *cause {
	err := errors.New("worker: link lost")
	if child.status == WorkerRunning {
		public := linkLostPublic
		return &cause{err: err, public: &public, lost: true}
	}
	public := startFailed
	return &cause{err: err, public: &public}
}

// exitError is the full error of an exit nobody asked for (the app's logs).
func exitError(address contracts.Address, exit Exit, child *child) error {
	how := fmt.Sprintf("code %s", codeText(exit.Code))
	if exit.Signal != nil {
		how = "signal " + *exit.Signal
	}
	when := "exited"
	if child.status == WorkerStarting {
		when = "exited before it was ready"
	}
	return data.NewChordError(data.ChordErrorInit{Code: data.CodeUnavailable, Message: fmt.Sprintf("worker %s: %s (%s)", address.Key, when, how)}, nil)
}

// codeText is a JavaScript number's text, or `null`.
func codeText(code *int) string {
	if code == nil {
		return "null"
	}
	return fmt.Sprint(*code)
}

// publicExit is the public error of an exit: a start that failed, or the exit's code or signal.
func publicExit(exit Exit, child *child) CrossedError {
	if child.status == WorkerStarting {
		return startFailed
	}
	how := "code " + codeText(exit.Code)
	if exit.Signal != nil {
		how = *exit.Signal
	}
	return CrossedError{Message: fmt.Sprintf("worker exited (%s)", how), Code: "unavailable"}
}

// startingOf records a start message's script digests and failed builds (ERNDL-1296).
func startingOf(scripts []plugins.PluginScript) childRuns {
	digests := make(Runs, len(scripts))
	failed := map[*model.BuiltFacet]struct{}{}
	for i := range scripts {
		script := &scripts[i]
		if script.Built.Kind == model.BuiltFacetScript {
			digests[script.Plugin.Name] = script.Built.Digest
		} else {
			failed[&script.Built] = struct{}{}
		}
	}
	return childRuns{kind: childRunsStarting, digests: digests, failed: failed}
}

func runsSet(runs childRuns, scripts []plugins.PluginScript) bool {
	switch runs.kind {
	case childRunsSaid:
		return runsAll(runs.said, scripts)
	case childRunsStarting:
		return sameStart(runs.digests, runs.failed, scripts)
	default:
		return false
	}
}

func sameStart(digests Runs, failed map[*model.BuiltFacet]struct{}, scripts []plugins.PluginScript) bool {
	if len(digests)+len(failed) != len(scripts) {
		return false
	}
	for i := range scripts {
		script := &scripts[i]
		if script.Built.Kind == model.BuiltFacetScript {
			if d, ok := digests[script.Plugin.Name]; !ok || d != script.Built.Digest {
				return false
			}
		} else {
			if _, ok := failed[&script.Built]; !ok {
				// Compare by plugin + error list when BuiltFacet values were copied across slice values.
				found := false
				for f := range failed {
					if f.Plugin == script.Built.Plugin && f.Facet == script.Built.Facet && slices.Equal(f.Errors, script.Built.Errors) {
						found = true
						break
					}
				}
				if !found {
					return false
				}
			}
		}
	}
	return true
}

func runsAll(runs Runs, scripts []plugins.PluginScript) bool {
	if len(runs) != len(scripts) {
		return false
	}
	for _, script := range scripts {
		if script.Built.Kind != model.BuiltFacetScript {
			return false
		}
		if d, ok := runs[script.Plugin.Name]; !ok || d != script.Built.Digest {
			return false
		}
	}
	return true
}

// boundedOptional is entry (nil: nothing shipped), or host listed with the abort's error once ctx aborts first.
func boundedOptional(hostName string, entry *outcome[*plugins.RolloutHost], ctx context.Context) *plugins.RolloutHost {
	result, err := entry.await(ctx)
	if err != nil {
		h := plugins.RolloutHost{Kind: plugins.RolloutFailed, Host: hostName, Error: err}
		return &h
	}
	return result
}

// workersState is the workers' state: a JSON watchable of every address's WorkerState, published once per microtask turn.
type workersState struct {
	state.Source
	component *Workers
	value     delta.JsonValue
	scheduled bool
}

var _ state.SourceImpl = (*workersState)(nil)

func newWorkersState(component *Workers, batch *state.Batch) *workersState {
	s := &workersState{component: component}
	s.Init(batch, s)
	return s
}

// Value is the state as JSON: plain statuses, numbers and crossed errors.
func (s *workersState) Value() (delta.JsonValue, error) {
	var value delta.JsonValue
	s.component.loop.Run(func() {
		if s.value == nil {
			s.value = stateOf(s.component)
		}
		value = s.value
	})
	return value, nil
}

// Deliver gives the watches the state as it is now, as one frame from whatever they had.
func (s *workersState) Deliver(ctx context.Context) error {
	value, _ := s.Value()
	s.Publish(value, []delta.Op{{"r", value}}, false, ctx)
	return nil
}

// refresh: something changed: published with the turn's other changes while someone watches or derives from it.
func (s *workersState) refresh() {
	s.value = nil
	if s.scheduled || (!s.Watched() && s.DependentSet().Len() == 0) {
		return
	}
	s.scheduled = true
	s.component.loop.Queue(func() {
		s.scheduled = false
		// The adoption returns no error, and Within returns only an adoption's.
		_ = s.Batch().Within(func() error {
			s.Changed()
			return nil
		}, chordctx.Background())
	})
}

// stateOf is every address's state: its child's, or its failure; none for an address with neither.
func stateOf(component *Workers) delta.JsonValue {
	result := delta.NewJsonObject(len(component.order))
	for _, key := range component.order {
		record := component.addresses[key]
		switch {
		case record.failure != nil:
			result.Set(key, delta.JsonObjectOf("status", string(WorkerFailed), "error", record.failure.err.json(), "at", float64(record.failure.at)))
		case record.child != nil:
			process := record.child.process
			entry := delta.JsonObjectOf("status", string(record.child.status), "pid", float64(process.Pid), "startedAt", float64(process.StartedAt))
			if incarnation := record.child.incarnation; incarnation != "" {
				entry.Set("incarnation", incarnation)
			}
			result.Set(key, entry)
		}
	}
	return result
}
