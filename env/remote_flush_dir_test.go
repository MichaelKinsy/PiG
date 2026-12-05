package env

import (
	"context"
	"errors"
	"strings"
	"testing"

	durableenv "github.com/MichaelKinsy/PiG/durable/env"
)

func TestRemoteExecutionEnvFlushDir(t *testing.T) {
	remote, _ := remoteEnvironment(t)

	if err := remote.CreateDir(context.Background(), "sub", nil); err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteFile(context.Background(), "a.txt", "x"); err != nil {
		t.Fatal(err)
	}

	if err := remote.FlushDir(context.Background(), "sub"); err != nil {
		t.Fatalf("FlushDir(sub) = %v, want nil", err)
	}
	var fe *durableenv.FileError
	if err := remote.FlushDir(context.Background(), "a.txt"); !errors.As(err, &fe) || fe.Code != durableenv.FileErrorNotDirectory {
		t.Fatalf("FlushDir(a.txt) = %v, want not_directory", err)
	}
	if err := remote.FlushDir(context.Background(), "missing"); !errors.As(err, &fe) || fe.Code != durableenv.FileErrorNotFound {
		t.Fatalf("FlushDir(missing) = %v, want not_found", err)
	}
}

// Ports packages/env/test/remote.test.ts (#12704, Pi 73076d8852):
// the daemon executes long (>8 KB) and newline-separated shell commands in full without leaking PI_BASH_COMMAND.
func TestRemoteExecutionEnvLongAndNewlineShellCommands(t *testing.T) {
	remote, _ := remoteEnvironment(t)
	var output strings.Builder
	longCmd := "printf 'START\n'; # " + strings.Repeat("a ", 10_000) + "\ntrue\nprintf '%s\n' \"${PI_BASH_COMMAND-unset}\" DONE"
	res, err := remote.Exec(context.Background(), longCmd, &durableenv.ShellExecOptions{
		OnOutput: func(_ context.Context, text string, info durableenv.ShellOutputInfo) {
			if info.Stream == durableenv.ShellStdout {
				output.WriteString(text)
			}
		},
	})
	if err != nil {
		t.Fatalf("Exec(long): %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("long exitCode = %d, want 0 (out=%q)", res.ExitCode, output.String())
	}
	if got := output.String(); got != "START\nunset\nDONE\n" {
		t.Fatalf("long output = %q, want %q", got, "START\nunset\nDONE\n")
	}
	res2, err := remote.Exec(context.Background(), "true\nfalse", nil)
	if err != nil {
		t.Fatalf("Exec(newline): %v", err)
	}
	if res2.ExitCode != 1 {
		t.Fatalf("newline exitCode = %d, want 1", res2.ExitCode)
	}
}
