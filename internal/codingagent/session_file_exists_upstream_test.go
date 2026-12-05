package codingagent

import (
	"os"
	"path/filepath"
	"testing"
)

// Pi's loadEntriesFromFile and _setSessionFile test existsSync, which is false for any stat failure
// (session-manager.ts:629, :1031). A session path under a regular file is therefore a new session, not an ENOTDIR error.
func TestSessionPathUnderAFileIsANewSessionLikePi(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(file, "s.jsonl")

	entries, err := LoadEntriesFromFile(path)
	if err != nil || len(entries) != 0 {
		t.Fatalf("LoadEntriesFromFile = %v, %v; want no entries and no error", entries, err)
	}
	session, err := NewSessionManagerWithDir(dir, dir).Open(path)
	if err != nil {
		t.Fatalf("Open = %v; want a new session at the explicit path", err)
	}
	if session.Path() != path || len(session.GetEntries()) != 0 {
		t.Fatalf("session path=%q entries=%d; want %q and none", session.Path(), len(session.GetEntries()), path)
	}
}

// existsSync is true for a file that exists but cannot be read, so opening it fails as Pi's openSync does.
func TestUnreadableSessionFileStillFails(t *testing.T) {
	if os.Geteuid() == 0 || os.PathSeparator == '\\' {
		t.Skip("needs a file the user cannot read")
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEntriesFromFile(path); err == nil {
		t.Fatal("LoadEntriesFromFile of an unreadable file succeeded; Pi's openSync throws EACCES")
	}
}

// SessionManager.open defers creating the manager's session directory until the first session file is written (session-manager.ts:1015, Pi v1.8.0).
func TestOpenCreatesTheSessionDirectoryLikePi(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	path := filepath.Join(dir, "s.jsonl")
	sess, err := NewSessionManagerWithDir(t.TempDir(), dir).Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatalf("session directory was created eagerly before first write")
	}
	if _, err := sess.AppendMessage(mkUserMsg("hi")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("session directory was not created on first write: %v", err)
	}
}

// A session directory under a regular file fails when the first message is persisted, not during Open (session-manager.ts:1015, Pi v1.8.0).
func TestOpenUnderAFileFailsWithNodesMkdirError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(file, "x", "y")
	sess, err := NewSessionManagerWithDir(t.TempDir(), dir).Open(filepath.Join(dir, "s.jsonl"))
	if err != nil {
		t.Fatalf("Open err = %v, want nil (deferred dir creation)", err)
	}
	if _, err := sess.AppendMessage(mkUserMsg("hi")); err == nil {
		t.Fatal("AppendMessage under a regular file succeeded, want mkdir error")
	}
}
