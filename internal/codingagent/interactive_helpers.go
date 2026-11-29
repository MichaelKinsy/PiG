package codingagent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
	"github.com/MichaelKinsy/PiG/coding/extension/host/invocation"
	"github.com/MichaelKinsy/PiG/extensions/sdk/frontend"
	"github.com/MichaelKinsy/PiG/internal/resolvepath"
	"github.com/MichaelKinsy/PiG/tui"
)

// ─── Helpers ──────────────────────────────────────────────────────────────────

// filterAllowedTools returns tools whose Name() is in allow. Other tools
// are dropped from the slice (so the LLM never sees them in schemas, and
// thus can't call them).
func filterAllowedTools(in []agent.AgentTool, allow map[string]struct{}) []agent.AgentTool {
	out := make([]agent.AgentTool, 0, len(in))
	for _, t := range in {
		if _, ok := allow[t.Name()]; ok {
			out = append(out, t)
		}
	}
	return out
}

// shortenPath returns a `~/foo` form for paths under $HOME, otherwise
// the path unchanged. Used in the interactive banner.
func shortenPath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	return resolvepath.ShortenHomePath(p, home)
}

// debugLog writes to pig-debug.log in the temporary directory when PIG_DEBUG is set. Used for
// diagnosing TUI event flow without polluting the alt-screen. The file is private to the user and is never reached
// through a symlink (openDebugLog); the shared temporary directory is writable by every local user.
func debugLog(format string, args ...any) {
	if os.Getenv("PIG_DEBUG") == "" {
		return
	}
	f, err := openDebugLog(filepath.Join(os.TempDir(), "pig-debug.log"))
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintf(f, "[%s] ", time.Now().Format("15:04:05.000"))
	_, _ = fmt.Fprintf(f, format+"\n", args...)
}

// showWarning appends a padded, theme-colored warning with Pi's textual prefix, then asks for a render as Pi's showWarning does (interactive-mode.ts:4812-4816).
func (m *InteractiveMode) showWarning(msg string) {
	m.showWarningFrom(msg, "host")
}

func (m *InteractiveMode) showWarningFrom(msg, source string) {
	m.appendNoticeBlock(themedToastNotice(frontend.ToastWarning, source, msg, "warning", "Warning: "+msg, 1))
	m.requestRenderPastHold()
}

// addTerminalInputListener registers a raw terminal input listener.
// Returns an unsubscribe function. Mirrors upstream
// addExtensionTerminalInputListener (interactive-mode.ts:1848-1858).
func (m *InteractiveMode) addTerminalInputListener(handler func(string) bool) func() {
	return m.addTerminalInputHandler(func(data string) extension.TerminalInputResult {
		return extension.TerminalInputResult{Consume: handler(data)}
	})
}

// addTerminalInputHandler registers a listener that may also rewrite the
// input, as upstream's TerminalInputHandler result `data` does.
func (m *InteractiveMode) addTerminalInputHandler(handler func(string) extension.TerminalInputResult) func() {
	return m.addTerminalInputListenerEntry(terminalInputListener{handler: handler})
}

// addTerminalInputListenerEntry appends listener in registration order and
// returns its unsubscribe function.
func (m *InteractiveMode) addTerminalInputListenerEntry(listener terminalInputListener) func() {
	m.terminalInputMu.Lock()
	m.terminalInputListenerID++
	id := m.terminalInputListenerID
	listener.id = id
	m.terminalInputListeners = append(m.terminalInputListeners, listener)
	m.terminalInputMu.Unlock()
	return func() {
		m.terminalInputMu.Lock()
		defer m.terminalInputMu.Unlock()
		for i, listener := range m.terminalInputListeners {
			if listener.id == id {
				m.terminalInputListeners = append(m.terminalInputListeners[:i], m.terminalInputListeners[i+1:]...)
				break
			}
		}
	}
}

// addKeyPressListener registers a built-in press-only shortcut. Raw extension listeners retain release events and can accept input during an awaited extension UI phase; a built-in shortcut does not enable early editor input.
func (m *InteractiveMode) addKeyPressListener(handler func(string) bool) func() {
	return m.addTerminalInputListenerEntry(terminalInputListener{builtin: true, handler: func(data string) extension.TerminalInputResult {
		if tui.IsKeyRelease(data) {
			return extension.TerminalInputResult{}
		}
		return extension.TerminalInputResult{Consume: handler(data)}
	}})
}

// setupExtensionShortcutListener binds extension shortcuts from the current
// runner to raw terminal input.
func (m *InteractiveMode) effectiveKeybindingsForShortcuts() tui.KeybindingsConfig {
	effective := m.keybindings.effectiveBindings()
	if m.keybindings == nil {
		return effective
	}
	var copied tui.KeybindingsConfig
	ensured := func() tui.KeybindingsConfig {
		if copied == nil {
			copied = make(tui.KeybindingsConfig, len(effective)+len(m.keybindings.pigletDefaults)+len(m.keybindings.userBindings))
			maps.Copy(copied, effective)
		}
		return copied
	}
	for action := range m.keybindings.pigletDefaults {
		if _, exists := effective[action]; !exists {
			if keys, ok := m.keybindings.ResolveExtensionActionKeys(action); ok {
				ensured()[action] = keys
			}
		}
	}
	for action := range m.keybindings.userBindings {
		if _, exists := effective[action]; !exists {
			if keys, ok := m.keybindings.ResolveExtensionActionKeys(action); ok {
				ensured()[action] = keys
			}
		}
	}
	if copied != nil {
		return copied
	}
	return effective
}

func (m *InteractiveMode) setupExtensionShortcutListener(ctx context.Context) {
	m.terminalInputMu.Lock()
	defer m.terminalInputMu.Unlock()
	m.extensionShortcutListener = nil
	m.globalExtensionShortcutListener = nil
	if m.newRunner == nil {
		return
	}
	shortcuts := m.newRunner.Shortcuts(m.effectiveKeybindingsForShortcuts())
	if len(shortcuts) == 0 {
		return
	}
	fire := func(entries []inproc.ShortcutEntry) func(string) bool {
		return func(data string) bool {
			for _, entry := range entries {
				if tui.MatchesKeyID(data, entry.Key) {
					go func() {
						if err := entry.Shortcut.Handler(ctx); err != nil {
							// pig divergence (D56): the lifecycle handler reports a failed subprocess connection once, including interrupted shortcuts.
							if _, owned := errors.AsType[*invocation.LifecycleError](err); owned {
								return
							}
							m.runOnMain(m.runCtx, func() {
								// upstream: interactive-mode.ts:2289-2291 reports a failed shortcut handler through showError.
								m.showError(fmt.Sprintf("Shortcut handler error: %v", err))
							})
						}
					}()
					return true
				}
			}
			return false
		}
	}
	m.extensionShortcutListener = fire(shortcuts)
	var globals []inproc.ShortcutEntry
	for _, entry := range shortcuts {
		if entry.Shortcut.Global {
			globals = append(globals, entry)
		}
	}
	if len(globals) > 0 {
		m.globalExtensionShortcutListener = fire(globals)
	}
}

// projectTrusted reports the current project's trust state to extensions.
// Trust can be granted mid-session, so this reads the settings manager each
// time rather than snapshotting. Defaults to trusted when no settings manager
// is bound, matching upstream's unbound default (runner.ts:280).
func (m *InteractiveMode) projectTrusted() bool {
	if m.opts.SettingsManager == nil {
		return true
	}
	return m.opts.SettingsManager.IsProjectTrusted()
}

// redactKeyChunk is the chunk PIG_DEBUG_KEYS may log. Escape and control sequences are what a keybinding diagnosis needs,
// so they stay; typed or pasted text can be a secret entered at a masked login prompt, so it is replaced by its length.
func redactKeyChunk(chunk string) string {
	if strings.HasPrefix(chunk, "\x1b[200~") {
		return fmt.Sprintf("paste(%d bytes)", len(chunk))
	}
	if strings.HasPrefix(chunk, "\x1b") {
		return fmt.Sprintf("%q", chunk)
	}
	for _, r := range chunk {
		if r >= 0x20 && r != 0x7f {
			return fmt.Sprintf("text(%d chars)", utf8.RuneCountInString(chunk))
		}
	}
	return fmt.Sprintf("%q", chunk)
}
