package codingagent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestQuoteIfNeeded(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"plain", "plain"},
		{"/home/user/.pig/sessions", "/home/user/.pig/sessions"},
		{"a-b_c.d~e:f@g", "a-b_c.d~e:f@g"},
		{"", "''"},
		{"has space", "'has space'"},
		{"weird;rm -rf", "'weird;rm -rf'"},
		{"it's", `'it'\''s'`},
	}
	for _, tc := range cases {
		if got := quoteIfNeeded(tc.in); got != tc.want {
			t.Errorf("quoteIfNeeded(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResumeCommand(t *testing.T) {
	t.Setenv(ENV_AGENT_DIR, "")
	dir := t.TempDir()
	existing := filepath.Join(dir, "sess.jsonl")
	if err := os.WriteFile(existing, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "gone.jsonl")

	t.Run("empty path returns empty (not persisted)", func(t *testing.T) {
		if got := resumeCommand("", "abc", "", false); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
	t.Run("missing file returns empty", func(t *testing.T) {
		if got := resumeCommand(missing, "abc", "", false); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
	t.Run("default dir omits --session-dir", func(t *testing.T) {
		got := resumeCommand(existing, "abc123", "", false)
		if want := "pig --session abc123"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("custom dir includes quoted --session-dir", func(t *testing.T) {
		customDir := filepath.Join(t.TempDir(), "my sessions", "dir")
		if err := os.MkdirAll(customDir, 0o700); err != nil {
			t.Fatal(err)
		}
		inCustom := filepath.Join(customDir, "sess.jsonl")
		if err := os.WriteFile(inCustom, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got := resumeCommand(inCustom, "abc123", customDir, true)
		if want := "pig --session-dir " + quoteIfNeeded(customDir) + " --session abc123"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("file outside sessionDir resumes by path", func(t *testing.T) {
		got := resumeCommand(existing, "abc123", "/other/sessions", false)
		if want := "pig --session " + quoteIfNeeded(existing); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}
