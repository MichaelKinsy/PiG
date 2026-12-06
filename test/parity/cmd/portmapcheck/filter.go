package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// rowFilter narrows portmapcheck to rows affected by a PR's changed packages or modified PORT_MAP.md rows.
// Both fields nil/empty means no filtering (judge every row).
type rowFilter struct {
	// pkgDirs holds repo-relative package directories (e.g. "ai", "coding/cli", ".").
	pkgDirs map[string]struct{}
	// changedPi holds Pi file paths whose PORT_MAP.md rows were added or edited against diffBase.
	changedPi map[string]struct{}
}

func (f rowFilter) active() bool {
	return f.pkgDirs != nil || f.changedPi != nil
}

// loadRowFilter builds a rowFilter from -packages and -diff-portmap flags.
// If neither flag is set, returns an inactive filter.
func loadRowFilter(root, packagesFile, diffBase string) (rowFilter, error) {
	var f rowFilter
	if packagesFile != "" {
		dirs, err := readPackageDirs(root, packagesFile)
		if err != nil {
			return f, err
		}
		f.pkgDirs = dirs
	}
	if diffBase != "" {
		changed, err := diffPortMapRows(root, diffBase)
		if err != nil {
			return f, err
		}
		f.changedPi = changed
	}
	return f, nil
}

// readPackageDirs reads newline-separated Go import paths or repo-relative directories from path.
func readPackageDirs(root, path string) (map[string]struct{}, error) {
	modPath := readModulePath(root)
	fh, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("-packages %s: %w", path, err)
	}
	defer func() { _ = fh.Close() }()

	dirs := map[string]struct{}{}
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		dirs[normalizePkgDir(line, modPath)] = struct{}{}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("-packages %s: %w", path, err)
	}
	return dirs, nil
}

// normalizePkgDir converts a Go import path (e.g. "github.com/Pi-in-Go/PiG/ai") or relative dir ("./ai/") into a clean repo-relative directory ("ai" or ".").
func normalizePkgDir(raw, modPath string) string {
	s := strings.TrimSpace(raw)
	if modPath != "" {
		if s == modPath {
			return "."
		}
		if rest, ok := strings.CutPrefix(s, modPath+"/"); ok {
			s = rest
		}
	}
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimSuffix(s, "/")
	if s == "" {
		return "."
	}
	return filepath.ToSlash(filepath.Clean(s))
}

func readModulePath(root string) string {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

// diffPortMapRows returns the set of Pi paths whose PORT_MAP.md row was added or modified relative to diffBase.
func diffPortMapRows(root, diffBase string) (map[string]struct{}, error) {
	//nolint:gosec // G204 (class a): program is literal git; args are fixed diff flags, a git revision ref, and the literal PORT_MAP path.
	cmd := exec.Command("git", "-C", root, "diff", "-U0", diffBase, "--", portMapFile)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("-diff-portmap %s: git diff %s: %w", diffBase, portMapFile, err)
	}
	return parsePortMapDiff(string(out)), nil
}

// parsePortMapDiff extracts Pi paths from added/modified table rows in a unified diff of PORT_MAP.md.
func parsePortMapDiff(diffText string) map[string]struct{} {
	changed := map[string]struct{}{}
	for line := range strings.SplitSeq(diffText, "\n") {
		if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
			continue
		}
		if m := rowRe.FindStringSubmatch(strings.TrimPrefix(line, "+")); m != nil {
			changed[m[1]] = struct{}{}
		}
	}
	return changed
}

// matches reports whether a derived row intersects the filter (its Pi path changed in PORT_MAP.md,
// or any of its cited Go files, hit Go files, or evidence test packages belong to pkgDirs).
func (f rowFilter) matches(r result) bool {
	if !f.active() {
		return true
	}
	if _, ok := f.changedPi[r.Row.Pi]; ok {
		return true
	}
	if len(f.pkgDirs) == 0 {
		return false
	}
	for _, file := range r.Cited {
		if _, ok := f.pkgDirs[filepath.ToSlash(filepath.Dir(file))]; ok {
			return true
		}
	}
	for _, file := range r.Hit {
		if _, ok := f.pkgDirs[filepath.ToSlash(filepath.Dir(file))]; ok {
			return true
		}
	}
	for _, testRef := range r.Tests {
		dir, _, _ := strings.Cut(testRef, "#")
		if _, ok := f.pkgDirs[filepath.ToSlash(filepath.Clean(dir))]; ok {
			return true
		}
	}
	return false
}
