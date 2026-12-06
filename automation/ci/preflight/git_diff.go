// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// filesFromGit fetches the PR's base and head commits with --filter=blob:none --no-tags --depth=1
// and builds the full []prFile list from git diff --raw --no-abbrev -z -M when the PR exceeds
// GitHub's 3,000-file REST API cap.
func (f *fetcher) filesFromGit(ctx context.Context) ([]prFile, error) {
	d := f.d
	var dir string
	var cleanup bool
	if f.o.work != "" {
		dir = filepath.Join(f.o.work, "diff")
		if err := os.RemoveAll(dir); err != nil {
			return nil, err
		}
	} else {
		var err error
		dir, err = os.MkdirTemp("", "preflight-diff-*")
		if err != nil {
			return nil, err
		}
		cleanup = true
	}
	if cleanup {
		defer func() { _ = os.RemoveAll(dir) }()
	}

	remote := strings.TrimSuffix(f.o.gitBase, "/") + "/" + d.Repo
	baseRef := d.Pull.Base.SHA
	headRef := d.Pull.Head.SHA
	if baseRef == "" || headRef == "" {
		return nil, fmt.Errorf("missing base (%q) or head (%q) SHA for git diff fallback", baseRef, headRef)
	}

	initSteps := [][]string{
		{"init", "-q", dir},
		{"-C", dir, "remote", "add", "origin", remote},
	}
	if err := runGit(ctx, f.o.gitBase, f.o.token, initSteps); err != nil {
		return nil, err
	}

	// Prefer fetching exact base/head commits with blobless depth=1; fall back to named refs if the
	// remote disallows fetching raw SHAs directly.
	if err := runGit(ctx, f.o.gitBase, f.o.token, [][]string{
		{"-C", dir, "fetch", "-q", "--filter=blob:none", "--no-tags", "--depth=1", "origin", baseRef, headRef},
	}); err != nil {
		baseSpec := "+refs/heads/" + d.Pull.Base.Ref + ":refs/preflight/base"
		headSpec := fmt.Sprintf("+refs/pull/%d/head:refs/preflight/head", d.PR)
		if err2 := runGit(ctx, f.o.gitBase, f.o.token, [][]string{
			{"-C", dir, "fetch", "-q", "--filter=blob:none", "--no-tags", "--depth=1", "origin", baseSpec, headSpec},
		}); err2 != nil {
			return nil, fmt.Errorf("git fetch for diff fallback failed: %w (ref fallback: %w)", err, err2)
		}
		baseRef = "refs/preflight/base"
		headRef = "refs/preflight/head"
	}

	out, err := gitAuth(ctx, f.o.gitBase, f.o.token, "-C", dir, "diff", "--raw", "--no-abbrev", "-z", "-M", baseRef, headRef)
	if err != nil {
		return nil, fmt.Errorf("git diff --raw failed: %w\n%s", err, out)
	}
	files, err := parseRawDiffZ(out)
	if err != nil {
		return nil, err
	}
	logf(f.log, "files: loaded %d changed file(s) via git diff fallback (API cap %d)", len(files), maxFiles)
	return files, nil
}

// parseRawDiffZ parses the NUL-delimited output of `git diff --raw --no-abbrev -z -M`.
// Each entry has the form:
//
//	:<oldmode> <newmode> <oldsha> <newsha> <status>\0<path>\0
//
// or, for renames/copies (Rxxx / Cxxx):
//
//	:<oldmode> <newmode> <oldsha> <newsha> <status>\0<oldpath>\0<newpath>\0
func parseRawDiffZ(out string) ([]prFile, error) {
	if out == "" {
		return nil, nil
	}
	parts := strings.Split(out, "\x00")
	var files []prFile
	for i := 0; i < len(parts); {
		hdr := parts[i]
		if hdr == "" {
			i++
			continue
		}
		if !strings.HasPrefix(hdr, ":") {
			return nil, fmt.Errorf("unexpected git diff --raw header %q", hdr)
		}
		fields := strings.Fields(hdr[1:])
		if len(fields) != 5 {
			return nil, fmt.Errorf("malformed git diff --raw header %q", hdr)
		}
		newSHA := fields[3]
		rawStatus := fields[4]
		code := rawStatus[0]
		switch code {
		case 'R', 'C':
			if i+2 >= len(parts) {
				return nil, fmt.Errorf("truncated rename/copy entry in git diff --raw")
			}
			oldPath, newPath := parts[i+1], parts[i+2]
			i += 3
			status := "renamed"
			if code == 'C' {
				status = "copied"
			}
			changes := 1
			if rawStatus == "R100" {
				changes = 0
			}
			files = append(files, prFile{
				Filename:         newPath,
				PreviousFilename: oldPath,
				Status:           status,
				SHA:              newSHA,
				Changes:          changes,
			})
		default:
			if i+1 >= len(parts) {
				return nil, fmt.Errorf("truncated entry in git diff --raw")
			}
			path := parts[i+1]
			i += 2
			files = append(files, prFile{
				Filename: path,
				Status:   mapGitDiffStatus(code),
				SHA:      newSHA,
				Changes:  1,
			})
		}
	}
	return files, nil
}

func mapGitDiffStatus(code byte) string {
	switch code {
	case 'A':
		return "added"
	case 'D':
		return "removed"
	case 'M':
		return "modified"
	case 'T':
		return "changed"
	default:
		return "modified"
	}
}
