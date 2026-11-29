package piglet

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestPigletSettingsThemesKeybindingsAndBake(t *testing.T) {
	dir := t.TempDir()
	themeJSON := `{"name":"titanium","vars":{"accent":"#7aa2f7"},"colors":{"accent":"accent"}}`
	themePath := filepath.Join(dir, "titanium.json")
	if err := os.WriteFile(themePath, []byte(themeJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	raw := `name: omp-test
settings:
  quietStartup: true
  tuiMode: regular
  theme: titanium
  markdown:
    codeBlockIndent: ""
themes:
  - name: titanium
    origins:
      - local:./titanium.json
keybindings:
  todo.toggle:
    - ctrl+t
`
	pigletPath := filepath.Join(dir, "piglet.yaml")
	if err := os.WriteFile(pigletPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := Parse(pigletPath)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Settings == nil || p.Settings.TuiMode != "regular" || p.Settings.Theme != "titanium" {
		t.Fatalf("Settings = %+v", p.Settings)
	}
	if p.Settings.Markdown == nil || p.Settings.Markdown.CodeBlockIndent == nil || *p.Settings.Markdown.CodeBlockIndent != "" {
		t.Fatalf("Markdown = %+v", p.Settings.Markdown)
	}
	if !slices.Equal(p.Keybindings["todo.toggle"], []string{"ctrl+t"}) {
		t.Fatalf("Keybindings = %+v", p.Keybindings)
	}

	bakedBytes, err := Bake(p, dir)
	if err != nil {
		t.Fatalf("Bake: %v", err)
	}
	baked, err := ParseBytes(bakedBytes)
	if err != nil {
		t.Fatalf("ParseBytes(baked): %v", err)
	}
	if len(baked.Themes) != 1 || baked.Themes[0].Content != themeJSON || len(baked.Themes[0].Origins) != 0 {
		t.Fatalf("baked.Themes = %+v", baked.Themes)
	}
	if baked.Settings == nil || baked.Settings.Theme != "titanium" {
		t.Fatalf("baked.Settings = %+v", baked.Settings)
	}

	// Extends merges settings/keybindings and removes themes cleanly.
	childYAML := `name: omp-child
extends:
  source: local:./piglet.yaml
  remove:
    themes:
      - titanium
settings:
  tuiMode: fullscreen
keybindings:
  todo.toggle:
    - alt+t
`
	childPath := filepath.Join(dir, "child.yaml")
	if err := os.WriteFile(childPath, []byte(childYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	eff, err := ResolveEffective(childPath)
	if err != nil {
		t.Fatalf("ResolveEffective: %v", err)
	}
	if len(eff.Piglet.Themes) != 0 {
		t.Fatalf("removed theme still present: %+v", eff.Piglet.Themes)
	}
	if eff.Piglet.Settings == nil || eff.Piglet.Settings.TuiMode != "fullscreen" || eff.Piglet.Settings.Theme != "titanium" {
		t.Fatalf("merged settings = %+v", eff.Piglet.Settings)
	}
	if !slices.Equal(eff.Piglet.Keybindings["todo.toggle"], []string{"alt+t"}) {
		t.Fatalf("merged keybindings = %+v", eff.Piglet.Keybindings)
	}
}
