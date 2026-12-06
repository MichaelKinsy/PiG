// SPDX-License-Identifier: MIT

package codingagent

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
	"github.com/MichaelKinsy/PiG/tui"
)

// TestFinishInteractiveShutdownDoesNotDeadlockOnSyncHostUICalls verifies that when
// finishInteractiveShutdown() runs on the owner loop (marking quitEntered and stopping
// uiTaskCh draining) and a session_shutdown handler invokes any synchronous host UI
// method from another goroutine (as subprocess extensions do over Conn), every call
// returns promptly without deadlocking. Regression test for issue #624.
func TestFinishInteractiveShutdownDoesNotDeadlockOnSyncHostUICalls(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	m := &InteractiveMode{
		tuiInst:  tui.NewWithOutput(io.Discard, 100, 40),
		editor:   tui.NewEditor(),
		uiTaskCh: make(chan func(), 64),
		runCtx:   ctx,
	}
	m.runEnded.begin()
	defer m.runEnded.end()
	ui := &ExtUIContext{m: m}

	// Mount a remote overlay via bindOverlayControls so overlay.Control uses the real
	// owner-loop path that queues onto uiTaskCh when called off the owner loop.
	overlay := ui.newRemoteOverlay(nil)
	overlay.endOnHide = true
	h := m.tuiInst.ShowOverlay(overlay, tui.OverlayOptions{})
	ui.bindOverlayControls(overlay, h, m.runOnOwner)

	// Register a session_shutdown handler exercising the full matrix of synchronous
	// host UI calls from another goroutine during emitQuitShutdownAfterStop.
	handlerDone := make(chan error, 1)
	var hideState extension.RemoteOverlayState
	m.newRunner = inproc.NewRunner([]extension.Extension{{
		Path: "probe",
		Handlers: map[string][]extension.HandlerFn{
			"session_shutdown": {func(...any) (any, error) {
				done := make(chan error, 1)
				go func() {
					var err error
					for _, tc := range []struct {
						action string
						hidden bool
					}{
						{"setHidden", true},
						{"focus", false},
						{"unfocus", false},
					} {
						st, err := overlay.Control(ctx, tc.action, tc.hidden, nil)
						if err != nil {
							done <- fmt.Errorf("overlay.Control(%q): %w", tc.action, err)
							return
						}
						if st.Visible || !st.Hidden {
							done <- fmt.Errorf("overlay.Control(%q) = %+v, want Hidden=true Visible=false", tc.action, st)
							return
						}
					}
					hideState, err = overlay.Control(ctx, "hide", false, nil)
					if err != nil {
						done <- fmt.Errorf("overlay.Control(hide): %w", err)
						return
					}
					if _, _, ok := ui.ShowRemoteOverlay(extension.RemoteOverlayOptions{Overlay: true}, nil); ok {
						done <- fmt.Errorf("ShowRemoteOverlay succeeded after quitEntered")
						return
					}
					if _, err = ui.HideTopOverlay(ctx); err != nil {
						done <- fmt.Errorf("HideTopOverlay: %w", err)
						return
					}
					if _, err = ui.SetRemoteFocus(ctx, extension.RemoteOverlayFocusTarget{Editor: true}); err != nil {
						done <- fmt.Errorf("SetRemoteFocus: %w", err)
						return
					}
					ui.PasteToEditor("!")
					ui.SetEditorText("bye")
					ui.SetTitle("closing")
					ui.SetStatus("ext", "bye")
					ui.SetWidget("ext", []string{"bye"}, nil)
					done <- nil
				}()
				select {
				case err := <-done:
					handlerDone <- err
				case <-time.After(1 * time.Second):
					handlerDone <- context.DeadlineExceeded
				}
				return nil, nil
			}},
		},
	}}, t.TempDir())

	// Run finishInteractiveShutdown on a dedicated goroutine acting as the owner loop
	// (no loop drains uiTaskCh once finishInteractiveShutdown begins).
	shutdownDone := make(chan error, 1)
	go func() {
		defer m.enterOwnerLoop()()
		shutdownDone <- m.finishInteractiveShutdown()
	}()

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("finishInteractiveShutdown returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("finishInteractiveShutdown deadlocked waiting on session_shutdown sync host UI calls")
	}

	select {
	case err := <-handlerDone:
		if err != nil {
			t.Fatalf("session_shutdown sync host UI calls failed: %v", err)
		}
	default:
		t.Fatal("session_shutdown handler did not complete")
	}

	if hideState.Visible || !hideState.Hidden {
		t.Fatalf("Control(\"hide\") during quit shutdown = %+v, want Visible=false Hidden=true", hideState)
	}
	if !overlay.Done() {
		t.Fatal("expected endOnHide overlay to be closed after Control(\"hide\") during quit shutdown")
	}
}
