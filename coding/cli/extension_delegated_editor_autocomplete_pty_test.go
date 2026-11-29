//go:build linux

package cli

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/internal/testbudget"
)

// Issue #588: a native-SDK pass-through custom editor (bareEditor{ *sdk.Editor })
// installed via ctx.SetEditorComponent must keep the slash-command autocomplete
// dropdown when typing "/" and complete "/h" + Tab to "/hotkeys", both with and
// without an extension autocomplete provider wrapper and across /reload.
const goDelegatedEditorReproSource = `package editor_dropdown_repro

import (
	"os"

	sdk "github.com/MichaelKinsy/PiG/extensions/sdk"
)

type bareEditor struct{ *sdk.Editor }

func (b *bareEditor) Render(width int) ([]string, error) {
	lines, err := b.Editor.Render(width)
	if err != nil {
		return nil, err
	}
	return append(lines, "DELEGATED-MARKER-588"), nil
}

func Extension() *sdk.Extension {
	ext := sdk.New("editor-dropdown-repro")
	ext.OnEvent(sdk.EventSessionStart, func(ctx sdk.Context, _ map[string]any) (any, error) {
		if os.Getenv("ISSUE588_WRAP_AUTOCOMPLETE") == "1" {
			if err := ctx.AddAutocompleteProvider(func(_ sdk.Context, base *sdk.AutocompleteProvider) (*sdk.AutocompleteProvider, error) {
				return base, nil
			}); err != nil {
				return nil, err
			}
		}
		return nil, ctx.SetEditorComponent(func(base *sdk.Editor) sdk.EditorComponent {
			return &bareEditor{base}
		})
	})
	return ext
}
`

func writeDelegatedEditorReproExtension(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "editor-dropdown-repro")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := "module example.com/editor-dropdown-repro\n\ngo 1.26\n\nrequire github.com/MichaelKinsy/PiG/extensions/sdk v0.0.0\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extension.go"), []byte(goDelegatedEditorReproSource), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGoDelegatedEditorKeepsSlashAutocompleteDropdown(t *testing.T) {
	binary := buildPigBinaryForSignalTest(t)
	extDir := writeDelegatedEditorReproExtension(t)

	for _, tc := range []struct {
		name string
		wrap bool
	}{
		{name: "bare_pass_through", wrap: false},
		{name: "with_provider_wrapper", wrap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			master, slave := openPTY(t, 40, 100)
			defer func() { _ = master.Close() }()

			pigHome := t.TempDir()
			wrapEnv := "0"
			if tc.wrap {
				wrapEnv = "1"
			}
			cmd := exec.Command(binary, "--no-extensions", "--no-session", "--model", "test-faux/faux-1", "-e", extDir, "--tui-mode", "regular")
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(),
				"PIG_HOME="+pigHome,
				"PIG_CODING_AGENT_DIR="+seededAgentDir(t),
				"PIG_TEST_FAUX=1",
				"PIG_TEST_FAUX_SCENARIO=parity-basic",
				"ISSUE588_WRAP_AUTOCOMPLETE="+wrapEnv,
				"TERM=xterm-256color",
			)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
			if err := cmd.Start(); err != nil {
				t.Fatalf("start pig: %v", err)
			}
			_ = slave.Close()
			exited := make(chan struct{})
			go func() { _ = cmd.Wait(); close(exited) }()
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-exited
			})
			output := &ptyOutput{}
			go func() { _, _ = io.Copy(output, master) }()
			budget := testbudget.Wait(t)
			tail := func() string {
				all := output.since(0)
				return string(all[max(0, len(all)-3000):])
			}
			await := func(stage string, mark int, marker string) {
				t.Helper()
				deadline := time.Now().Add(budget)
				for time.Now().Before(deadline) {
					select {
					case <-exited:
						t.Fatalf("pig exited %s; last output: %q", stage, tail())
					default:
					}
					if bytes.Contains(output.since(mark), []byte(marker)) {
						output.waitQuiet(mark, []byte(marker), 200*time.Millisecond, budget)
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
				t.Fatalf("%s: %q never appeared; last output: %q", stage, marker, tail())
			}

			// Wait for the delegated Go editor to mount and render its marker.
			await("editor mount", 0, "DELEGATED-MARKER-588")

			// Type "/" and verify the command dropdown renders alongside the delegated marker.
			mark := output.mark()
			if _, err := master.WriteString("/"); err != nil {
				t.Fatal(err)
			}
			await("slash dropdown", mark, "Open settings menu")

			// Type "h" then Tab and verify completion expands to "/hotkeys".
			mark = output.mark()
			if _, err := master.WriteString("h"); err != nil {
				t.Fatal(err)
			}
			await("slash filter /h", mark, "hotkeys")
			mark = output.mark()
			if _, err := master.WriteString("\t"); err != nil {
				t.Fatal(err)
			}
			await("tab completion", mark, "/hotkeys")

			// Clear, run /reload, and verify slash autocomplete still opens after reload.
			mark = output.mark()
			if _, err := master.WriteString("\x15/reload\r"); err != nil {
				t.Fatal(err)
			}
			await("reloaded editor", mark, "Reloaded")
			mark = output.mark()
			if _, err := master.WriteString("/"); err != nil {
				t.Fatal(err)
			}
			await("post-reload slash dropdown", mark, "Open settings menu")
		})
	}
}
