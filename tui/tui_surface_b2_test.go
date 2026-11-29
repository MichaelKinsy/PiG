package tui

import (
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/extensions/sdk/frontend"
)

type structuredTestSession struct {
	opts   frontend.StructuredTranscriptOptions
	frames []frontend.Frame
	nodes  map[string]frontend.Node
}

func (s *structuredTestSession) StructuredTranscript() frontend.StructuredTranscriptOptions {
	return s.opts
}

func (s *structuredTestSession) InputReady()             {}
func (s *structuredTestSession) Columns() (int, int)     { return 0, 0 }
func (s *structuredTestSession) HandleInput(string) bool { return false }
func (s *structuredTestSession) Suspend()                {}
func (s *structuredTestSession) Resume()                 {}
func (s *structuredTestSession) Close() error            { return nil }

func (s *structuredTestSession) Apply(f frontend.Frame) error {
	s.frames = append(s.frames, f)
	if s.nodes == nil {
		s.nodes = map[string]frontend.Node{}
	}
	for _, op := range f.Ops {
		switch op.Kind {
		case frontend.Insert, frontend.Update:
			s.nodes[op.ID] = op.Node
		case frontend.Remove:
			delete(s.nodes, op.ID)
		}
	}
	return nil
}

func TestTuiSurfaceStructuredTranscriptPrimitives(t *testing.T) {
	ts := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	t.Run("toasts and notice spacer suppression opt-in", func(t *testing.T) {
		sess := &structuredTestSession{opts: frontend.StructuredTranscriptOptions{Toasts: true}}
		surf := NewTuiSurfaceWithSize(sess, 80, 24, nil)
		renderOnlyWhenAsked(surf)
		doc := NewContainer()
		doc.Add(NewNoticeSpacer(1))
		doc.Add(NewNoticeText(frontend.ToastWarning, "extension", func() string { return "disk low" }, func() string { return "Warning: disk low" }, 1, 0))
		surf.SetLayout(doc, nil)
		surf.Start()
		surf.Render()

		if len(sess.nodes) != 1 {
			t.Fatalf("main nodes = %d, want 1 (NoticeSpacer suppressed): %+v", len(sess.nodes), sess.nodes)
		}
		for _, node := range sess.nodes {
			toast, ok := node.(frontend.Toast)
			if !ok {
				t.Fatalf("node = %T, want frontend.Toast", node)
			}
			if toast.Level != frontend.ToastWarning || toast.Text != "disk low" || toast.Source != "extension" || len(toast.Lines) == 0 {
				t.Fatalf("toast = %+v", toast)
			}
		}
	})

	t.Run("default non-structured session keeps flat Lines and spacer", func(t *testing.T) {
		sess := &structuredTestSession{opts: frontend.StructuredTranscriptOptions{}}
		surf := NewTuiSurfaceWithSize(sess, 80, 24, nil)
		renderOnlyWhenAsked(surf)
		doc := NewContainer()
		doc.Add(NewNoticeSpacer(1))
		doc.Add(NewNoticeText(frontend.ToastInfo, "host", func() string { return "saved" }, func() string { return "saved" }, 1, 0))
		surf.SetLayout(doc, nil)
		surf.Start()
		surf.Render()

		if len(sess.nodes) != 2 {
			t.Fatalf("flat mode nodes = %d, want 2 (spacer + Lines): %+v", len(sess.nodes), sess.nodes)
		}
		for _, node := range sess.nodes {
			if _, ok := node.(frontend.Lines); !ok {
				t.Fatalf("flat mode node = %T, want frontend.Lines", node)
			}
		}
	})

	t.Run("assistant turn groups thinking+markdown, tool-only empty turn, metadata and usage", func(t *testing.T) {
		sess := &structuredTestSession{opts: frontend.StructuredTranscriptOptions{AssistantTurns: true}}
		surf := NewTuiSurfaceWithSize(sess, 80, 24, nil)
		renderOnlyWhenAsked(surf)
		doc := NewContainer()

		user := NewUserMessageComponent("hi", nil, 1, nil, "u-1", ts.Format(time.RFC3339))
		doc.Add(user)

		asst := NewAssistantMessageComponent(&AssistantMessage{
			Content: []AssistantContentBlock{
				{Type: "thinking", Thinking: "plan"},
				{Type: "text", Text: "answer"},
			},
		}, false, nil, "", nil, nil, "a-1", ts.Format(time.RFC3339))
		asst.SetTurnUsage(&frontend.TurnUsage{Input: 100, Output: 50, Cost: 0.01, Duration: 2 * time.Second})
		doc.Add(asst)

		toolOnly := NewAssistantMessageComponent(&AssistantMessage{}, false, nil, "", nil, nil, "a-2", ts.Format(time.RFC3339))
		toolOnly.SetHasToolCalls(true)
		doc.Add(toolOnly)

		surf.SetLayout(doc, nil)
		surf.Start()
		surf.Render()

		var sawUser bool
		var turns []frontend.AssistantTurn
		for _, node := range sess.nodes {
			switch n := node.(type) {
			case frontend.MarkdownText:
				if n.Role == frontend.RoleUser && n.MessageID == "u-1" && n.Timestamp.Equal(ts) {
					sawUser = true
				}
			case frontend.AssistantTurn:
				turns = append(turns, n)
			}
		}
		if !sawUser {
			t.Fatalf("missing user MarkdownText with MessageID/Timestamp in %+v", sess.nodes)
		}
		if len(turns) != 2 {
			t.Fatalf("assistant turns = %d, want 2 (content turn + tool-only empty turn): %+v", len(turns), turns)
		}
		var sawContent, sawEmpty bool
		for _, turn := range turns {
			switch turn.MessageID {
			case "a-1":
				if len(turn.Parts) != 2 || turn.Parts[0].Thinking == nil || turn.Parts[0].Thinking.Text != "plan" ||
					turn.Parts[1].Markdown == nil || turn.Parts[1].Markdown.Text != "answer" ||
					turn.TurnUsage == nil || turn.TurnUsage.Output != 50 || !turn.Timestamp.Equal(ts) {
					t.Fatalf("a-1 turn = %+v", turn)
				}
				sawContent = true
			case "a-2":
				if len(turn.Parts) != 0 {
					t.Fatalf("tool-only turn parts = %+v, want empty", turn.Parts)
				}
				sawEmpty = true
			}
		}
		if !sawContent || !sawEmpty {
			t.Fatalf("sawContent=%v sawEmpty=%v turns=%+v", sawContent, sawEmpty, turns)
		}
	})

	t.Run("form card mounts in RegionMain and SupportsFormCards reports opt-in", func(t *testing.T) {
		sess := &structuredTestSession{opts: frontend.StructuredTranscriptOptions{FormCards: true}}
		surf := NewTuiSurfaceWithSize(sess, 80, 24, nil)
		renderOnlyWhenAsked(surf)
		if !surf.SupportsFormCards() {
			t.Fatal("SupportsFormCards = false, want true")
		}
		doc := NewContainer()
		doc.Add(NewFormCardComponent(frontend.FormCard{
			FormID: "form-1",
			Title:  "Confirm deploy",
			Sections: []frontend.FormSection{{
				Fields: []frontend.FormField{{ID: "env", Kind: "radio", Label: "Env"}},
			}},
		}))
		surf.SetLayout(doc, nil)
		surf.Start()
		surf.Render()

		var saw bool
		for _, node := range sess.nodes {
			if fc, ok := node.(frontend.FormCard); ok && fc.FormID == "form-1" && fc.Title == "Confirm deploy" {
				saw = true
			}
		}
		if !saw {
			t.Fatalf("FormCard not emitted: %+v", sess.nodes)
		}
	})
}
