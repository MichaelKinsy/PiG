package codingagent

import (
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/tui"
)

// Issue #588: a native-SDK pass-through CustomEditor delegates handleInput and
// render to the host's base editor through ui.editor.base. Typing "/" must open
// the command autocomplete menu (both with the stock provider and with an
// extension autocomplete wrapper), render it in super.render, complete on Tab,
// and notify the delegated remote to re-render when an async provider publishes.
func TestDelegatedEditorOpensAndCompletesSlashAutocomplete(t *testing.T) {
	t.Run("stock command provider", func(t *testing.T) {
		m, _ := newCustomEditorDispatchMode(t)
		m.editor.Focused = true
		m.editor.SetAutocomplete(tui.NewCombinedProvider([]tui.SlashCommand{
			{Name: "hotkeys", Description: "Show keyboard shortcuts"},
			{Name: "model", Description: "Select model"},
		}, t.TempDir(), ""))
		fake := &fakeDelegatedEditor{}
		m.setRemoteEditor(fake)
		h := fake.host

		baseOp(t, h, "handleInput", map[string]string{"data": "/"})
		if open, _ := baseOp(t, h, "isShowingAutocomplete", nil)["value"].(bool); !open {
			t.Fatal("isShowingAutocomplete = false after typing /, want true")
		}
		rows, _ := baseOp(t, h, "render", map[string]int{"width": 60})["lines"].([]any)
		var joined strings.Builder
		for _, r := range rows {
			joined.WriteString(r.(string))
			joined.WriteByte('\n')
		}
		if !strings.Contains(joined.String(), "hotkeys") {
			t.Fatalf("super.render missing slash command menu: %q", joined.String())
		}

		// Typing "h" then Tab completes to "/hotkeys ".
		baseOp(t, h, "handleInput", map[string]string{"data": "h"})
		baseOp(t, h, "handleInput", map[string]string{"data": "\t"})
		if got := baseOp(t, h, "getText", nil)["text"]; got != "/hotkeys " {
			t.Fatalf("getText after /h + Tab = %v, want %q", got, "/hotkeys ")
		}
	})

	t.Run("wrapped extension autocomplete provider notifies delegated remote on async publish", func(t *testing.T) {
		m := autocompleteModeProbe(t)
		m.editor.Focused = true
		m.editor.SetAutocomplete(tui.NewCombinedProvider([]tui.SlashCommand{
			{Name: "hotkeys", Description: "Show keyboard shortcuts"},
			{Name: "model", Description: "Select model"},
		}, t.TempDir(), ""))
		fake := &fakeDelegatedEditor{}
		m.setRemoteEditor(fake)
		h := fake.host

		autocompleteOwnerCall(t, m, func() error { return (&ExtUIContext{m: m}).AddAutocompleteProvider(passThroughWrapper) })
		drainAutocompleteWork(t, m)

		configsBefore := len(fake.configs)
		baseOp(t, h, "handleInput", map[string]string{"data": "/"})
		pumpOwnerUntil(t, m, "delegated remote notified after async autocomplete publish", func() bool {
			open, _ := baseOp(t, h, "isShowingAutocomplete", nil)["value"].(bool)
			return open && len(fake.configs) > configsBefore
		})
		drainAutocompleteWork(t, m)

		rows, _ := baseOp(t, h, "render", map[string]int{"width": 60})["lines"].([]any)
		var joined strings.Builder
		for _, r := range rows {
			joined.WriteString(r.(string))
			joined.WriteByte('\n')
		}
		if !strings.Contains(joined.String(), "hotkeys") {
			t.Fatalf("wrapped provider super.render missing slash command menu: %q", joined.String())
		}
	})
}
