package codingagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func entryIDs(entries []SessionEntry) []string {
	var out []string
	for _, entry := range entries {
		out = append(out, entry.Base().ID)
	}
	return out
}

// session-manager.ts getLeafEntry returns the entry at the leaf, undefined before any entry or after resetLeaf; resetLeaf makes the next append a root.
// Pi: packages/coding-agent/src/core/session-manager.ts:1408 (Session.getLeafEntry).
func TestGetLeafEntryAndResetLeaf(t *testing.T) {
	s := NewSession("s", t.TempDir())
	if _, ok := s.GetLeafEntry(); ok {
		t.Fatal("empty session has a leaf entry")
	}
	first, _ := s.AppendMessage(contextEditUser("one"))
	second, _ := s.AppendMessage(contextEditUser("two"))
	if entry, ok := s.GetLeafEntry(); !ok || entry.Base().ID != second {
		t.Fatalf("leaf entry %+v ok=%v, want %s", entry, ok, second)
	}
	if err := s.Branch(first); err != nil {
		t.Fatal(err)
	}
	if entry, ok := s.GetLeafEntry(); !ok || entry.Base().ID != first {
		t.Fatalf("after branch: leaf entry %+v ok=%v, want %s", entry, ok, first)
	}
	s.ResetLeaf()
	if _, ok := s.GetLeafEntry(); ok || s.GetLeafID() != nil {
		t.Fatal("resetLeaf did not clear the leaf")
	}
	root, _ := s.AppendMessage(contextEditUser("new root"))
	if entry, _ := s.GetEntry(root); entry.Base().ParentID != nil {
		t.Fatalf("append after resetLeaf has parent %v, want nil", *entry.Base().ParentID)
	}
}

// session-manager.ts getChildren lists the direct children of an entry in append order, and none for an unknown or leaf entry.
// Pi: packages/coding-agent/src/core/session-manager.ts:1419 (Session.getChildren).
func TestGetChildrenListsDirectChildrenInAppendOrder(t *testing.T) {
	s := NewSession("s", t.TempDir())
	root, _ := s.AppendMessage(contextEditUser("root"))
	a, _ := s.AppendMessage(contextEditUser("a"))
	aChild, _ := s.AppendMessage(contextEditUser("a child"))
	if err := s.Branch(root); err != nil {
		t.Fatal(err)
	}
	b, _ := s.AppendMessage(contextEditUser("b"))
	if got := entryIDs(s.GetChildren(root)); !slices.Equal(got, []string{a, b}) {
		t.Errorf("children of root %v, want %v", got, []string{a, b})
	}
	if got := entryIDs(s.GetChildren(a)); !slices.Equal(got, []string{aChild}) {
		t.Errorf("children of a %v", got)
	}
	if got := s.GetChildren(b); len(got) != 0 {
		t.Errorf("children of a leaf %v", entryIDs(got))
	}
	if got := s.GetChildren("missing"); len(got) != 0 {
		t.Errorf("children of a missing id %v", entryIDs(got))
	}
}

// session-manager.ts getLabel returns the latest label set on an entry; a later empty or cleared label removes it.
// Pi: packages/coding-agent/src/core/session-manager.ts:1432 (Session.getLabel).
func TestGetLabelReturnsTheLatestLabelAndClears(t *testing.T) {
	s := NewSession("s", t.TempDir())
	first, _ := s.AppendMessage(contextEditUser("one"))
	second, _ := s.AppendMessage(contextEditUser("two"))
	if _, ok := s.GetLabel(first); ok {
		t.Fatal("unlabeled entry has a label")
	}
	one, two, empty := "one", "two", ""
	_, _ = s.AppendLabelChange(first, &one)
	_, _ = s.AppendLabelChange(second, &two)
	if label, ok := s.GetLabel(first); !ok || label != "one" {
		t.Fatalf("label of first %q ok=%v", label, ok)
	}
	renamed := "renamed"
	_, _ = s.AppendLabelChange(first, &renamed)
	if label, _ := s.GetLabel(first); label != "renamed" {
		t.Fatalf("label after rename %q", label)
	}
	if label, _ := s.GetLabel(second); label != "two" {
		t.Fatalf("label of second %q", label)
	}
	_, _ = s.AppendLabelChange(first, &empty)
	if _, ok := s.GetLabel(first); ok {
		t.Fatal("empty label did not clear")
	}
	_, _ = s.AppendLabelChange(second, nil)
	if _, ok := s.GetLabel(second); ok {
		t.Fatal("nil label did not clear")
	}
}

// session-manager.ts usesDefaultSessionDir is true when the session directory is the cwd's default directory.
// Pi: packages/coding-agent/src/core/session-manager.ts:1148 (Session.usesDefaultSessionDir).
func TestUsesDefaultSessionDir(t *testing.T) {
	t.Setenv(ENV_AGENT_DIR, t.TempDir())
	cwd := t.TempDir()
	dir := defaultSessionDir(cwd)
	def, err := NewSessionManagerWithDir(cwd, dir).Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	if !def.UsesDefaultSessionDir() {
		t.Errorf("session in %s: UsesDefaultSessionDir = false", dir)
	}
	custom, err := NewSessionManagerWithDir(cwd, t.TempDir()).Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	if custom.UsesDefaultSessionDir() {
		t.Error("session in a custom directory reports the default one")
	}
	if !NewSession("s", cwd).UsesDefaultSessionDir() {
		t.Error("in-memory session has no custom session directory")
	}
}

// session-manager.ts buildSessionContext and buildContextEntries read the branch ending at the current leaf: branching back shortens the context, resetLeaf empties it, and the settings come from that branch's change entries.
// Pi: packages/coding-agent/src/core/agent-session.ts:1797 (Session.buildSessionContext).
// Pi: packages/coding-agent/src/core/session-manager.ts:476 (Session.buildContextEntries).
func TestSessionBuildSessionContextAndContextEntriesFollowTheLeaf(t *testing.T) {
	s := NewSession("s", t.TempDir())
	first, _ := s.AppendMessage(contextEditUser("one"))
	if _, err := s.AppendThinkingLevelChange("high"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendModelChange("anthropic", "claude"); err != nil {
		t.Fatal(err)
	}
	second, _ := s.AppendMessage(contextEditUser("two"))

	context := s.BuildSessionContext()
	if len(context.Messages) != 2 || context.ThinkingLevel != "high" || context.Model == nil || context.Model.Provider != "anthropic" || context.Model.ModelID != "claude" {
		t.Fatalf("context = %+v", context)
	}
	if got := entryIDs(s.BuildContextEntries()); len(got) != 4 || got[0] != first || got[3] != second {
		t.Fatalf("context entries = %v", got)
	}

	if err := s.Branch(first); err != nil {
		t.Fatal(err)
	}
	context = s.BuildSessionContext()
	if len(context.Messages) != 1 || context.ThinkingLevel != "off" || context.Model != nil {
		t.Fatalf("context after branching to the first message = %+v", context)
	}
	if got := entryIDs(s.BuildContextEntries()); len(got) != 1 || got[0] != first {
		t.Fatalf("context entries after branching = %v", got)
	}

	s.ResetLeaf()
	if context = s.BuildSessionContext(); len(context.Messages) != 0 || context.ThinkingLevel != "off" || context.Model != nil {
		t.Fatalf("context after resetLeaf = %+v", context)
	}
	if got := s.BuildContextEntries(); len(got) != 0 {
		t.Fatalf("context entries after resetLeaf = %v", got)
	}
}

// session-manager.ts getCwd, getSessionId and isPersisted: the manager reports its working directory and session id, and is persisted exactly when it has a session file.
// mutation-checked: a constant working directory or id, and an isPersisted that ignores the file, each fail it.
func TestSessionReportsItsCwdIdAndPersistence(t *testing.T) {
	t.Setenv(ENV_AGENT_DIR, t.TempDir())
	cwd := t.TempDir()
	memory := NewSession("memory-id", cwd)
	if memory.GetCwd() != cwd || memory.GetSessionId() != "memory-id" || memory.IsPersisted() {
		t.Errorf("in-memory session: cwd=%q id=%q persisted=%v", memory.GetCwd(), memory.GetSessionId(), memory.IsPersisted())
	}
	persisted, err := NewSessionManagerWithDir(cwd, t.TempDir()).Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	if persisted.GetCwd() != cwd || persisted.GetSessionId() == "" || persisted.GetSessionId() == "memory-id" || persisted.GetSessionId() != persisted.ID() || !persisted.IsPersisted() {
		t.Errorf("persisted session: cwd=%q id=%q persisted=%v", persisted.GetCwd(), persisted.GetSessionId(), persisted.IsPersisted())
	}
}

// Ports packages/coding-agent/test/session-manager/file-operations.test.ts "SessionManager session directory" (Pi 9063e9d1f0, #12702).
func TestSessionManagerCustomSessionDirAndLazyDirCreation(t *testing.T) {
	tempDir := t.TempDir()
	agentDir := filepath.Join(tempDir, "agent")
	t.Setenv(ENV_AGENT_DIR, agentDir)
	projectA := filepath.Join(tempDir, "a")
	projectB := filepath.Join(tempDir, "b")
	for _, d := range []string{projectA, projectB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	createSessionFile := func(cwd, sessionDir string) string {
		t.Helper()
		sess, err := NewSessionManagerWithDir(cwd, sessionDir).Create("", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sess.AppendMessage(mkUserMsg("hello")); err != nil {
			t.Fatal(err)
		}
		return sess.Path()
	}

	t.Run("creates new sessions in default directory of cwd a session is opened with", func(t *testing.T) {
		reopened, err := NewSessionManager(projectB).Open(createSessionFile(projectA, ""), projectB)
		if err != nil {
			t.Fatal(err)
		}
		defaultDirB := defaultSessionDir(projectB)
		if reopened.GetSessionDir() != defaultDirB {
			t.Fatalf("GetSessionDir() = %q, want %q", reopened.GetSessionDir(), defaultDirB)
		}
		if !reopened.UsesDefaultSessionDir() {
			t.Fatal("UsesDefaultSessionDir() = false, want true")
		}
		if reopened.GetCustomSessionDir() != "" {
			t.Fatalf("GetCustomSessionDir() = %q, want empty", reopened.GetCustomSessionDir())
		}
		if _, err := reopened.NewSession(nil); err != nil {
			t.Fatal(err)
		}
		if _, err := reopened.AppendMessage(mkUserMsg("new")); err != nil {
			t.Fatal(err)
		}
		if got := filepath.Dir(reopened.Path()); got != defaultDirB {
			t.Fatalf("new session dir = %q, want %q", got, defaultDirB)
		}
	})

	t.Run("keeps a custom session directory", func(t *testing.T) {
		customDir := filepath.Join(tempDir, "custom")
		reopened, err := NewSessionManagerWithDir(projectB, customDir).Open(createSessionFile(projectA, customDir), projectB)
		if err != nil {
			t.Fatal(err)
		}
		if reopened.GetSessionDir() != customDir || reopened.GetCustomSessionDir() != customDir {
			t.Fatalf("dir=%q custom=%q, want %q", reopened.GetSessionDir(), reopened.GetCustomSessionDir(), customDir)
		}
		if reopened.UsesDefaultSessionDir() {
			t.Fatal("UsesDefaultSessionDir() = true, want false")
		}
	})

	t.Run("treats cwd default directory passed explicitly as default storage", func(t *testing.T) {
		defaultDirA := defaultSessionDir(projectA)
		sess, err := NewSessionManagerWithDir(projectA, defaultDirA).Create("", "")
		if err != nil {
			t.Fatal(err)
		}
		if sess.GetSessionDir() != defaultDirA || !sess.UsesDefaultSessionDir() || sess.GetCustomSessionDir() != "" {
			t.Fatalf("dir=%q default=%v custom=%q", sess.GetSessionDir(), sess.UsesDefaultSessionDir(), sess.GetCustomSessionDir())
		}
	})

	t.Run("creates session directory only when first session file is written", func(t *testing.T) {
		file := createSessionFile(projectA, "")
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		firstLine, _, _ := strings.Cut(string(raw), "\n")
		var hdr map[string]any
		if err := json.Unmarshal([]byte(firstLine), &hdr); err != nil {
			t.Fatal(err)
		}
		hdr["cwd"] = filepath.Join(tempDir, "missing")
		updated, err := json.Marshal(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, append(updated, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		sessionsRoot := filepath.Join(agentDir, "sessions")
		entriesBefore, err := os.ReadDir(sessionsRoot)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := NewSessionManager(projectA).Open(file)
		if err != nil {
			t.Fatal(err)
		}
		entriesAfterOpen, err := os.ReadDir(sessionsRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(entriesAfterOpen) != len(entriesBefore) {
			t.Fatalf("Open created a session folder: before=%d after=%d", len(entriesBefore), len(entriesAfterOpen))
		}
		if _, err := opened.NewSession(nil); err != nil {
			t.Fatal(err)
		}
		if _, err := opened.AppendMessage(mkUserMsg("new")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(opened.Path()); err != nil {
			t.Fatalf("expected session file to be written: %v", err)
		}
	})
}
