package coding

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	icodingagent "github.com/MichaelKinsy/PiG/internal/codingagent"
)

// Ports Pi 9063e9d1f0 (#12702) agent-session-runtime.test.ts:
// - SwitchSession does not eagerly create the destination file's parent directory (created on first write).
// - A custom session directory survives switchSession, newSession, and fork.
// - Cloning/forking a session continued in another cwd runs in that cwd, not the removed header cwd.
func TestSwitchSessionCreatesTheDestinationDirectoryLikePi(t *testing.T) {
	h := newRuntimeTestHarness(t, runtimeTestOptions{})
	destination := filepath.Join(t.TempDir(), "nd", "sub", "s.jsonl")
	if result, err := h.runtime.SwitchSession(t.Context(), destination); err != nil || result.Cancelled {
		t.Fatalf("switch = %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Dir(destination)); !os.IsNotExist(err) {
		t.Fatalf("SwitchSession eagerly created destination directory before write: err=%v", err)
	}
	if _, err := h.runtime.Session().inner.Load().AppendMessage(agent.AgentMessage{
		User: &agent.UserMessage{Role: agent.RoleUser, Content: ai.UserContentBlocks{ai.TextContent{Text: "hello"}}},
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if info, err := os.Stat(destination); err != nil || info.IsDir() {
		t.Fatalf("session file was not created on first write: %v", err)
	}
}

func TestRuntimeKeepsCustomSessionDirAcrossResumeNewAndFork(t *testing.T) {
	recordRuntimeOriginal(t, 236)
	recordRuntimeOriginal(t, 217)
	cwd := t.TempDir()
	customDir := filepath.Join(cwd, "custom-sessions")
	h := newRuntimeTestHarness(t, runtimeTestOptions{cwd: cwd, sessionDir: customDir})

	if _, err := h.runtime.Session().Send(t.Context(), "hello"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	firstFile := h.runtime.Session().Path()
	if filepath.Dir(firstFile) != customDir {
		t.Fatalf("first session file = %q, want dir %q", firstFile, customDir)
	}

	if res, err := h.runtime.NewSession(t.Context(), nil); err != nil || res.Cancelled {
		t.Fatalf("NewSession: %+v, %v", res, err)
	}
	if res, err := h.runtime.SwitchSession(t.Context(), firstFile); err != nil || res.Cancelled {
		t.Fatalf("SwitchSession: %+v, %v", res, err)
	}
	if got := h.runtime.Session().Inner().GetCustomSessionDir(); got != customDir {
		t.Fatalf("GetCustomSessionDir after switch = %q, want %q", got, customDir)
	}

	if res, err := h.runtime.NewSession(t.Context(), nil); err != nil || res.Cancelled {
		t.Fatalf("second NewSession: %+v, %v", res, err)
	}
	if got := filepath.Dir(h.runtime.Session().Path()); got != customDir {
		t.Fatalf("new session dir = %q, want %q", got, customDir)
	}

	if res, err := h.runtime.SwitchSession(t.Context(), firstFile); err != nil || res.Cancelled {
		t.Fatalf("second SwitchSession: %+v, %v", res, err)
	}
	leaf := h.runtime.Session().Inner().GetLeafID()
	if leaf == nil {
		t.Fatal("expected non-nil leaf")
	}
	if res, err := h.runtime.Fork(t.Context(), *leaf, &extension.ForkOptions{Position: "at"}); err != nil || res.Cancelled {
		t.Fatalf("Fork: %+v, %v", res, err)
	}
	if got := filepath.Dir(h.runtime.Session().Path()); got != customDir {
		t.Fatalf("forked session dir = %q, want %q", got, customDir)
	}
}

func TestRuntimeClonesContinuedSessionInOverrideCWD(t *testing.T) {
	cwd := t.TempDir()
	customDir := filepath.Join(cwd, "custom-sessions")
	h := newRuntimeTestHarness(t, runtimeTestOptions{cwd: cwd, sessionDir: customDir})

	removedCWD := filepath.Join(cwd, "removed")
	if err := os.MkdirAll(removedCWD, 0o755); err != nil {
		t.Fatal(err)
	}
	orig, err := icodingagent.NewSessionManagerWithDir(removedCWD, customDir).Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orig.AppendMessage(agent.AgentMessage{
		User: &agent.UserMessage{Role: agent.RoleUser, Content: ai.UserContentBlocks{ai.TextContent{Text: "hello"}}},
	}); err != nil {
		t.Fatal(err)
	}
	origPath := orig.Path()
	if err := os.RemoveAll(removedCWD); err != nil {
		t.Fatal(err)
	}

	if res, err := h.runtime.SwitchSession(t.Context(), origPath, &SwitchSessionOptions{CwdOverride: cwd}); err != nil || res.Cancelled {
		t.Fatalf("SwitchSession with CwdOverride: %+v, %v", res, err)
	}
	leaf := h.runtime.Session().Inner().GetLeafID()
	if leaf == nil {
		t.Fatal("expected non-nil leaf")
	}
	if res, err := h.runtime.Fork(t.Context(), *leaf, &extension.ForkOptions{Position: "at"}); err != nil || res.Cancelled {
		t.Fatalf("Fork after CwdOverride: %+v, %v", res, err)
	}
	wantCWD, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		wantCWD = cwd
	}
	gotRuntimeCWD, _ := filepath.EvalSymlinks(h.runtime.CWD())
	gotHeaderCWD, _ := filepath.EvalSymlinks(h.runtime.Session().Inner().GetHeader().CWD)
	if gotRuntimeCWD != wantCWD || gotHeaderCWD != wantCWD {
		t.Fatalf("runtimeCWD=%q headerCWD=%q, want %q", gotRuntimeCWD, gotHeaderCWD, wantCWD)
	}
}
