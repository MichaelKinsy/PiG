package tools

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/shellconfig"
)

// Ports packages/coding-agent/test/windows-shell-config.test.ts env-transport execution tests (Pi 4b9d057f0, #12369).
func TestBashEnvCommandTransportExecution(t *testing.T) {
	bashPath := "/bin/bash"
	if _, err := os.Stat(bashPath); err != nil {
		t.Skip("/bin/bash not present")
	}
	envCfg := shellconfig.ForBashOn(bashPath, "windows")
	if envCfg.CommandTransport != "env" {
		t.Fatalf("expected env transport, got %+v", envCfg)
	}
	run := func(t *testing.T, command string, cfg ShellConfig) (int, string) {
		t.Helper()
		var out strings.Builder
		ops := &LocalShellOperations{
			ShellName:    "bash",
			ResolveShell: func() (ShellConfig, error) { return cfg, nil },
		}
		res, err := ops.Exec(context.Background(), command, t.TempDir(), BashOperationsExecOptions{
			OnData: func(chunk []byte) { out.Write(chunk) },
		})
		if err != nil {
			t.Fatalf("Exec(%q): %v", command, err)
		}
		code := -1
		if res.ExitCode != nil {
			code = *res.ExitCode
		}
		return code, out.String()
	}

	t.Run("runs commands longer than 8KB in full", func(t *testing.T) {
		cmd := "printf 'START\n'; # " + strings.Repeat("a ", 10_000) + "\nprintf 'DONE\n'"
		code, out := run(t, cmd, envCfg)
		if code != 0 || out != "START\nDONE\n" {
			t.Fatalf("code=%d out=%q", code, out)
		}
	})

	t.Run("runs newline-separated commands without spaces in full", func(t *testing.T) {
		code, out := run(t, "true\nfalse", envCfg)
		if code != 1 || out != "" {
			t.Fatalf("code=%d out=%q", code, out)
		}
	})

	t.Run("runs commands starting with a dash as commands", func(t *testing.T) {
		code, out := run(t, "--", envCfg)
		if code != 127 || !strings.Contains(out, "--: command not found") {
			t.Fatalf("code=%d out=%q", code, out)
		}
	})

	t.Run("hides the command variable from the command and its children", func(t *testing.T) {
		cmd := `printf '%s\n' "${` + ShellCommandEnvVar + `-unset}"; env | grep -c ^` + ShellCommandEnvVar + `=`
		code, out := run(t, cmd, envCfg)
		if code != 1 || out != "unset\n0\n" {
			t.Fatalf("code=%d out=%q", code, out)
		}
	})

	t.Run("fails when caller appends command to args instead of setting env", func(t *testing.T) {
		argvCfg := envCfg
		argvCfg.CommandTransport = "argv"
		code, _ := run(t, "echo appended", argvCfg)
		if code == 0 {
			t.Fatal("expected non-zero exit when PI_BASH_COMMAND is not passed")
		}
	})
}
