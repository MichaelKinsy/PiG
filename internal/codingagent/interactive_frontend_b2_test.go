package codingagent

import (
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/extensions/sdk/frontend"
	"github.com/MichaelKinsy/PiG/tui"
)

type b2FrontendSession struct {
	mu      sync.Mutex
	opts    frontend.StructuredTranscriptOptions
	nodes   map[string]frontend.Node
	formCh  chan frontend.FormCard
	sentFrm bool
}

func (s *b2FrontendSession) StructuredTranscript() frontend.StructuredTranscriptOptions {
	return s.opts
}

func (s *b2FrontendSession) InputReady()             {}
func (s *b2FrontendSession) Columns() (int, int)     { return 0, 0 }
func (s *b2FrontendSession) HandleInput(string) bool { return false }
func (s *b2FrontendSession) Suspend()                {}
func (s *b2FrontendSession) Resume()                 {}
func (s *b2FrontendSession) Close() error            { return nil }

func (s *b2FrontendSession) Apply(f frontend.Frame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nodes == nil {
		s.nodes = map[string]frontend.Node{}
	}
	for _, op := range f.Ops {
		switch op.Kind {
		case frontend.Insert, frontend.Update:
			s.nodes[op.ID] = op.Node
			if fc, ok := op.Node.(frontend.FormCard); ok && !s.sentFrm && s.formCh != nil {
				s.sentFrm = true
				s.formCh <- fc
			}
		case frontend.Remove:
			delete(s.nodes, op.ID)
		}
	}
	return nil
}

func TestInterruptFromFrontendAbortsActiveAndIsNoopWhenIdle(t *testing.T) {
	aborted := false
	m := &InteractiveMode{
		isIdle: true,
		editor: tui.NewEditor(),
		abortFn: func() {
			aborted = true
		},
	}
	m.editor.SetText("draft text")

	// When idle, interruptFromFrontend is a no-op and preserves draft text.
	if m.interruptFromFrontend() {
		t.Fatal("interruptFromFrontend returned true while idle")
	}
	if aborted {
		t.Fatal("abortFn called while idle")
	}
	if got := m.editor.Text(); got != "draft text" {
		t.Fatalf("editor draft changed while idle: %q", got)
	}

	// Running bash command is cancelled even when idle.
	bashCancelled := false
	m.bashCancel = func() { bashCancelled = true }
	if !m.interruptFromFrontend() || !bashCancelled {
		t.Fatalf("bash interrupt failed: bashCancelled=%v", bashCancelled)
	}
	m.bashCancel = nil

	// Active turn triggers abortRun.
	m.isIdle = false
	m.runCtx = t.Context()
	if !m.interruptFromFrontend() || !aborted {
		t.Fatalf("active turn interrupt failed: aborted=%v", aborted)
	}
}

func TestInlineFormCardResolvesViaFrontendAndUnmountsCleanly(t *testing.T) {
	formCh := make(chan frontend.FormCard, 1)
	sess := &b2FrontendSession{
		opts:   frontend.StructuredTranscriptOptions{FormCards: true},
		formCh: formCh,
	}
	surf := tui.NewTuiSurfaceWithSize(sess, 80, 24, nil)
	chat := tui.NewContainer()
	surf.SetLayout(chat, nil)
	surf.Start()

	m := &InteractiveMode{
		chatContainer: chat,
		surface:       surf,
		tuiInst:       surf,
		runCtx:        t.Context(),
		uiTaskCh:      make(chan func(), 16),
	}
	stopMain := make(chan struct{})
	defer close(stopMain)
	go func() {
		for {
			select {
			case fn := <-m.uiTaskCh:
				fn()
			case <-stopMain:
				return
			}
		}
	}()

	ui := &ExtUIContext{m: m}
	done := make(chan extension.FormDialogResponse, 1)
	go func() {
		resp, err := ui.FormDialog(t.Context(), extension.FormDialogRequest{
			Title:  "Pick store",
			Inline: true,
			Sections: []extension.FormSection{{
				Fields: []extension.FormField{{
					ID:    "store",
					Kind:  "radio",
					Label: "Store",
					Options: []extension.FormOption{
						{Value: "sqlite", Label: "SQLite"},
					},
				}},
			}},
		})
		if err != nil {
			t.Errorf("FormDialog: %v", err)
		}
		done <- resp
	}()

	deadline := time.After(5 * time.Second)
	var card frontend.FormCard
	for {
		m.runOnMain(t.Context(), func() { surf.Render() })
		select {
		case card = <-formCh:
			goto mounted
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatal("timed out waiting for FormCard node")
		}
	}
mounted:
	if card.Title != "Pick store" || len(card.Sections) != 1 {
		t.Fatalf("mounted FormCard = %+v", card)
	}
	m.runOnMain(t.Context(), func() {
		m.resolveFrontendForm(frontend.FormSubmit{
			FormID:    card.FormID,
			Submitted: true,
			Values:    map[string]any{"store": "sqlite"},
			Notes:     map[string]string{"store": "local file"},
		})
		surf.Render()
	})

	resp := <-done
	if !resp.Submitted || resp.Values["store"] != "sqlite" || resp.Notes["store"] != "local file" {
		t.Fatalf("FormDialog response = %+v", resp)
	}
	if chat.ChildCount() != 0 {
		t.Fatalf("FormCardComponent not removed after resolve: chat children = %d", chat.ChildCount())
	}
}
