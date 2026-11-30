package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// Pi 9063e9d1f0 (#12702): Session directories are created when the first session file is written,
// not when SessionManager is constructed or opened at startup.
func TestStartupSessionOpenCreatesTheSessionDirectoryLikePi(t *testing.T) {
	t.Run("a new session file's parent is not created eagerly at startup", func(t *testing.T) {
		launchCWD := t.TempDir()
		path := filepath.Join(launchCWD, "x", "y", "s.jsonl")
		sel, err := resolveStartupSessionSelection(Args{Session: path}, launchCWD, "")
		if err != nil {
			t.Fatal(err)
		}
		if sel.sessionDir != "" {
			t.Fatalf("selection.sessionDir = %q, want empty (default storage)", sel.sessionDir)
		}
		if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
			t.Fatalf("session file parent stat = %v, want uncreated until first write", err)
		}
	})
	t.Run("an explicit session directory is preserved without eager mkdir", func(t *testing.T) {
		launchCWD := t.TempDir()
		path := filepath.Join(launchCWD, "x", "s.jsonl")
		sessionDir := filepath.Join(launchCWD, "sd")
		sel, err := resolveStartupSessionSelection(Args{Session: path}, launchCWD, sessionDir)
		if err != nil {
			t.Fatal(err)
		}
		if sel.sessionDir != sessionDir {
			t.Fatalf("selection.sessionDir = %q, want %q", sel.sessionDir, sessionDir)
		}
		if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
			t.Fatalf("explicit session directory stat = %v, want uncreated until first write", err)
		}
		if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
			t.Fatalf("file parent stat = %v, want uncreated", err)
		}
	})
	t.Run("an existing path is left alone even when it is a file", func(t *testing.T) {
		launchCWD := t.TempDir()
		file := filepath.Join(launchCWD, "f")
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveStartupSessionSelection(Args{Session: filepath.Join(file, "s.jsonl")}, launchCWD, ""); err != nil {
			t.Fatalf("startup selection failed: %v", err)
		}
	})
}
