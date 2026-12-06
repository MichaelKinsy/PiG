package node

import (
	"context"
	"os"
	"strings"
	"testing"

	durableenv "github.com/MichaelKinsy/PiG/durable/env"
)

// Ports packages/durable/test/env-node.test.ts "passes Windows bash commands in an environment variable" (Pi 4b9d057f0, #12369).
func TestNodeExecutionEnvWindowsBashEnvTransport(t *testing.T) {
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("/bin/bash not present")
	}
	root := t.TempDir()
	env := NewNodeExecutionEnv(NodeExecutionEnvOptions{Cwd: root, ShellPath: "/bin/bash"})
	cfg := bashShellConfigFor("/bin/bash", "windows")
	if cfg.commandTransport != "env" {
		t.Fatalf("expected env transport, got %+v", cfg)
	}
	command := "printf 'START\n'; # " + strings.Repeat("a ", 10_000) + "\ntrue\nprintf '%s\n' \"${PI_BASH_COMMAND-unset}\" DONE"
	spec := spawnSpecForShell(cfg, command)
	inherit := false
	var out strings.Builder
	result, err := newShellRun(context.Background(), env, &durableenv.ShellExecOptions{
		InheritEnv: &inherit,
		OnOutput: func(_ context.Context, text string, info durableenv.ShellOutputInfo) {
			if info.Stream == durableenv.ShellStdout {
				out.WriteString(text)
			}
		},
	}).execute(spec, root, 0)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exitCode = %d, want 0 (out=%q)", result.ExitCode, out.String())
	}
	if got := out.String(); got != "START\nunset\nDONE\n" {
		t.Fatalf("output = %q, want %q", got, "START\nunset\nDONE\n")
	}
}
