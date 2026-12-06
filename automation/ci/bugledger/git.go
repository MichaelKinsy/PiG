// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// gitTimeout is a hang guard for git invocations: on this history, git log -U100000 and git rev-list take seconds on a warm cache, so 15 minutes only fires on a stuck process or consumer.
const gitTimeout = 15 * time.Minute

type repo struct {
	root string
	// commits holds the commit info of every commit HEAD reaches, read with one git log so the build does not spawn git per lookup. It is nil until prefetchCommits fills it; a miss falls back to git, which is what happens for every lookup without it.
	commits *commitCache
}

// commitCache is the prefetched commit info of the history of HEAD, keyed by full hash, with the hashes sorted so an abbreviation resolves against the history alone — what git makes of an abbreviation depends on every object the clone holds, and the ledger of a commit must not differ between two clones of it (see history.find).
type commitCache struct {
	infos map[string]commitInfo
	reach history
}

// lookupCommit returns the commit info of the name from the prefetched history: an exact full hash, or an abbreviation that names exactly one commit HEAD reaches. It reports false when the cache cannot answer, and the caller asks git.
func (r repo) lookupCommit(name string) (commitInfo, bool) {
	if r.commits == nil {
		return commitInfo{}, false
	}
	full, ok := r.commits.reach.find(name)
	if !ok {
		return commitInfo{}, false
	}
	ci, ok := r.commits.infos[full]
	return ci, ok
}

// prefetchCommits reads the commit info of every commit HEAD reaches with one git log. A record it cannot parse is left out of the cache, and commit falls back to git for that name, so a malformed message never invents an answer.
func (r *repo) prefetchCommits() error {
	out, err := r.git("log", "--format=%H%x00%ad%x00%at%x00%s%x00%b%x00", "--date=short", "HEAD")
	if err != nil {
		return err
	}
	c := &commitCache{infos: map[string]commitInfo{}}
	// A commit message cannot hold a NUL byte, so NUL frames every field and record: a body containing \x01 or a newline cannot end a record early. Git writes a newline after each record, which lands inside the next record's hash field; a hash is hex, so trimming it is exact.
	fields := strings.Split(out, "\x00")
	for i := 0; i+4 < len(fields); i += 5 {
		hash := strings.TrimLeft(fields[i], "\r\n")
		if !isFullHash(hash) {
			continue
		}
		secs, err := strconv.ParseInt(fields[i+2], 10, 64)
		if err != nil {
			continue
		}
		c.infos[hash] = commitInfo{Hash: hash, Date: fields[i+1], At: time.Unix(secs, 0).UTC(), Subject: fields[i+3], Body: strings.TrimSpace(fields[i+4])}
		c.reach = append(c.reach, hash)
	}
	slices.Sort(c.reach)
	r.commits = c
	return nil
}

// isFullHash reports whether s is the 40 lowercase hex digits of a full commit hash.
func isFullHash(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (r repo) git(args ...string) (string, error) {
	return r.gitWithTimeout(gitTimeout, args...)
}

func (r repo) gitWithTimeout(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	//nolint:gosec // G204 (class a): program is the literal git; args are each caller's subcommand and revisions, and resolve appends ^{commit} to a name taken from a commit trailer, so git rev-parse --verify cannot read it as an option.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", r.root}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	start := time.Now()
	err := cmd.Run()
	traceGit("git", args, time.Since(start))
	if err != nil {
		return "", gitCmdError(ctx, args, timeout, err, errb.String())
	}
	return out.String(), nil
}

// gitLines runs git and passes its standard output to fn one line at a time, without the newline, as strings.SplitSeq(out, "\n") would split what git returns (a final line the output does not end in a newline is passed too, and a trailing newline yields no empty last line). Unlike git it never holds the output: a command that prints every revision of a file with its whole text as context, as introductions does, is hundreds of megabytes, and buffering it, then copying it to a string, made the gate peak above 3 GB.
func (r repo) gitLines(args []string, fn func(line string)) error {
	return r.gitLinesWithTimeout(gitTimeout, args, fn)
}

func (r repo) gitLinesWithTimeout(timeout time.Duration, args []string, fn func(line string)) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	//nolint:gosec // G204 (class a): program is the literal git; args are each caller's subcommand and revisions.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", r.root}, args...)...)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return gitCmdError(ctx, args, timeout, err, errb.String())
	}
	in := bufio.NewReaderSize(pipe, 1<<16)
	var readErr error
	for {
		line, err := in.ReadString('\n')
		if line != "" {
			fn(strings.TrimSuffix(line, "\n"))
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}
	traceGit("gitLines", args, time.Since(start))
	if err := cmd.Wait(); err != nil {
		return gitCmdError(ctx, args, timeout, err, errb.String())
	}
	if readErr != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), readErr)
	}
	return nil
}

func gitCmdError(ctx context.Context, args []string, timeout time.Duration, err error, stderr string) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		subcmd := ""
		if len(args) > 0 {
			subcmd = " " + args[0]
		}
		return fmt.Errorf("git%s did not finish in %s: the host is slow or loaded, or the reader of its output is slow: %w", subcmd, timeout, ctx.Err())
	}
	return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr))
}

func (r repo) resolve(rev string) (string, bool) {
	out, err := r.git("rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(out), true
}

// releaseBaseline returns the first commit that added the changelog heading of release version. That commit is where the release shipped, so the ledger covers everything after it.
func (r repo) releaseBaseline(version string) (string, error) {
	out, err := r.git("log", "--reverse", "--format=%H", "-S## ["+version+"]", "--", "CHANGELOG.md")
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if first == "" {
		return "", fmt.Errorf("no commit adds the changelog heading for %s; the ledger needs the full history (fetch-depth: 0)", version)
	}
	return first, nil
}

type commitInfo struct {
	Hash string
	// Date is the author date in the author's own time zone, as the ledger shows it; At is the same moment as an instant.
	Date    string
	At      time.Time
	Subject string
	Body    string
}

func (r repo) commit(rev string) (commitInfo, error) {
	if ci, ok := r.lookupCommit(rev); ok {
		return ci, nil
	}
	out, err := r.git("show", "-s", "--format=%H%x00%ad%x00%at%x00%s%x00%b", "--date=short", rev)
	if err != nil {
		return commitInfo{}, err
	}
	parts := strings.SplitN(out, "\x00", 5)
	if len(parts) != 5 {
		return commitInfo{}, fmt.Errorf("unexpected git show output for %s", rev)
	}
	secs, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return commitInfo{}, fmt.Errorf("git show %s: author time %q: %w", rev, parts[2], err)
	}
	return commitInfo{Hash: parts[0], Date: parts[1], At: time.Unix(secs, 0).UTC(), Subject: parts[3], Body: strings.TrimSpace(parts[4])}, nil
}

// maxGitArgBytes keeps a git command line below the 32,767-byte limit Windows puts on CreateProcess, with room for "git -C <root> log ..." around the hashes. One batch of hashes stays well under it on every platform.
const maxGitArgBytes = 16 << 10

// authorInstants returns the author instant of each of the commits the abbreviated or full hashes name, keyed by full hash. The hashes travel in batches whose command line stays under maxGitArgBytes, because Windows rejects a longer one outright — the ledger of every commit in the document is one call's worth of hashes and used to fail `make bug-ledger` there with "The filename or extension is too long". A hash the repository does not hold is left out.
func (r repo) authorInstants(hashes []string) (map[string]time.Time, error) {
	found := map[string]time.Time{}
	for start := 0; start < len(hashes); {
		end, bytes := start, 0
		for end < len(hashes) && (end == start || bytes+len(hashes[end])+1 <= maxGitArgBytes) {
			bytes += len(hashes[end]) + 1
			end++
		}
		args := append([]string{"log", "--no-walk=unsorted", "--ignore-missing", "--format=%H %at"}, hashes[start:end]...)
		out, err := r.git(append(args, "--")...)
		if err != nil {
			return nil, err
		}
		for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
			hash, secs, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			n, err := strconv.ParseInt(secs, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("git log: author time %q of %s: %w", secs, hash, err)
			}
			found[hash] = time.Unix(n, 0).UTC()
		}
		start = end
	}
	return found, nil
}
