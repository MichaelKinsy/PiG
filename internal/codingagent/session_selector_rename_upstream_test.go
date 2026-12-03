package codingagent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/tui"
)

func TestUpstreamSessionSelectorRename(t *testing.T) {
	for _, tc := range []struct {
		name string
		show bool
		site int
	}{
		// .upstream/v0.87.1/packages/coding-agent/test/session-selector-rename.test.ts:41
		{"shows rename hint in interactive /resume picker configuration", true, 41},
		// .upstream/v0.87.1/packages/coding-agent/test/session-selector-rename.test.ts:60
		{"does not show rename hint in --resume picker configuration", false, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := []SessionInfo{{Path: "/tmp/a.jsonl", ID: "a", Created: time.UnixMilli(0), Modified: time.UnixMilli(0), MessageCount: 1, FirstMessage: "hello", AllMessagesText: "hello"}}
			sel := newLoadedSessionSelector(func() ([]SessionInfo, error) { return sessions, nil }, func() ([]SessionInfo, error) { return nil, nil }, nil, nil, "", sessionSelectorInputBindings(t))
			sel.showRenameHint = tc.show
			output := strings.Join(sel.Render(120), "\n")
			for _, part := range []string{"ctrl+r", "rename"} {
				if strings.Contains(output, part) != tc.show {
					t.Fatalf("show=%v output=%q", tc.show, output)
				}
			}
			renameCaseRecord(t, tc.site, tc.name)
		})
	}
	// .upstream/v0.87.1/packages/coding-agent/test/session-selector-rename.test.ts:79
	t.Run("enters rename mode on Ctrl+R and submits with Enter", func(t *testing.T) {
		sessions := []SessionInfo{{Path: "/tmp/a.jsonl", ID: "a", Name: "Old", Created: time.UnixMilli(0), Modified: time.UnixMilli(0), MessageCount: 1, FirstMessage: "hello", AllMessagesText: "hello"}}
		var calls [][2]string
		sel := newLoadedSessionSelector(func() ([]SessionInfo, error) { return sessions, nil }, func() ([]SessionInfo, error) { return nil, nil }, func(path, name string) error { calls = append(calls, [2]string{path, name}); return nil }, nil, "", sessionSelectorInputBindings(t))
		sel.HandleInput("\x1b[114;5u")
		output := strings.Join(sel.Render(120), "\n")
		if !strings.Contains(output, "Rename Session") || strings.Contains(output, "Resume Session") {
			t.Fatalf("rename output=%q", output)
		}
		sel.HandleInput("X")
		sel.HandleInput("\r")
		if len(calls) != 1 || calls[0] != ([2]string{sessions[0].Path, "OldX"}) { // input.ts:70 (Pi #12677)
			t.Fatalf("rename calls=%q", calls)
		}
		renameCaseRecord(t, 79, "enters rename mode on Ctrl+R and submits with Enter")
	})
	// .upstream/v1.7.0/packages/coding-agent/test/session-selector-rename.test.ts:112
	t.Run("names the key that submits the rename", func(t *testing.T) {
		sessions := []SessionInfo{{Path: "/tmp/a.jsonl", ID: "a", Created: time.UnixMilli(0), Modified: time.UnixMilli(0), MessageCount: 1, FirstMessage: "hello", AllMessagesText: "hello"}}
		previous := tui.GetTUIKeybindings()
		t.Cleanup(func() { tui.SetKeybindings(previous) })
		bindings := NewKeybindingsManagerFromBindings(map[string][]KeyID{"tui.input.submit": {"ctrl+s"}}, "")
		bindings.syncToTUI()
		sel := newLoadedSessionSelector(func() ([]SessionInfo, error) { return sessions, nil }, func() ([]SessionInfo, error) { return nil, nil }, func(string, string) error { return nil }, nil, "", bindings)
		sel.HandleInput("\x1b[114;5u")
		output := strings.Join(sel.Render(120), "\n")
		if !strings.Contains(output, "ctrl+s to save") {
			t.Fatalf("rename hint output=%q, want ctrl+s to save", output)
		}
		renameCaseRecord(t, 112, "names the key that submits the rename")
	})
	// .upstream/v1.7.0/packages/coding-agent/test/session-selector-rename.test.ts:132
	t.Run("keeps the renamed session selected when the reload starts with another session", func(t *testing.T) {
		TestUpstreamSessionSelectorKeepsTheRenamedSessionSelectedWhenTheReloadStartsWithAnotherSession(t)
		renameCaseRecord(t, 132, "keeps the renamed session selected when the reload starts with another session")
	})
}

func renameCaseRecord(t testing.TB, site int, name string) {
	t.Helper()
	record, err := json.Marshal([]any{site, name})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("SESSION_RENAME %s\n", record)
}
