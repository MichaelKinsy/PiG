package codingagent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
	"github.com/MichaelKinsy/PiG/tui"
)

func TestSettingsManagerBaseDefaultsPrecedenceAndNonPersistence(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()

	sm := NewSettingsManager(cwd, agentDir)
	empty := ""
	sm.SetBaseDefaults(&Settings{
		QuietStartup: QuietStartupTrue,
		TuiMode:      "regular",
		Theme:        "titanium",
		Markdown:     &MarkdownSettings{CodeBlockIndent: &empty},
	})
	got := sm.Get()
	if got.GetQuietStartup() != QuietStartupTrue || got.TuiMode != "regular" || got.Theme != "titanium" || got.Markdown == nil || got.Markdown.CodeBlockIndent == nil || *got.Markdown.CodeBlockIndent != "" {
		t.Fatalf("base defaults not applied: %+v", got)
	}

	// Global settings.json overrides base defaults.
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(`{"tuiMode":"fullscreen","theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sm.Reload()
	got = sm.Get()
	if got.TuiMode != "fullscreen" || got.Theme != "dark" || got.GetQuietStartup() != QuietStartupTrue {
		t.Fatalf("global override failed: %+v", got)
	}
	// Base defaults must never be written into global settings.json.
	if sm.GetGlobalSettings().GetQuietStartup() != QuietStartupFalse {
		t.Fatalf("base default leaked into global settings: %+v", sm.GetGlobalSettings())
	}
}

func TestKeybindingsPigletDefaultsAndExtensionActionRebinding(t *testing.T) {
	agentDir := t.TempDir()
	km := NewKeybindingsManager(agentDir)
	km.SetPigletDefaults(map[string][]KeyID{"todo.toggle": {"alt+t"}})

	called := make(chan struct{}, 1)
	runner := inproc.NewRunner([]extension.Extension{{
		Name: "todo",
		Path: "/ext/todo",
		Shortcuts: map[extension.KeyID]extension.ExtensionShortcut{
			"ctrl+t": {
				Shortcut:      "ctrl+t",
				Description:   "Toggle todos",
				Action:        "todo.toggle",
				Global:        true,
				ExtensionPath: "/ext/todo",
				Handler:       func(context.Context) error { called <- struct{}{}; return nil },
			},
		},
	}}, t.TempDir())

	m := &InteractiveMode{
		keybindings: km,
		newRunner:   runner,
		runCtx:      t.Context(),
	}
	m.setupExtensionShortcutListener(t.Context())
	if m.globalExtensionShortcutListener == nil {
		t.Fatal("globalExtensionShortcutListener not installed for Global shortcut")
	}
	// Default ctrl+t should NOT fire because Piglet rebound todo.toggle to alt+t.
	if m.extensionShortcutListener("\x14") {
		t.Fatal("old default ctrl+t should not match after Piglet action rebind")
	}
	if !m.globalExtensionShortcutListener("\x1bt") {
		t.Fatal("rebound alt+t did not match global shortcut")
	}
	<-called

	// User keybindings.json wins over Piglet defaults.
	km.SetUserBindings(map[string][]KeyID{"todo.toggle": {"alt+x"}})
	keys, ok := km.ResolveExtensionActionKeys("todo.toggle")
	if !ok || !slices.Equal(keys, []KeyID{"alt+x"}) {
		t.Fatalf("user override failed: keys=%v ok=%v", keys, ok)
	}
}

func TestLoadThemeFromBytesRegistersWithoutDisk(t *testing.T) {
	themeJSON := []byte(`{
		"name": "titanium-test",
		"vars": {"fg": "#c0caf5", "accent": "#7aa2f7"},
		"colors": {
			"accent": "accent", "border": "fg", "borderAccent": "accent", "borderMuted": "fg",
			"success": "fg", "error": "fg", "warning": "fg", "muted": "fg", "dim": "fg", "text": "fg",
			"thinkingText": "fg", "selectedBg": "#1a1b26", "userMessageBg": "#1a1b26", "userMessageText": "fg",
			"customMessageBg": "#1a1b26", "customMessageText": "fg", "customMessageLabel": "accent",
			"toolPendingBg": "#1a1b26", "toolSuccessBg": "#1a1b26", "toolErrorBg": "#1a1b26",
			"toolTitle": "accent", "toolOutput": "fg", "mdHeading": "accent", "mdLink": "accent",
			"mdLinkUrl": "fg", "mdCode": "fg", "mdCodeBlock": "fg", "mdCodeBlockBorder": "fg",
			"mdQuote": "fg", "mdQuoteBorder": "fg", "mdHr": "fg", "mdListBullet": "accent",
			"toolDiffAdded": "fg", "toolDiffRemoved": "fg", "toolDiffContext": "fg",
			"syntaxComment": "fg", "syntaxKeyword": "accent", "syntaxFunction": "accent",
			"syntaxVariable": "fg", "syntaxString": "fg", "syntaxNumber": "fg", "syntaxType": "accent",
			"syntaxOperator": "fg", "syntaxPunctuation": "fg", "thinkingOff": "fg", "thinkingMinimal": "fg",
			"thinkingLow": "fg", "thinkingMedium": "fg", "thinkingHigh": "fg", "thinkingXhigh": "fg",
			"bashMode": "accent"
		}
	}`)
	th, err := tui.LoadThemeFromBytes(themeJSON, "titanium-test", tui.TerminalColorModeTrueColor)
	if err != nil {
		t.Fatalf("LoadThemeFromBytes: %v", err)
	}
	if th.Name != "titanium-test" {
		t.Fatalf("theme.Name = %q, want titanium-test", th.Name)
	}
}
