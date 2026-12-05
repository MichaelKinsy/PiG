package codingagent

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
	"github.com/MichaelKinsy/PiG/tui"
)

type upstreamShutdownRenderer struct {
	*tui.TuiMainScreen
	order *[]string
}

func (r *upstreamShutdownRenderer) Stop() { r.StopWithOptions(tui.StopOptions{}) }

func (r *upstreamShutdownRenderer) StopWithOptions(options tui.StopOptions) {
	*r.order = append(*r.order, "stop")
	r.TuiMainScreen.StopWithOptions(options)
}

func upstreamShutdownMode(t *testing.T, order *[]string, persisted bool) *InteractiveMode {
	t.Helper()
	runner := inproc.NewRunner([]extension.Extension{{Path: "cleanup", Handlers: map[string][]extension.HandlerFn{
		"session_shutdown": {func(...any) (any, error) { *order = append(*order, "dispose"); return nil, nil }},
	}}}, t.TempDir())
	m := &InteractiveMode{newRunner: runner, tuiInst: &upstreamShutdownRenderer{TuiMainScreen: tui.NewWithOutput(io.Discard, 80, 24), order: order}}
	m.rawDrain = func() error { *order = append(*order, "drainInput"); return nil }
	m.rawRestore = func() {}
	if persisted {
		session, err := tempSessionMgr(t).Create("test-session", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := session.AppendMessage(mkAssistantMsg("finished")); err != nil {
			t.Fatal(err)
		}
		// Mirror upstream 5080-signal-shutdown-extension-cleanup.test.ts (Pi 9063e9d1f0): default storage (customSessionDir == "") with file in sessionDir.
		session.customSessionDir = ""
		m.opts.SessionHandle = &recordingCompactHandle{inner: session}
	}
	return m
}

func TestSignalShutdownJoinsCleanupBeforeOwnerTeardown(t *testing.T) {
	var order []string
	m := upstreamShutdownMode(t, &order, false)
	started, release := make(chan struct{}), make(chan struct{})
	m.newRunner = inproc.NewRunner([]extension.Extension{{Path: "cleanup", Handlers: map[string][]extension.HandlerFn{
		"session_shutdown": {func(...any) (any, error) {
			close(started)
			<-release
			order = append(order, "dispose")
			return nil, nil
		}},
	}}}, t.TempDir())
	signalDone := make(chan struct{})
	go func() { m.ShutdownFromSignal(); close(signalDone) }()
	<-started
	ownerDone := make(chan error, 1)
	go func() { ownerDone <- m.finishInteractiveShutdown() }()
	var ownerErr error
	early := false
	select {
	case ownerErr = <-ownerDone:
		early = true
		t.Errorf("teardown returned before cleanup: %v", ownerErr)
	default:
	}
	close(release)
	<-signalDone
	if !early {
		ownerErr = <-ownerDone
	}
	if ownerErr != nil {
		t.Fatal(ownerErr)
	}
	if want := []string{"dispose", "drainInput", "stop"}; !slices.Equal(order, want) {
		t.Fatalf("order=%v; want %v", order, want)
	}
}

func TestUpstreamSignalShutdownExtensionCleanup(t *testing.T) {
	// .upstream/v0.87.1/packages/coding-agent/test/suite/regressions/5080-signal-shutdown-extension-cleanup.test.ts:110
	t.Run("signal-triggered shutdown emits session_shutdown before terminal writes", func(t *testing.T) {
		var order []string
		m := upstreamShutdownMode(t, &order, false)
		m.ShutdownFromSignal()
		// Run's deferred teardown follows signal cleanup; it must not precede it.
		m.stopInteractiveTui()
		if want := []string{"dispose", "drainInput", "stop"}; !slices.Equal(order, want) {
			t.Fatalf("order=%v; want %v", order, want)
		}
		if !m.signalShutdownDone.Load() {
			t.Fatal("shutdown did not retain its entered state")
		}
		if os.Getenv("PIG_PT_SHUTDOWN_PROBE") == "1" {
			fmt.Println("SHUTDOWN_ORDER signal " + strings.Join(order, ","))
		}
	})
	// .upstream/v0.87.1/packages/coding-agent/test/suite/regressions/5080-signal-shutdown-extension-cleanup.test.ts:123
	t.Run("interactive quit stops the TUI before emitting session_shutdown", func(t *testing.T) {
		var order []string
		m := upstreamShutdownMode(t, &order, false)
		m.requestShutdown()
		if err := runShutdownInputLoop(t, m, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
		if want := []string{"drainInput", "stop", "dispose"}; !slices.Equal(order, want) {
			t.Fatalf("order=%v; want %v", order, want)
		}
		if os.Getenv("PIG_PT_SHUTDOWN_PROBE") == "1" {
			fmt.Println("SHUTDOWN_ORDER interactive " + strings.Join(order, ","))
		}
	})
	// .upstream/v0.87.1/packages/coding-agent/test/suite/regressions/5080-signal-shutdown-extension-cleanup.test.ts:135
	t.Run("interactive quit prints a resume hint for persisted sessions", func(t *testing.T) {
		t.Setenv(ENV_AGENT_DIR, "")
		setStdoutTTY(t, true)
		// The upstream test expects chalk.dim at its own chalk level; FORCE_COLOR pins that level to 1 here.
		t.Setenv("FORCE_COLOR", "1")
		var order []string
		m := upstreamShutdownMode(t, &order, true)
		output := captureStdout(t, func() {
			m.requestShutdown()
			if err := runShutdownInputLoop(t, m, strings.NewReader("")); err != nil {
				t.Fatal(err)
			}
		})
		if want := []string{"drainInput", "stop", "dispose"}; !slices.Equal(order, want) {
			t.Fatalf("order=%v; want %v", order, want)
		}
		if want := "\x1b[2mTo resume this session:\x1b[22m\npig --session test-session\n"; output != want {
			t.Fatalf("output=%q; want %q", output, want)
		}
	})
	// .upstream/v0.87.1/packages/coding-agent/test/suite/regressions/5080-signal-shutdown-extension-cleanup.test.ts:154
	t.Run("signal-triggered shutdown does not print a resume hint", func(t *testing.T) {
		setStdoutTTY(t, true)
		var order []string
		m := upstreamShutdownMode(t, &order, true)
		output := captureStdout(t, func() { m.ShutdownFromSignal(); m.stopInteractiveTui() })
		if strings.Contains(output, "To resume this session:") {
			t.Fatalf("signal wrote resume hint: %q", output)
		}
	})
	// upstream: packages/coding-agent/src/modes/interactive/interactive-mode.ts:310
	t.Run("interactive quit does not print a resume hint to non-TTY stdout", func(t *testing.T) {
		var order []string
		m := upstreamShutdownMode(t, &order, true)
		output := captureStdout(t, func() {
			if stdoutIsTTY() {
				t.Fatal("stdout pipe must not be a terminal")
			}
			m.requestShutdown()
			if err := runShutdownInputLoop(t, m, strings.NewReader("")); err != nil {
				t.Fatal(err)
			}
		})
		if output != "" {
			t.Fatalf("non-TTY output=%q; want empty", output)
		}
		if want := []string{"drainInput", "stop", "dispose"}; !slices.Equal(order, want) {
			t.Fatalf("order=%v; want %v", order, want)
		}
	})
	// .upstream/v0.87.1/packages/coding-agent/test/suite/regressions/5080-signal-shutdown-extension-cleanup.test.ts:172
	t.Run("re-entrant shutdown is a no-op", func(t *testing.T) {
		var order []string
		m := upstreamShutdownMode(t, &order, false)
		m.signalShutdownDone.Store(true)
		m.ShutdownFromSignal()
		if len(order) != 0 {
			t.Fatalf("reentrant shutdown performed work: %v", order)
		}
	})
}

// interactive-mode.ts:4516 writes `${chalk.dim("To resume this session:")}\n${resumeCommand}\n` (#12237, Pi 63dec2621); at chalk level 0 (FORCE_COLOR=0, --no-color, TERM=dumb,
// an unknown TERM) chalk.dim returns the text unchanged. PiG always wrote the dim codes.
func TestResumeHintIsPlainAtChalkLevelZero(t *testing.T) {
	t.Setenv(ENV_AGENT_DIR, "")
	setStdoutTTY(t, true)
	t.Setenv("FORCE_COLOR", "0")
	var order []string
	m := upstreamShutdownMode(t, &order, true)
	output := captureStdout(t, func() {
		m.requestShutdown()
		if err := runShutdownInputLoop(t, m, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
	})
	if want := "To resume this session:\npig --session test-session\n"; output != want {
		t.Fatalf("output=%q; want %q", output, want)
	}
}
