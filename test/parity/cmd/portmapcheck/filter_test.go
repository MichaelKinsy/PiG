package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRowFilterMatchesAffectedPackagesAndDiffRows(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module github.com/Pi-in-Go/PiG\n\ngo 1.27.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgFile := filepath.Join(tmp, "pkgs.txt")
	if err := os.WriteFile(pkgFile, []byte("# comment\ngithub.com/Pi-in-Go/PiG/ai\ncoding/cli/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dirs, err := readPackageDirs(tmp, pkgFile)
	if err != nil {
		t.Fatal(err)
	}
	changed := parsePortMapDiff("+++ b/docs/parity/PORT_MAP.md\n+| `packages/tui/src/editor.ts` | `tui/editor.go` | ✅ |\n")
	filter := rowFilter{pkgDirs: dirs, changedPi: changed}

	rows := []result{
		{Row: row{Pi: "packages/ai/src/models.ts"}, Cited: []string{"ai/models.go"}, Proven: true},
		{Row: row{Pi: "packages/coding-agent/src/main.ts"}, Tests: []string{"coding/cli#TestMain"}, Proven: true},
		{Row: row{Pi: "packages/tui/src/editor.ts"}, Cited: []string{"tui/editor.go"}, Proven: true},
		{Row: row{Pi: "packages/mcp/src/client.ts"}, Cited: []string{"mcp/client.go"}, Tests: []string{"mcp#TestClient"}, Proven: true},
	}

	wantMatched := []bool{true, true, true, false}
	for i, r := range rows {
		if got := filter.matches(r); got != wantMatched[i] {
			t.Errorf("row %s: matches=%v, want %v", r.Row.Pi, got, wantMatched[i])
		}
	}
}

func TestRowFilterEmptyPackagesSkipsAllRows(t *testing.T) {
	tmp := t.TempDir()
	pkgFile := filepath.Join(tmp, "empty.txt")
	if err := os.WriteFile(pkgFile, []byte("\n# nothing affected\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirs, err := readPackageDirs(tmp, pkgFile)
	if err != nil {
		t.Fatal(err)
	}
	filter := rowFilter{pkgDirs: dirs}
	if !filter.active() {
		t.Fatal("filter with empty packages file must still be active")
	}
	r := result{Row: row{Pi: "packages/ai/src/models.ts"}, Cited: []string{"ai/models.go"}, Proven: true}
	if filter.matches(r) {
		t.Fatal("empty packages filter must skip unrelated rows")
	}
}
