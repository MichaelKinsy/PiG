// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseRawDiffZ(t *testing.T) {
	raw := strings.Join([]string{
		":000000 100644 0000000000000000000000000000000000000000 1111111111111111111111111111111111111111 A", "added.go",
		":100644 100644 2222222222222222222222222222222222222222 3333333333333333333333333333333333333333 M", "mod.go",
		":100644 000000 4444444444444444444444444444444444444444 0000000000000000000000000000000000000000 D", "del.go",
		":100644 100644 5555555555555555555555555555555555555555 5555555555555555555555555555555555555555 R100", "old/a.go", "new/a.go",
		":100644 100644 6666666666666666666666666666666666666666 7777777777777777777777777777777777777777 R085", "old/b.go", "new/b.go",
		"",
	}, "\x00")

	files, err := parseRawDiffZ(raw)
	if err != nil {
		t.Fatalf("parseRawDiffZ: %v", err)
	}
	if len(files) != 5 {
		t.Fatalf("got %d files, want 5", len(files))
	}
	if files[0].Filename != "added.go" || files[0].Status != "added" || files[0].SHA != "1111111111111111111111111111111111111111" {
		t.Errorf("files[0] = %+v", files[0])
	}
	if files[1].Filename != "mod.go" || files[1].Status != "modified" {
		t.Errorf("files[1] = %+v", files[1])
	}
	if files[2].Filename != "del.go" || files[2].Status != "removed" {
		t.Errorf("files[2] = %+v", files[2])
	}
	if files[3].Filename != "new/a.go" || files[3].PreviousFilename != "old/a.go" || files[3].Status != "renamed" || files[3].Changes != 0 {
		t.Errorf("files[3] = %+v", files[3])
	}
	if files[4].Filename != "new/b.go" || files[4].PreviousFilename != "old/b.go" || files[4].Status != "renamed" || files[4].Changes != 1 {
		t.Errorf("files[4] = %+v", files[4])
	}
}

func TestFetchOverMaxFilesUsesGitDiffFallback(t *testing.T) {
	cfg, err := loadConfig(configYAML)
	if err != nil {
		t.Fatal(err)
	}

	// Build a real local bare repo at <gitBase>/o/r with base and head commits.
	gitBase := t.TempDir()
	bare := filepath.Join(gitBase, "o", "r")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	runCmd := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	runCmd(bare, "init", "--bare", "-q")
	work := t.TempDir()
	runCmd(work, "init", "-q")
	runCmd(work, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "keep.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "remove.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(work, "add", ".")
	runCmd(work, "commit", "-q", "-m", "base")
	baseSHA := runCmd(work, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(work, "keep.go"), []byte("package p\n// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(work, "remove.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".github", "workflows", "ci.yml"), []byte("name: CI\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(work, "add", "-A")
	runCmd(work, "commit", "-q", "-m", "head")
	headSHA := runCmd(work, "rev-parse", "HEAD")

	runCmd(work, "remote", "add", "origin", bare)
	runCmd(work, "push", "-q", "origin", "main")
	runCmd(work, "push", "-q", "origin", "HEAD:refs/pull/42/head")

	var filesAPICalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":        42,
				"mergeable":     true,
				"commits":       1,
				"changed_files": maxFiles + 500,
				"head":          map[string]string{"sha": headSHA},
				"base":          map[string]string{"sha": baseSHA, "ref": "main"},
			})
		case "/repos/o/r/pulls/42/files":
			filesAPICalls.Add(1)
			http.Error(w, "should not call /files API when >maxFiles with gitBase", http.StatusInternalServerError)
		case "/repos/o/r/pulls/42/commits":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"sha": headSHA}})
		case "/repos/o/r/compare/main..." + headSHA:
			_, _ = io.WriteString(w, `{"status":"ahead","behind_by":0}`)
		default:
			if strings.Contains(r.URL.Path, "/contents/") {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, `[]`)
		}
	}))
	defer server.Close()

	d, err := fetchWith(t, cfg, fetchOptions{
		apiBase: server.URL,
		gitBase: gitBase,
		work:    t.TempDir(),
		repo:    "o/r",
		pr:      42,
		version: "v",
	}, io.Discard)
	if err != nil {
		t.Fatalf("fetchWith: %v", err)
	}
	if d.Limit != "" {
		t.Fatalf("expected empty Limit with gitBase fallback, got %q", d.Limit)
	}
	if filesAPICalls.Load() != 0 {
		t.Fatalf("expected 0 /files API calls, got %d", filesAPICalls.Load())
	}
	if len(d.SourceErrors) != 0 {
		t.Fatalf("unexpected source errors: %v", d.SourceErrors)
	}
	if len(d.Files) != 3 {
		t.Fatalf("got %d files, want 3: %+v", len(d.Files), d.Files)
	}
	if !strings.Contains(strings.Join(d.Relevant, " "), "workflows") {
		t.Errorf("expected workflow checks to be relevant from git diff files, got %v", d.Relevant)
	}
}
