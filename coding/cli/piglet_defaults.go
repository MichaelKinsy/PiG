package cli

import (
	"os"
	"slices"

	"github.com/MichaelKinsy/PiG/coding/piglet"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/tui"
)

func pigletBaseSettingsDefaults(p *piglet.Piglet) *codingagent.Settings {
	if p == nil || p.Settings == nil {
		return nil
	}
	sd := p.Settings
	var out codingagent.Settings
	changed := false
	if sd.QuietStartup != nil {
		switch v := sd.QuietStartup.(type) {
		case bool:
			if v {
				out.QuietStartup = codingagent.QuietStartupTrue
			} else {
				out.QuietStartup = codingagent.QuietStartupFalse
			}
			changed = true
		case string:
			if v == "header" {
				out.QuietStartup = codingagent.QuietStartupHeader
				changed = true
			}
		}
	}
	if sd.TuiMode != "" {
		out.TuiMode = sd.TuiMode
		changed = true
	}
	if sd.Theme != "" {
		out.Theme = sd.Theme
		changed = true
	}
	if sd.Markdown != nil && sd.Markdown.CodeBlockIndent != nil {
		indent := *sd.Markdown.CodeBlockIndent
		out.Markdown = &codingagent.MarkdownSettings{CodeBlockIndent: &indent}
		changed = true
	}
	if !changed {
		return nil
	}
	return &out
}

func pigletBundledThemes(p *piglet.Piglet) []tui.BundledTheme {
	if p == nil || len(p.Themes) == 0 {
		return nil
	}
	resolved, _ := piglet.ResolveThemes(p)
	byName := make(map[string]string, len(resolved))
	for _, r := range resolved {
		byName[r.Entry.Name] = r.Path
	}
	var out []tui.BundledTheme
	for _, th := range p.Themes {
		if th.Content != "" {
			out = append(out, tui.BundledTheme{Name: th.Name, JSON: []byte(th.Content)})
			continue
		}
		if path := byName[th.Name]; path != "" {
			if data, err := os.ReadFile(path); err == nil {
				out = append(out, tui.BundledTheme{Name: th.Name, JSON: data, Path: path})
			}
		}
	}
	return out
}

func pigletKeybindingDefaults(p *piglet.Piglet) map[string][]codingagent.KeyID {
	if p == nil || len(p.Keybindings) == 0 {
		return nil
	}
	out := make(map[string][]codingagent.KeyID, len(p.Keybindings))
	for action, keys := range p.Keybindings {
		out[action] = slices.Clone(keys)
	}
	return out
}
