// Shell process execution shared by the bash and powershell tools and user
// bash.
//
// Mirrors upstream core/tools/bash.ts BashOperations and
// createLocalShellOperations. internal/childwait applies utils/child-process.ts
// waitForChildProcess for the post-exit stdio grace.
package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/childwait"
	"github.com/MichaelKinsy/PiG/internal/nodespawn"
)

// BashOperationsExecOptions, BashOperationsResult and BashOperations are the
// public extension contract (coding/extension), so an extension's operations
// plug straight into the shell tools and user bash.
type (
	BashOperationsExecOptions = extension.BashOperationsExecOptions
	BashOperationsResult      = extension.BashOperationsResult
	BashOperations            = extension.BashOperations
)

// errBashAborted mirrors upstream's `new Error("aborted")`.
var errBashAborted = errors.New("aborted")

// maxBashTimeoutMs mirrors upstream MAX_TIMEOUT_MS.
const maxBashTimeoutMs = 2_147_483_647

// maxBashTimeoutSeconds mirrors upstream MAX_TIMEOUT_SECONDS.
const maxBashTimeoutSeconds = maxBashTimeoutMs / 1000.0

// resolveTimeoutMs mirrors upstream resolveTimeoutMs.
func resolveTimeoutMs(timeout *float64) (time.Duration, bool, error) {
	if timeout == nil {
		return 0, false, nil
	}
	if math.IsNaN(*timeout) || math.IsInf(*timeout, 0) || *timeout <= 0 {
		return 0, false, errors.New("Invalid timeout: must be a finite number of seconds")
	}
	timeoutMs := *timeout * 1000
	if timeoutMs > maxBashTimeoutMs {
		return 0, false, errors.New("Invalid timeout: maximum is " + jsNumber(maxBashTimeoutSeconds) + " seconds")
	}
	return time.Duration(timeoutMs * float64(time.Millisecond)), true, nil
}

// LocalShellOperations mirrors upstream createLocalShellOperations(shellName,
// resolveShellConfig), with PowerShell's command wrapper
// (createLocalPowerShellOperations) as an optional hook.
type LocalShellOperations struct {
	ShellName    string
	ResolveShell func() (ShellConfig, error)
	// WrapCommand, when set, rewrites the command for the shell ResolveShell returned. The shell is resolved before the timeout and the abort are
	// checked (createLocalPowerShellOperations calls getPowerShellConfig first), so a missing shell is the error.
	WrapCommand func(command string, shell ShellConfig) string
	// BinDir is prepended to PATH when the caller passes no environment
	// (upstream getShellEnv's getBinDir).
	BinDir string
}

// LocalBashOptions is createLocalBashOperations' `{ shellPath?: string }` (bash.ts:174). BinDir is the directory getShellEnv prepends to PATH
// (config.ts getBinDir); Pi reads it from its process-wide agent directory, so Go carries it with the options.
type LocalBashOptions struct {
	// ShellPath selects the shell; empty resolves the platform default (shell.ts getShellConfig). A path that does not exist fails the command.
	ShellPath string
	BinDir    string
}

// CreateLocalBashOperations is upstream createLocalBashOperations(options?): local execution through getShellConfig(options.shellPath),
// resolved when a command runs. nil options select the default shell.
func CreateLocalBashOperations(options *LocalBashOptions) *LocalShellOperations {
	var resolved LocalBashOptions
	if options != nil {
		resolved = *options
	}
	return &LocalShellOperations{
		ShellName:    "bash",
		BinDir:       resolved.BinDir,
		ResolveShell: func() (ShellConfig, error) { return GetShellConfig(resolved.ShellPath) },
	}
}

// Exec runs command through the resolved shell, streaming output to
// opts.OnData, and waits for the shell (not its background descendants).
// The chunk OnData receives is lent for the call: the pipe reader reads
// into one buffer, so a consumer copies what it keeps, as the bash tool's
// accumulator and the user-bash executor do.
func (o *LocalShellOperations) Exec(ctx context.Context, command, cwd string, opts BashOperationsExecOptions) (BashOperationsResult, error) {
	var shell ShellConfig
	resolved := false
	if o.WrapCommand != nil {
		var err error
		if shell, err = o.ResolveShell(); err != nil {
			return BashOperationsResult{}, err
		}
		resolved = true
		command = o.WrapCommand(command, shell)
	}
	timeout, hasTimeout, err := resolveTimeoutMs(opts.Timeout)
	if err != nil {
		return BashOperationsResult{}, err
	}
	if ctx.Err() != nil {
		return BashOperationsResult{}, errBashAborted
	}
	if !resolved {
		if shell, err = o.ResolveShell(); err != nil {
			return BashOperationsResult{}, err
		}
	}
	if _, err := os.Stat(cwd); err != nil {
		return BashOperationsResult{}, fmt.Errorf("Working directory does not exist: %s\nCannot execute %s commands.", cwd, o.ShellName)
	}
	env := opts.Env
	if env == nil {
		env = GetShellEnv(o.BinDir)
	}

	transport := shell.CommandTransport
	if transport == "" {
		transport = "argv"
	}
	commandFromStdin := transport == "stdin"
	args := append([]string{}, shell.Args...)
	if transport == "argv" {
		args = append(args, command)
	}
	if transport == "env" {
		prefix := ShellCommandEnvVar + "="
		updated := make([]string, 0, len(env)+1)
		for _, entry := range env {
			if !strings.HasPrefix(entry, prefix) {
				updated = append(updated, entry)
			}
		}
		updated = append(updated, prefix+command)
		env = updated
	}
	//nolint:gosec // G204 (class d): the bash tool sink: the resolved shell with its -c (or stdin/env) transport on the command the model proposes, exactly like Pi's bash.ts; the user's shellPath setting picks the shell.
	cmd := exec.Command(shell.Path, args...)
	cmd.Dir = cwd
	// Upstream passes env as the spawn's env option.
	nodespawn.SetEnv(cmd, env)
	// The shell writes straight into an OS pipe (no exec copy goroutine), so
	// Wait returns when the shell exits even if a background descendant still
	// holds the write end. childwait then applies upstream's grace.
	// pig divergence (D631): Pi's bash tool spawns the shell with stdio pipes (bash.ts:129), which libuv makes socket pairs. This is a pipe: a command
	// can open it again through /dev/stdout or /dev/stderr, which a socket refuses (ENXIO), and a write after the reader closed raises SIGPIPE at once.
	pr, pw, err := childwait.NewPipe()
	if err != nil {
		return BashOperationsResult{}, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw
	var stdinWrite *os.File
	if commandFromStdin {
		var stdinRead *os.File
		if stdinRead, stdinWrite, err = os.Pipe(); err != nil {
			_ = pw.Close()
			_ = pr.Close()
			return BashOperationsResult{}, err
		}
		cmd.Stdin = stdinRead
	}
	// Own session and process group, so abort and timeout reap descendants and the shell has no controlling terminal (upstream spawns detached on
	// non-win32 and kills the tree).
	setProcessGroup(cmd)
	// Upstream spawns with windowsHide: true and stdio
	// [commandFromStdin ? "pipe" : "ignore", "pipe", "pipe"].
	stdin := nodespawn.Ignore
	if commandFromStdin {
		stdin = nodespawn.Pipe
	}
	nodespawn.HideWindow(cmd, stdin, nodespawn.Pipe, nodespawn.Pipe)
	// Upstream starts the shell with Node's spawn, which finds it with libuv's
	// search on Windows. The shell must receive that command line byte for
	// byte: Git Bash parses it with MSYS2 rules, not the C runtime's.
	nodespawn.SetProgram(cmd)
	nodespawn.SetCommandLine(cmd)
	// Start closes the child's ends of the pipes.
	if err := startTrackedShell(cmd); err != nil {
		_ = pr.Close()
		if stdinWrite != nil {
			_ = stdinWrite.Close()
		}
		return BashOperationsResult{}, &shellSpawnError{path: shell.Path, cause: err}
	}
	defer releaseProcessGroup(cmd.Process)
	defer UntrackDetachedChild(cmd.Process)
	// os/exec copies a reader to the child's stdin the same way, and Wait
	// waits for that copy.
	var input sync.WaitGroup
	if stdinWrite != nil {
		input.Go(func() {
			// A write error means that the shell stopped reading.
			_, _ = stdinWrite.WriteString(command)
			_ = stdinWrite.Close()
		})
	}

	//portlint:allow clock the shell's run time is wall time, not the update scheduler's throttle; shellUpdateTime is that scheduler's clock, which tests freeze and count to prove no scheduler ran
	startedAt := time.Now()
	var (
		killOnce sync.Once
		timedOut bool
		timeMu   sync.Mutex
		// shellExitedAfter is set once the shell exited; a negative value means it is still running.
		shellExitedAfter = time.Duration(-1)
		// exitedBeforeDeadline is shellExitedAfter as it stood when the deadline hit.
		exitedBeforeDeadline = time.Duration(-1)
	)
	kill := func() { killOnce.Do(func() { _ = killProcessGroup(cmd.Process) }) }
	var timer <-chan time.Time
	if hasTimeout {
		var stopTimer func()
		timer, stopTimer = newTimeoutTimer(timeout)
		defer stopTimer()
	}
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			kill()
		case <-timer:
			timeMu.Lock()
			timedOut = true
			exitedBeforeDeadline = shellExitedAfter
			timeMu.Unlock()
			kill()
		case <-stopWatch:
		}
	}()

	pipes := childwait.Start([]*os.File{pr}, func(_ int, chunk []byte) {
		if opts.OnData != nil {
			opts.OnData(chunk)
		}
	}, testStdioHooks())

	waitErr := cmd.Wait()
	timeMu.Lock()
	shellExitedAfter = time.Since(startedAt)
	timeMu.Unlock()
	input.Wait()
	pipes.Wait(func() bool { return processGroupMayHoldOutput(cmd.Process) })
	close(stopWatch)
	<-watchDone

	if ctx.Err() != nil {
		return BashOperationsResult{}, errBashAborted
	}
	timeMu.Lock()
	didTimeOut := timedOut
	exitedBefore := exitedBeforeDeadline
	timeMu.Unlock()
	var exitErr *exec.ExitError
	if !didTimeOut && waitErr != nil && !errors.As(waitErr, &exitErr) {
		return BashOperationsResult{}, waitErr
	}
	code := shellExitCode(cmd.ProcessState)
	if didTimeOut {
		timeoutErr := &ShellTimeoutError{Timeout: jsNumber(*opts.Timeout)}
		if exitedBefore >= 0 {
			timeoutErr.ShellExit = &ShellExit{ExitCode: code, AfterSeconds: math.Round(float64(exitedBefore.Milliseconds())/100) / 10}
		}
		return BashOperationsResult{}, timeoutErr
	}
	return BashOperationsResult{ExitCode: &code}, nil
}

// ShellExit is the shell's own result when it exited before the timeout hit.
type ShellExit struct {
	ExitCode     int
	AfterSeconds float64
}

// ShellTimeoutError is the local shell backend's timeout. Its message keeps
// the `timeout:<seconds>` form custom operations return. ShellExit is set when
// the shell exited before the deadline, so the tool was only still waiting
// because background processes kept writing to the inherited pipes (Pi #11613).
type ShellTimeoutError struct {
	Timeout   string
	ShellExit *ShellExit
}

func (e *ShellTimeoutError) Error() string { return "timeout:" + e.Timeout }

// shellSpawnError preserves the spawn errno with Node's user-visible message.
type shellSpawnError struct {
	path  string
	cause error
}

func (e *shellSpawnError) Error() string { return nodespawn.SpawnMessage(e.path, e.cause) }
func (e *shellSpawnError) Unwrap() error { return e.cause }

// Is reports a shell that os/exec could not find as fs.ErrNotExist.
func (e *shellSpawnError) Is(target error) bool {
	return target == fs.ErrNotExist && e.notFound()
}

// notFound reports that os/exec found no executable file for the shell. It
// reports a missing one as exec.ErrNotFound; libuv reports the same spawn as
// ENOENT.
func (e *shellSpawnError) notFound() bool { return errors.Is(e.cause, exec.ErrNotFound) }

// startTrackedShell starts the shell, attaches it to its process group and tracks it. A shell that is started but
// not yet tracked would survive KillTrackedDetachedChildren, so the kill waits for the spawn to finish tracking. The
// deferred unlock keeps a panic here from blocking the crash handler's kill forever.
func startTrackedShell(cmd *exec.Cmd) error {
	trackedDetachedChildren.spawning.RLock()
	defer trackedDetachedChildren.spawning.RUnlock()
	if err := nodespawn.Start(cmd); err != nil {
		return err
	}
	attachProcessGroup(cmd.Process)
	if testHookAfterShellStart != nil {
		testHookAfterShellStart()
	}
	TrackDetachedChild(cmd.Process)
	return nil
}

// Test hooks that order the reader, the shell's exit, the grace and the kill without
// sleeps. Nil outside tests.
var (
	testHookBeforeStdioRead   func()
	testHookStdioGraceExpired func()
	testHookAfterShellStart   func()
)

// stdioGraceTimer replaces the wall-clock grace of a command's pipes; it runs once the shell has exited, as Wait begins. It is atomic because the seam is
// set from a test while other tests in the process run commands. Nil outside tests.
var stdioGraceTimer atomic.Pointer[func() childwait.IdleTimer]

// SetStdioGraceTimerForTest replaces the wall-clock timer that measures the grace Pi's waitForChildProcess and childwait.Wait allow a descendant that holds the
// pipes after the shell has exited (EXIT_STDIO_GRACE_MS, 100 ms), so a test decides when the grace elapses instead of racing a writer against host load, as Pi's
// own #5303 test does with virtual time. It returns the function that restores the previous timer. It is for tests only; a process that never calls it runs
// the wall-clock grace.
func SetStdioGraceTimerForTest(timer func() childwait.IdleTimer) (restore func()) {
	previous := stdioGraceTimer.Swap(&timer)
	return func() { stdioGraceTimer.Store(previous) }
}

// testStdioHooks is nil outside tests, so a command's pipes carry no hooks.
func testStdioHooks() *childwait.Hooks {
	var graceTimer func() childwait.IdleTimer
	if timer := stdioGraceTimer.Load(); timer != nil {
		graceTimer = *timer
	}
	if testHookBeforeStdioRead == nil && testHookStdioGraceExpired == nil && graceTimer == nil {
		return nil
	}
	return &childwait.Hooks{BeforeRead: testHookBeforeStdioRead, GraceExpired: testHookStdioGraceExpired, GraceTimer: graceTimer}
}

// testHookTimeoutTimer replaces the wall-clock timer that arms a command's timeout, so a test can fire the timeout once the command has done
// what the test needs: Pi arms its timeout as a delay after the spawn, which a machine too loaded to start the shell in time overruns before
// the command has run. It returns the channel the timeout arrives on and the function that stops the timer. Nil outside tests.
var testHookTimeoutTimer func(timeout time.Duration) (<-chan time.Time, func())

func newTimeoutTimer(timeout time.Duration) (<-chan time.Time, func()) {
	if testHookTimeoutTimer != nil {
		return testHookTimeoutTimer(timeout)
	}
	t := time.NewTimer(timeout)
	return t.C, func() { t.Stop() }
}
