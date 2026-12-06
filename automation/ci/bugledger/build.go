// SPDX-License-Identifier: MIT

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	fixSubject = regexp.MustCompile(`(?i)^(fix(es|ed)?\b|[\w/().-]+: fix(es|ed)?\b)`)
	prNumber   = regexp.MustCompile(`\(#(\d+)\)`)
	trailerRE  = regexp.MustCompile(`(?m)^Bug-Ledger:\s*(exempt|see)\s+(.+?)\s*$`)
	// shipped excludes paths that never reach a user: tests, evidence, documents, generated records and tooling.
	notShipped = regexp.MustCompile(`(^|/)(testdata|node_modules)/|^(docs|parity|test|tests|changelog\.d|handoffs|plans|automation|\.github|bench|evals|examples)/|^Makefile$|_test\.go$|\.test\.(mjs|ts|js)$|\.(md|mk|json|toml|tsv|txt|ya?ml|lock|sum)$`)
)

func shipped(path string) bool { return !notShipped.MatchString(path) }

// exemptions reads automation/ci/bugledger/exempt.txt: "<commit> <category>: <reason>" lines for fix-titled commits that are not product bugs.
func exemptions(root string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(root, "automation", "ci", "bugledger", "exempt.txt"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for l := range strings.SplitSeq(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		h, reason, ok := strings.Cut(l, " ")
		if !ok || len(h) < 10 || !strings.Contains(reason, ":") && !strings.HasPrefix(reason, "see ") {
			return nil, fmt.Errorf("exempt.txt: %q must be \"<commit> <category>: <reason>\" or \"<commit> see <commit>\"", l)
		}
		out[h] = strings.TrimSpace(reason)
	}
	return out, nil
}

// uncreditedTests reads automation/ci/bugledger/uncredited-tests.txt: "<commit> <test-file>::<TestName>: <reason>" lines for a test that a fix commit adds, edits or names and that does not guard the commit's bug.
func uncreditedTests(root string) (map[string][]string, error) {
	data, err := os.ReadFile(filepath.Join(root, "automation", "ci", "bugledger", "uncredited-tests.txt"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for l := range strings.SplitSeq(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		h, rest, _ := strings.Cut(l, " ")
		ref, reason, ok := strings.Cut(rest, ": ")
		if !ok || len(h) < 10 || !strings.Contains(ref, "::") || strings.TrimSpace(reason) == "" {
			return nil, fmt.Errorf("uncredited-tests.txt: %q must be \"<commit> <test-file>::<TestName>: <reason>\"", l)
		}
		out[h] = append(out[h], ref)
	}
	return out, nil
}

type builder struct {
	r     repo
	root  string
	since string
	base  string
	idx   testIndex
	// moved maps the tests a fix commit adds to where a later commit moved or renamed them; see moved-tests.txt.
	moved movedTests
	// uncredited maps a fix commit to the tests it touches that do not guard its bug; see uncredited-tests.txt.
	uncredited map[string][]string
	order      map[string]int
	entries    []*Entry
	rank       map[*Entry]int
	// prior is the committed ledger. Its entries stand in for history this clone lacks; see inherit.
	prior []Entry
	// reach is every commit reachable from HEAD.
	reach history
	// divs is the divergence records of the tree, by number.
	divs map[string]divergence
	// wrote caches the commit hashes each commit wrote into the committed ledger; see ledgerHashes.
	wrote map[string]map[string]bool
	// baseDivs caches the baseline's copy of each divergence record file, keyed by path, so addedSinceBase reads it once per path instead of once per divergence id.
	baseDivs map[string]baseDiv
	// kept marks the entries copied from prior; their commits and tests are not recomputed.
	kept map[*Entry]bool
	// anchor is the commit that wrote each release note; its message may cite divergences of the other notes it wrote.
	anchor map[*Entry]string
	tests  map[string][]string
	lanes  map[string][]laneCommit
	// files caches the number of files each commit touches.
	files map[string]int
	// replaced maps the full sha a Fix-Commit trailer of HEAD's history names to the commit that carries it; see replacedCommits.
	replaced map[string]string
}

// history is the full hashes of the commits HEAD reaches, sorted. A name is looked up among them alone: what git makes of an abbreviation, and whether it finds a commit at all, depends on every object the clone holds, the commits of other branches included, and the ledger of a commit must not differ between two clones of it.
type history []string

// has reports whether the history holds a commit that hash names in full or abbreviates.
func (h history) has(hash string) bool {
	i, _ := slices.BinarySearch(h, hash)
	return i < len(h) && strings.HasPrefix(h[i], hash)
}

// find returns the one commit of the history that name names in full or abbreviates.
func (h history) find(name string) (string, bool) {
	i, _ := slices.BinarySearch(h, name)
	if name == "" || i >= len(h) || !strings.HasPrefix(h[i], name) || (i+1 < len(h) && strings.HasPrefix(h[i+1], name)) {
		return "", false
	}
	return h[i], true
}

// inHistory reports whether the commit named by a short hash is reachable from HEAD.
func (b *builder) inHistory(hash string) bool {
	return len(hash) >= 10 && b.reach.has(hash)
}

// inherit returns a copy of the committed entry that matches, when that entry names a commit missing from this history. A squash landing replaces the development commits with one commit, so neither the fix commits, their tests, nor the class their messages imply can be recomputed there; the committed entry, generated on the full history, is kept, less any test the tree no longer declares. On the history that holds every commit nothing is inherited and every entry is recomputed.
func (b *builder) inherit(match func(Entry) bool) *Entry {
	for _, p := range b.prior {
		if !match(p) || !slices.ContainsFunc(p.Commits, func(c Commit) bool { return !b.inHistory(c.Hash) }) {
			continue
		}
		e := p
		e.Commits = slices.Clone(p.Commits)
		// A test the tree no longer declares (a port that renamed or retired it) cannot be recomputed from history either, so the entry follows moved-tests.txt to the test it became, or drops it instead of failing the check on a guard that was replaced.
		e.Tests = recordedTests(b.r.root, b.moved, p.Tests)
		// A paragraph that reports how the fix was checked is not its cause (see readMessage), and the message that could say more is not in this history.
		if e.CauseFrom == "commit" && evidenceHead.MatchString(e.RootCause) {
			e.RootCause, e.CauseFrom = "", ""
		}
		return &e
	}
	return nil
}

// keptRank orders an inherited entry by the date of its first commit. The development history ordered it by the exact commit time, so regenerating on a squash landing can reorder entries of nearby days; -check without -strict, the CI gate, ignores order.
func keptRank(e *Entry) int {
	if len(e.Commits) == 0 {
		return pendingRank
	}
	t, err := time.Parse("2006-01-02", e.Commits[0].Date)
	if err != nil {
		return pendingRank
	}
	return int(t.Unix())
}

// filesTouched counts the files commit hash changes; for a merge, the files it brings in over its first parent.
func (b *builder) filesTouched(hash string) (int, error) {
	if n, ok := b.files[hash]; ok {
		return n, nil
	}
	out, err := b.r.git("show", "--format=", "--name-only", "--no-renames", "-m", "--first-parent", hash)
	if err != nil {
		return 0, err
	}
	n := 0
	for l := range strings.SplitSeq(out, "\n") {
		if l != "" {
			n++
		}
	}
	b.files[hash] = n
	return n, nil
}

// prefetchFileCounts reads the file count of every non-merge commit since the baseline with one git log, so the maxCommitFiles gate does not spawn git once per commit. A merge or a commit outside the range has no entry here, and filesTouched counts it on demand.
func (b *builder) prefetchFileCounts() error {
	out, err := b.r.git("log", "--no-merges", "--name-only", "--no-renames", "--format=\x02%H", b.base+"..HEAD")
	if err != nil {
		return err
	}
	for chunk := range strings.SplitSeq(out, "\x02") {
		if chunk == "" {
			continue
		}
		hash, files, _ := strings.Cut(chunk, "\n")
		hash = strings.TrimSpace(hash)
		if !isFullHash(hash) {
			continue
		}
		n := 0
		for l := range strings.SplitSeq(files, "\n") {
			if l != "" {
				n++
			}
		}
		b.files[hash] = n
	}
	return nil
}

// testsOf returns the tests commit hash adds or names for entry. It refuses a commit that touches more than maxCommitFiles files: that is a squash or a merge, and its tests belong to everything it carries, not to the entry.
func (b *builder) testsOf(entry *Entry, hash, message string) ([]string, error) {
	n, err := b.filesTouched(hash)
	if err != nil {
		return nil, err
	}
	if n > maxCommitFiles {
		return nil, b.squashError(entry, hash, n)
	}
	if t, ok := b.tests[hash]; ok {
		return slices.Clone(t), nil
	}
	t, err := testsOfCommit(b.r, b.idx, b.moved, hash, message)
	if err != nil {
		return nil, err
	}
	for commit, refs := range b.uncredited {
		if sameCommit(hash, commit) {
			t = slices.DeleteFunc(t, func(ref string) bool { return slices.Contains(refs, ref) })
		}
	}
	b.tests[hash] = t
	return slices.Clone(t), nil
}

// squashError says which entry would have been credited with the tests of the squash or merge commit hash, and how to name the commit that really fixed it.
func (b *builder) squashError(e *Entry, hash string, files int) error {
	label := fmt.Sprintf("%s %q", e.Origin, clip(e.Title, 80))
	fix := "name the commit that fixed it with a <!-- fix: <commit> --> marker at the end of its changelog bullet"
	if e.Origin == "commit" {
		fix = "if it fixes no product bug, give it a \"Bug-Ledger: exempt <category>: <reason>\" trailer or an exempt.txt line; otherwise split it into commits that each fix one bug"
	}
	return fmt.Errorf("%s: commit %s touches %d files, more than the %d a fix commit may touch: it is a squash or a merge, and attributing its tests would credit this entry with the tests of everything the commit carries; %s", label, hash[:min(len(hash), 10)], files, maxCommitFiles, fix)
}

func (b *builder) commitRef(hash string) (Commit, error) {
	ci, err := b.r.commit(hash)
	if err != nil {
		return Commit{}, err
	}
	c := Commit{Hash: ci.Hash[:10], Date: ci.Date, at: ci.At}
	if m := prNumber.FindStringSubmatch(ci.Subject); m != nil {
		c.PR = m[1]
	}
	return c, nil
}

func (b *builder) message(hash string) (string, error) {
	ci, err := b.r.commit(hash)
	if err != nil {
		return "", err
	}
	return ci.Subject + "\n\n" + ci.Body, nil
}

func (b *builder) addCommit(e *Entry, hash string) error {
	c, err := b.commitRef(hash)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(e.Commits, func(x Commit) bool { return x.Hash == c.Hash }) {
		e.Commits = append(e.Commits, c)
	}
	return nil
}

func (b *builder) rankOf(hash string) int {
	if n, ok := b.order[hash]; ok {
		return n
	}
	if out, err := b.r.git("show", "-s", "--format=%at", hash); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(out)); err == nil {
			b.order[hash] = n
			return n
		}
	}
	return pendingRank
}

// pendingRank sorts an entry whose fix is not committed after every committed one.
const pendingRank = math.MaxInt

// build assembles the ledger of the repository under root for the releases after since.
func build(root, since string) (*Ledger, error) {
	defer traceReport()
	r := repo{root: root}
	// The ledger reads the history of HEAD. While a merge is in progress the tree already holds the other side's changelog and divergence records but HEAD's history lacks its commits, so a ledger written then misses their fixes and fails the check once the merge is committed.
	if _, merging := r.resolve("MERGE_HEAD"); merging {
		return nil, fmt.Errorf("a merge is in progress: commit the merge first, then regenerate the ledger, which reads the history of HEAD")
	}
	// A shallow clone cuts the history at its boundary, and git then shows each boundary commit as a root that adds every file of the tree: a two-file fix reads as a squash of ~20,000 files and the check fails on the wrong commit. The ledger needs the full history (fetch-depth: 0).
	if shallow, err := r.git("rev-parse", "--is-shallow-repository"); err == nil && strings.TrimSpace(shallow) == "true" {
		return nil, fmt.Errorf("the repository is a shallow clone, so its oldest commits read as squashes that add every file: fetch the full history (git fetch --unshallow, or fetch-depth: 0 in CI) and run the ledger again")
	}
	base, err := tracePhase("releaseBaseline", func() (string, error) {
		return r.releaseBaseline(since)
	})
	if err != nil {
		return nil, err
	}
	if err := tracePhaseErr("prefetchCommits", r.prefetchCommits); err != nil {
		return nil, err
	}
	b := &builder{r: r, root: root, since: since, base: base, rank: map[*Entry]int{}, kept: map[*Entry]bool{}, anchor: map[*Entry]string{}, tests: map[string][]string{}, files: map[string]int{}, lanes: map[string][]laneCommit{}}
	if err := tracePhaseErr("prefetchFileCounts", b.prefetchFileCounts); err != nil {
		return nil, err
	}
	if b.idx, err = tracePhase("buildTestIndex", func() (testIndex, error) {
		return buildTestIndex(root)
	}); err != nil {
		return nil, err
	}
	if b.moved, err = loadMovedTests(root); err != nil {
		return nil, err
	}
	if b.uncredited, err = uncreditedTests(root); err != nil {
		return nil, err
	}
	if prior, _, err := readCommitted(root); err == nil {
		b.prior = prior.Entries
	}
	all, err := tracePhase("rev-list", func() (string, error) {
		return r.git("rev-list", "HEAD")
	})
	if err != nil {
		return nil, err
	}
	b.reach = strings.Fields(all)
	slices.Sort(b.reach)
	divPath := ""
	if p, text, ok := divergenceFile(root); ok {
		divPath, b.divs = p, parseDivergences(text)
	}
	list, err := tracePhase("log-order", func() (string, error) {
		return r.git("log", "--no-merges", "--format=%H %at", base+"..HEAD")
	})
	if err != nil {
		return nil, err
	}
	b.order = map[string]int{}
	for l := range strings.SplitSeq(list, "\n") {
		h, at, ok := strings.Cut(l, " ")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(at)
		if err != nil {
			return nil, fmt.Errorf("commit time of %s: %w", h, err)
		}
		b.order[h] = n
	}
	cur, err := tracePhase("currentFixed", func() ([]bullet, error) {
		return currentFixed(root, since)
	})
	if err != nil {
		return nil, err
	}
	var first map[string]intro
	err = tracePhaseErr("introductions", func() error {
		var err error
		first, _, err = introductions(r, base, since)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err = tracePhaseErr("releaseNoteEntries", func() error {
		return b.releaseNoteEntries(cur, first)
	}); err != nil {
		return nil, err
	}
	if err = tracePhaseErr("checkAttribution", b.checkAttribution); err != nil {
		return nil, err
	}
	if err = tracePhaseErr("divergenceEntries", func() error {
		return b.divergenceEntries(b.divs, divPath)
	}); err != nil {
		return nil, err
	}
	exempt, err := tracePhase("commitEntries", b.commitEntries)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(b.entries, func(i, j int) bool { return b.rank[b.entries[i]] < b.rank[b.entries[j]] })
	l := &Ledger{Since: since, Exempt: exempt, reach: b.reach}
	used := map[string]int{}
	for _, e := range b.entries {
		if b.kept[e] {
			used[e.ID]++
		}
	}
	for _, e := range b.entries {
		if !b.kept[e] {
			e.ID = entryID(e, used)
		}
		slices.SortFunc(e.Commits, func(x, y Commit) int { return strings.Compare(x.Date+x.Hash, y.Date+y.Hash) })
		if e.Tests == nil {
			e.Tests = []string{}
		}
		b.classify(e)
		l.Entries = append(l.Entries, *e)
	}
	refs, err := tracePhase("divergenceRefs", func() ([]DivergenceRef, error) {
		return b.divergenceRefs(b.divs, divPath, l.Entries)
	})
	if err != nil {
		return nil, err
	}
	l.Divergences = refs
	return l, nil
}

// divergenceRefs lists the divergence records added since the baseline, each with the entry of the Pi defect it fixes or none.
func (b *builder) divergenceRefs(divs map[string]divergence, path string, entries []Entry) ([]DivergenceRef, error) {
	entryOf := map[string]string{}
	for _, e := range entries {
		if e.Divergence != "" {
			entryOf[e.Divergence] = e.ID
		}
	}
	var ids []string
	for id := range divs {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, cmpID)
	refs := []DivergenceRef{}
	for _, id := range ids {
		added, err := b.addedSinceBase(path, id)
		if err != nil {
			return nil, err
		}
		if added {
			refs = append(refs, DivergenceRef{ID: id, Title: clip(strings.TrimSuffix(divs[id].Title, "."), 110), Entry: entryOf[id]})
		}
	}
	return refs, nil
}

// locate finds the commit that wrote a release note. A note the fold into CHANGELOG.md reworded matches its fragment by word overlap. A fragment is preferred to the fold because a fragment is written by the commit that fixes the bug.
func (b *builder) locate(first map[string]intro, text string) string {
	if in, ok := first[text]; ok && in.Fragment {
		return in.Hash
	}
	words := wordSet(text)
	best, bestScore := "", 0.0
	// Two fragments that score alike and were written in the same second are told apart by their text, not by the order a map lists them in.
	keys := make([]string, 0, len(first))
	for k := range first {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		in := first[k]
		if !in.Fragment || k == text {
			continue
		}
		if s := jaccard(words, wordSet(k)); s > bestScore || (s == bestScore && best != "" && b.rankOf(in.Hash) < b.rankOf(best)) {
			best, bestScore = in.Hash, s
		}
	}
	if bestScore >= 0.6 {
		return best
	}
	if in, ok := first[text]; ok {
		return in.Hash
	}
	return ""
}

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range wordRE.FindAllString(strings.ToLower(s), -1) {
		if len(w) >= 3 {
			out[w] = true
		}
	}
	return out
}

func jaccard(a, b map[string]bool) float64 {
	inter := 0
	for w := range a {
		if b[w] {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// minRelevance is the score a commit needs to count as work on a release note when its lane carries several.
const minRelevance = 4

func (b *builder) releaseNoteEntries(cur []bullet, first map[string]intro) error {
	var notes []string
	seen := map[string]bool{}
	var uniq []bullet
	for _, bl := range cur {
		if !seen[bl.Text] && bl.Text != "" {
			seen[bl.Text] = true
			uniq = append(uniq, bl)
			notes = append(notes, bl.Text)
		}
	}
	generic := genericTokens(notes)
	claimed := map[string]bool{}
	for _, n := range notes {
		for d := range citedDivergences(n) {
			claimed[d] = true
		}
	}
	located := map[string]string{}
	notesAt := map[string]int{}
	for _, bl := range uniq {
		if len(bl.Fix) == 0 {
			if h := b.locate(first, bl.Text); h != "" {
				located[bl.Text] = h
				notesAt[h]++
			}
		}
	}
	for _, bl := range uniq {
		kept, err := b.keptNote(bl)
		if err != nil {
			return err
		}
		if kept != nil {
			if err := b.applyStated(kept, bl); err != nil {
				return err
			}
			b.entries = append(b.entries, kept)
			b.kept[kept] = true
			b.rank[kept] = keptRank(kept)
			continue
		}
		e := &Entry{Note: bl.Text, Origin: "release note", FixedIn: bl.Version, Commits: []Commit{}, Tests: []string{}}
		e.Title = titleOf(bl.Text)
		rank := pendingRank
		var messages, fixMessages []string
		if len(bl.Fix) > 0 {
			if err := b.explicitFix(e, bl, &messages, &rank); err != nil {
				return err
			}
			fixMessages = messages
		} else if h := located[bl.Text]; h != "" {
			rank = b.rankOf(h)
			if len(h) >= 10 {
				b.anchor[e] = h[:10]
			}
			lane, err := b.laneOf(h)
			if err != nil {
				return err
			}
			fix, testers, fromNote := pickLane(lane, h, bl.Text, generic, claimed, notesAt[h] > 1)
			if fromNote {
				e.CommitsFrom = "release note"
			}
			for _, c := range fix {
				if err := b.addCommit(e, c.Hash); err != nil {
					return err
				}
				messages = append(messages, c.Message)
			}
			// A small lane counts every commit as part of the fix; only a commit that talks about the note decides its class.
			nt := noteTokens(bl.Text)
			for _, c := range fix {
				if !fromNote && relevance(nt, generic, c) >= minRelevance {
					fixMessages = append(fixMessages, c.Message)
				}
			}
			// A bullet that names its tests takes no test from a commit, so no commit is read for them.
			for _, c := range append(slices.Clone(fix), testers...) {
				if len(bl.Tests) > 0 {
					break
				}
				tests, err := b.testsOf(e, c.Hash, c.Message)
				if err != nil {
					return err
				}
				for _, t := range tests {
					if !slices.Contains(e.Tests, t) {
						e.Tests = append(e.Tests, t)
					}
				}
			}
			slices.Sort(e.Tests)
		}
		symptom, _ := symptomOf(bl.Text)
		e.Symptom = symptom
		e.RootCause, e.CauseFrom = rootCauseOf(messages, bl.Text)
		e.Class = classOf(bl.Text, fixMessages)
		if err := b.applyStated(e, bl); err != nil {
			return err
		}
		b.entries = append(b.entries, e)
		b.rank[e] = rank
	}
	return nil
}

// classOf is ClassPiPort when the release note says Pi shipped the fix, or a fix commit says it ports or follows a Pi release; otherwise ClassOwn.
func classOf(note string, fixMessages []string) string {
	if piPortRE.MatchString(note) {
		return ClassPiPort
	}
	for _, m := range fixMessages {
		if piPortCommit.MatchString(portHead(m)) {
			return ClassPiPort
		}
	}
	return ClassOwn
}

// fixTrailerRE is the trailer a squash commit carries for each commit it replaced: "Fix-Commit: <full sha>". Only the 40 hex digits name one commit; an abbreviation does not.
var fixTrailerRE = regexp.MustCompile(`(?m)^Fix-Commit: ([0-9a-f]{40})[ \t]*$`)

// replacedCommits maps the full sha each Fix-Commit trailer of HEAD's history names to the commit that carries the trailer.
func (b *builder) replacedCommits() (map[string]string, error) {
	if b.replaced != nil {
		return b.replaced, nil
	}
	out, err := b.r.git("log", "HEAD", "--grep=^Fix-Commit: ", "--format=%H%x00%B%x01")
	if err != nil {
		return nil, err
	}
	b.replaced = map[string]string{}
	for entry := range strings.SplitSeq(out, "\x01") {
		commit, body, ok := strings.Cut(strings.TrimSpace(entry), "\x00")
		if !ok {
			continue
		}
		for _, m := range fixTrailerRE.FindAllStringSubmatch(body, -1) {
			if _, taken := b.replaced[m[1]]; !taken {
				b.replaced[m[1]] = commit
			}
		}
	}
	return b.replaced, nil
}

// resolveFix returns the commit of HEAD's history that a fix marker names. A commit HEAD reaches is itself. A commit a squash removed from the history is the squash commit whose "Fix-Commit: <full sha>" trailer names it, so the ledger attributes the squash's diff to the entry; a marker whose prefix fits the trailers of two different commits resolves to neither. Any other name resolves to nothing, whether or not the clone holds a commit of that name: one clone holds the commits of other branches and another does not, and both must write the same ledger.
func (b *builder) resolveFix(name string) (string, bool) {
	if full, ok := b.reach.find(name); ok {
		return full, true
	}
	if len(name) >= 7 {
		if replaced, err := b.replacedCommits(); err == nil {
			found := ""
			for sha := range replaced {
				if strings.HasPrefix(sha, name) {
					if found != "" && found != sha {
						found = ""
						break
					}
					found = sha
				}
			}
			if found != "" {
				return replaced[found], true
			}
		}
	}
	return "", false
}

// keptNote returns the committed entry of a bullet when that entry stands in for history this clone lacks (see inherit), and nil when the entry is computed from the history.
//
// A bullet whose fix marker names commits of HEAD's history is computed from them, and its committed entry does not stand in. An entry generated before a rebase or a re-pick names the commits of the branch as it was, which no reader of this history can find, while the marker names the commits that replaced them; keeping the entry kept the old hashes for ever. One commit a marker names is not the fix itself: the squash that landed the fix together with its ledger entry, at which a release fold re-points the marker so that it stays reachable. That commit's diff wrote the entry's own commit into the committed ledger. The entry then keeps the commits and tests of its own fix, because the squash's diff is everything it landed.
func (b *builder) keptNote(bl bullet) (*Entry, error) {
	recorded := func(version string) func(Entry) bool {
		return func(p Entry) bool { return p.Origin == "release note" && p.Note == bl.Text && p.FixedIn == version }
	}
	kept := b.inherit(recorded(bl.Version))
	// The fold of a fragment into CHANGELOG.md moves the bullet from "Unreleased" to its release. The new version does not say which tests guard this fix, so the entry the fragment had keeps its own.
	if kept == nil && bl.Version != "Unreleased" {
		if kept = b.inherit(recorded("Unreleased")); kept != nil {
			kept.FixedIn = bl.Version
		}
	}
	if kept == nil || len(bl.Fix) == 0 {
		return kept, nil
	}
	for _, name := range bl.Fix {
		full, ok := b.resolveFix(name)
		if !ok {
			// The marker names a commit this history lacks, as the entry does: a squash landing whose marker was left as it was.
			return kept, nil
		}
		wrote, err := b.ledgerHashes(full)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(kept.Commits, func(c Commit) bool { return !b.inHistory(c.Hash) && wrote[c.Hash] }) {
			return kept, nil
		}
	}
	return nil, nil
}

// applyStated gives an entry what its bullet states outright, as written and in place of whatever the fix commits say: the cause of a cause marker and the tests of a tests marker.
func (b *builder) applyStated(e *Entry, bl bullet) error {
	e.stated = stated{file: bl.File}
	if bl.Cause != "" {
		e.RootCause, e.CauseFrom, e.stated.cause = bl.Cause, "release note", true
	}
	if bl.Evidence != "" {
		e.Evidence, e.stated.evidence = bl.Evidence, true
	}
	if len(bl.Tests) == 0 {
		return nil
	}
	e.Tests, e.stated.tests = nil, true
	for _, name := range bl.Tests {
		ref, ok := statedTest(b.root, b.idx, b.moved, nil, name)
		switch {
		case ok && !slices.Contains(e.Tests, ref):
			e.Tests = append(e.Tests, ref)
		case !ok && bl.File != "CHANGELOG.md":
			// A fragment can still be edited. CHANGELOG.md is not edited after the fold, so there a test a later change retired is dropped as a recorded test is.
			return fmt.Errorf("%s: the tests marker of %q names %s, which is no test of the tree: write a Go test name that one file declares, <file>::<Name>, a parity scenario <area>/<nn-name>, or the path of a test file", bl.File, clip(bl.Text, 80), name)
		}
	}
	slices.Sort(e.Tests)
	return nil
}

// classify sets the impact and the platform of an entry from the text they are read from: the release note, the title of the fix commit, or the symptom of the divergence record. Both are functions of that text alone, so an entry kept from the committed ledger takes them again from the rules as they are now; a kept class would outlive the rule that chose it.
func (b *builder) classify(e *Entry) {
	text := e.Note
	switch e.Origin {
	case "commit":
		text = e.Symptom
	case "divergence":
		d, ok := b.divs[e.Divergence]
		if !ok {
			return
		}
		text = d.symptom()
	}
	e.Impact, e.Platform = impactOf(text), platformOf(text)
}

// explicitFix records the commits a release note names as its fix, with the tests each adds or names. A bullet that names its tests takes none from a commit, so a commit is not read for them.
func (b *builder) explicitFix(e *Entry, bl bullet, messages *[]string, rank *int) error {
	for _, name := range bl.Fix {
		full, ok := b.resolveFix(name)
		if !ok {
			return fmt.Errorf("%s: the fix marker of %q names %s, which is not a commit HEAD reaches, and no commit of HEAD's history carries a \"Fix-Commit: <full sha>\" trailer for it (a rebase, squash or amend replaced it): name the commit that replaced it, git log --oneline -- <the code the bullet describes>", bl.File, clip(bl.Text, 80), name)
		}
		if err := b.addCommit(e, full); err != nil {
			return err
		}
		msg, err := b.message(full)
		if err != nil {
			return err
		}
		*messages = append(*messages, msg)
		if n := b.rankOf(full); n < *rank {
			*rank = n
		}
		if len(bl.Tests) > 0 {
			continue
		}
		tests, err := b.testsOf(e, full, msg)
		if err != nil {
			return err
		}
		for _, t := range tests {
			if !slices.Contains(e.Tests, t) {
				e.Tests = append(e.Tests, t)
			}
		}
	}
	slices.Sort(e.Tests)
	return nil
}

var mergeRepair = regexp.MustCompile(`(?i)\bmerge\b|\brevert\b|\bregenerate\b`)

// pickLane chooses, from the commits of the lane that carried a release note, the commits that fixed it and the commits whose tests guard it. A fix commit changes shipped code and talks about the note. When no commit of a lane with several commits does, the commit that wrote the note stands in for the fix, and fromNote is true.
//
// A divergence number is an identity, not a word: a commit whose message cites divergences that other notes of the ledger claim, and not this note's, belongs to those notes and never to this one; a note that cites a divergence takes only the commits that cite it. claimed is every divergence number some note cites. shared is true when the commit that wrote the note wrote other notes too, so a short lane says nothing about which of them a commit fixed.
func pickLane(lane []laneCommit, noteCommit, note string, generic map[string]bool, claimed map[string]bool, shared bool) (fix, testers []laneCommit, fromNote bool) {
	nt := noteTokens(note)
	small := len(lane) <= 3 && !shared
	cited := citedDivergences(note)
	if len(cited) > 0 {
		var own []laneCommit
		for _, c := range lane {
			if intersects(citedDivergences(c.Message), cited) {
				own = append(own, c)
			}
		}
		// The commit that wrote the note stays as the anchor even when its message cites nothing.
		for _, c := range lane {
			if c.Hash == noteCommit && !slices.ContainsFunc(own, func(o laneCommit) bool { return o.Hash == c.Hash }) {
				own = append(own, c)
			}
		}
		lane, small = own, false
	}
	var anchor laneCommit
	for _, c := range lane {
		if c.Hash == noteCommit {
			anchor = c
		}
	}
	for _, c := range lane {
		if c.Hash != noteCommit && mergeRepair.MatchString(c.Subject) {
			continue
		}
		if ds := citedDivergences(c.Message); len(cited) == 0 && len(ds) > 0 && claimedElsewhere(ds, claimed) {
			continue
		}
		if len(cited) == 0 && relevance(nt, generic, c) < minRelevance && !small {
			continue
		}
		testers = append(testers, c)
		if c.Shipped {
			fix = append(fix, c)
		}
	}
	if len(fix) == 0 && anchor.Hash != "" {
		fix, fromNote = []laneCommit{anchor}, true
		if !slices.ContainsFunc(testers, func(c laneCommit) bool { return c.Hash == anchor.Hash }) && small {
			testers = append(testers, anchor)
		}
	}
	return fix, testers, fromNote
}

// checkAttribution fails the build when an entry carries a commit of another fix. A divergence number names one fix: an entry whose note cites divergences may carry only commits that cite one of them or none, and an entry whose note cites none may not carry a commit that cites a divergence another note claims.
func (b *builder) checkAttribution() error {
	claimed := map[string]bool{}
	for _, e := range b.entries {
		for d := range citedDivergences(e.Note) {
			claimed[d] = true
		}
	}
	var bad []string
	for _, e := range b.entries {
		if e.Origin != "release note" || b.kept[e] {
			continue
		}
		own := citedDivergences(e.Note)
		for _, c := range e.Commits {
			if !b.inHistory(c.Hash) {
				continue
			}
			msg, err := b.message(c.Hash)
			if err != nil {
				return err
			}
			ds := citedDivergences(msg)
			if len(ds) == 0 || c.Hash == b.anchor[e] {
				continue
			}
			if (len(own) > 0 && !intersects(ds, own)) || (len(own) == 0 && claimedElsewhere(ds, claimed)) {
				bad = append(bad, fmt.Sprintf("%q carries commit %s, which cites %s", clip(e.Note, 60), c.Hash, strings.Join(sortedKeys(ds), ", ")))
			}
		}
	}
	if len(bad) > 0 {
		slices.Sort(bad)
		return fmt.Errorf("cross-attribution: an entry carries a commit of another fix (name the right commits with a <!-- fix: --> marker):\n  %s", strings.Join(bad, "\n  "))
	}
	return nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// citedDivergences returns the divergence numbers a text names.
func citedDivergences(s string) map[string]bool {
	out := map[string]bool{}
	for _, m := range divRef.FindAllStringSubmatch(s, -1) {
		out["D"+m[1]] = true
	}
	return out
}

func intersects(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// claimedElsewhere reports whether a divergence the commit cites is cited by some note of the ledger.
func claimedElsewhere(ds, claimed map[string]bool) bool {
	for d := range ds {
		if claimed[d] {
			return true
		}
	}
	return false
}

// withoutExempt is hashes without the commits that exempt.txt or a "Bug-Ledger: exempt <category>: <reason>" trailer excuses from the ledger, such as a commit that only adds a call-site marker for a divergence its message names.
func (b *builder) withoutExempt(hashes []string, exempt map[string]string) ([]string, error) {
	var out []string
	for _, h := range hashes {
		msg, err := b.message(h)
		if err != nil {
			return nil, err
		}
		if reason := exemptReason(exempt, h, msg); reason != "" && !strings.HasPrefix(reason, "see ") {
			continue
		}
		out = append(out, h)
	}
	return out, nil
}

func (b *builder) divergenceEntries(divs map[string]divergence, path string) error {
	exempt, err := exemptions(b.root)
	if err != nil {
		return err
	}
	var ids []string
	for id, d := range divs {
		if d.fixesPiDefect() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		d := divs[id]
		inRange, err := b.addedSinceBase(path, id)
		if err != nil {
			return err
		}
		if !inRange {
			continue
		}
		hashes, err := divergenceCommits(b.r, b.base, id, path)
		if err != nil {
			return err
		}
		if hashes, err = b.withoutExempt(hashes, exempt); err != nil {
			return err
		}
		// The release note of the fix cites the divergence and no other: class it and keep one entry. A note that cites several divergences, such as a documentation fix that lists them, is not the fix of any one. The earliest such note is the fix; a later one is a follow-up.
		var e *Entry
		for _, x := range b.entries {
			if citesOnly(x.Note, id) && (e == nil || b.rank[x] < b.rank[e]) {
				e = x
			}
		}
		if e == nil {
			if kept := b.inherit(func(p Entry) bool { return p.Origin == "divergence" && p.Divergence == id }); kept != nil {
				b.entries = append(b.entries, kept)
				b.kept[kept] = true
				b.rank[kept] = keptRank(kept)
				continue
			}
			symptom := d.symptom()
			e = &Entry{Origin: "divergence", FixedIn: "Unreleased", Commits: []Commit{}, Tests: []string{}}
			e.Title = clip(strings.TrimSuffix(d.Title, "."), 110)
			e.Symptom = clip(publicText(symptom), maxCause)
			e.Impact = impactOf(symptom)
			e.Platform = platformOf(symptom)
			b.entries = append(b.entries, e)
			b.rank[e] = pendingRank
			if len(hashes) > 0 {
				b.rank[e] = b.rankOf(hashes[0])
			}
		}
		e.Class, e.Divergence = ClassAheadOfPi, id
		e.PiIssue = d.PiIssue
		e.RemoveWhen = d.Remove
		if b.kept[e] {
			continue
		}
		if e.RootCause == "" {
			e.RootCause, e.CauseFrom = clip(publicText(d.Why), maxCause), "divergence record"
		}
		for _, h := range hashes {
			if err := b.addCommit(e, h); err != nil {
				return err
			}
		}
		for _, name := range d.Evidence {
			for _, f := range b.idx[name] {
				ref := f + "::" + name
				if !slices.Contains(e.Tests, ref) {
					e.Tests = append(e.Tests, ref)
				}
			}
		}
		slices.Sort(e.Tests)
	}
	// A kept note still names the divergence it fixed ahead of Pi. Once Pi ships the fix the record is retired: it has no "## D<n>" heading, or none that says Pi has a defect. The note then has what the full history gives it, no divergence and the class its own wording implies, because the fix commits that classed it are not in this history.
	for _, e := range b.entries {
		if !b.kept[e] || e.Origin != "release note" || e.Divergence == "" {
			continue
		}
		if d, ok := divs[e.Divergence]; !ok || !d.fixesPiDefect() {
			e.Class, e.Divergence, e.PiIssue, e.RemoveWhen = classOf(e.Note, nil), "", "", ""
		}
	}
	return nil
}

// addedSinceBase reports whether the divergence record id is absent from the baseline release.
// baseDiv is one divergence record file at the baseline: its text when the baseline holds it, and whether it holds it at all.
type baseDiv struct {
	text string
	ok   bool
}

func (b *builder) addedSinceBase(path, id string) (bool, error) {
	for _, p := range divergencePaths {
		div, cached := b.baseDivs[p]
		if !cached {
			out, err := b.r.git("show", b.base+":"+p)
			switch {
			case err == nil:
				div = baseDiv{text: out, ok: true}
			case strings.Contains(err.Error(), "does not exist in"):
				// git naming the path absent is a fact of the baseline and stays cached.
				div = baseDiv{}
			default:
				// Any other failure is transient: leave the path uncached so the next lookup reads it again, as every lookup did before the cache existed.
				continue
			}
			if b.baseDivs == nil {
				b.baseDivs = map[string]baseDiv{}
			}
			b.baseDivs[p] = div
		}
		if div.ok {
			return !strings.Contains(div.text, "## "+id+" "), nil
		}
	}
	return true, nil
}

// commitEntries adds an entry for every fix-titled commit that changes shipped code and is neither part of an entry nor exempt. It returns the count of exempt commits by category.
func (b *builder) commitEntries() (map[string]int, error) {
	exempt, err := exemptions(b.root)
	if err != nil {
		return nil, err
	}
	covered := map[string]bool{}
	for _, e := range b.entries {
		for _, c := range e.Commits {
			covered[c.Hash] = true
		}
	}
	// A committed commit entry whose commit this clone lacks came from the development history a squash landing replaced; keep it.
	for _, p := range b.prior {
		if p.Origin != "commit" {
			continue
		}
		if e := b.inherit(func(x Entry) bool { return x.Origin == "commit" && x.ID == p.ID }); e != nil {
			b.entries = append(b.entries, e)
			b.kept[e] = true
			b.rank[e] = keptRank(e)
			for _, c := range e.Commits {
				covered[c.Hash] = true
			}
		}
	}
	out, err := b.r.git("log", "--no-merges", "--reverse", "--name-only", "--format=@@%H%x00%s", b.base+"..HEAD")
	if err != nil {
		return nil, err
	}
	type cand struct {
		hash, subject string
		prod          bool
	}
	var cands []cand
	for chunk := range strings.SplitSeq(out, "@@") {
		if chunk == "" {
			continue
		}
		head, files, _ := strings.Cut(chunk, "\n")
		hash, subject, _ := strings.Cut(head, "\x00")
		if !fixSubject.MatchString(subject) {
			continue
		}
		c := cand{hash: hash, subject: subject}
		for f := range strings.SplitSeq(files, "\n") {
			if f != "" && shipped(f) {
				c.prod = true
			}
		}
		cands = append(cands, c)
	}
	counts := map[string]int{}
	// An exempt commit missing from this history was counted where the ledger was generated.
	for h, reason := range exempt {
		if !strings.HasPrefix(reason, "see ") && !b.inHistory(h) {
			category, _, _ := strings.Cut(reason, ":")
			counts[strings.TrimSpace(category)]++
		}
	}
	// A follow-up joins its target's entry after every entry exists: history order does not put a target before its follow-up when the follow-up landed on another branch first.
	type link struct{ target, hash string }
	var links []link
	for _, c := range cands {
		short := c.hash[:10]
		if covered[short] || !c.prod {
			continue
		}
		msg, err := b.message(c.hash)
		if err != nil {
			return nil, err
		}
		if reason := exemptReason(exempt, c.hash, msg); reason != "" {
			if target, ok := strings.CutPrefix(reason, "see "); ok {
				links = append(links, link{strings.TrimSpace(target), c.hash})
				continue
			}
			category, _, _ := strings.Cut(reason, ":")
			counts[strings.TrimSpace(category)]++
			continue
		}
		if target, ok := seeTrailer(msg); ok && !b.supersedes(exempt, target, c.hash) {
			links = append(links, link{target, c.hash})
			continue
		}
		if landed, err := b.joinLanded(c.hash); err != nil {
			return nil, err
		} else if landed {
			continue
		}
		e := &Entry{Origin: "commit", FixedIn: "Unreleased", Commits: []Commit{}, Tests: []string{}}
		if err := b.addCommit(e, c.hash); err != nil {
			return nil, err
		}
		title := publicText(c.subject)
		if head, _, ok := strings.Cut(c.subject, " ("); title == "" && ok {
			// A subject whose parenthetical carries private wording keeps its public head.
			title = publicText(head)
		}
		if title == "" {
			title = "Fix in shipped code"
		}
		e.Title, e.Symptom = clip(title, 110), title
		e.Class = ClassOwn
		if e.Tests, err = b.testsOf(e, c.hash, msg); err != nil {
			return nil, err
		}
		e.RootCause, e.CauseFrom = rootCauseOf([]string{msg}, "")
		if piPortCommit.MatchString(portHead(msg)) {
			e.Class = ClassPiPort
		}
		b.entries = append(b.entries, e)
		b.rank[e] = b.rankOf(c.hash)
	}
	for _, l := range links {
		if err := b.linkCommit(l.target, l.hash); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

// ledgerHashLine matches a commit hash of an entry in the JSON ledger.
var ledgerHashLine = regexp.MustCompile(`^\s*"hash":\s*"([0-9a-f]{10})"`)

// ledgerHashes returns the commit hashes that commit hash wrote into the committed ledger: the entries it landed. For a merge it is what the merge brought in over its first parent.
func (b *builder) ledgerHashes(hash string) (map[string]bool, error) {
	if written, ok := b.wrote[hash]; ok {
		return written, nil
	}
	written := map[string]bool{}
	err := b.r.gitLines([]string{"show", "--format=", "-U0", "-m", "--first-parent", hash, "--", jsonPath}, func(l string) {
		if rest, ok := strings.CutPrefix(l, "+"); ok {
			if m := ledgerHashLine.FindStringSubmatch(rest); m != nil {
				written[m[1]] = true
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if b.wrote == nil {
		b.wrote = map[string]map[string]bool{}
	}
	b.wrote[hash] = written
	return written, nil
}

// joinLanded adds commit hash to every inherited entry that hash wrote a commit of into the committed ledger, and reports whether it found one. A squash merge replaces the commits of a pull request with one commit titled after the pull request. That commit carries the ledger the pull request regenerated, which names the pull request's own commits, so the squash commit is the landing of those entries, not a bug without one. Pull request checks run before the squash, so without this every fix-titled squash merge would fail the check of the branch it lands on.
func (b *builder) joinLanded(hash string) (bool, error) {
	written, err := b.ledgerHashes(hash)
	if err != nil {
		return false, err
	}
	if len(written) == 0 {
		return false, nil
	}
	notes, err := b.landedNotes(hash, written)
	if err != nil {
		return false, err
	}
	joined := false
	for _, e := range b.entries {
		if (b.kept[e] && slices.ContainsFunc(e.Commits, func(c Commit) bool { return written[c.Hash] })) || (e.Origin == "release note" && notes[e.Note]) {
			if err := b.addCommit(e, hash); err != nil {
				return false, err
			}
			joined = true
		}
	}
	return joined, nil
}

// landedNotes returns the release notes of the entries that commit hash landed: the entries of the ledger as the commit left it that name one of the commits it wrote and this history lacks, the commits a squash replaced. A commit that only commits the regenerated ledger beside its own change writes the hashes of fixes that are in the history, and lands none of them. An entry computed from its fix marker (see keptNote) no longer names the pull request's commit that the squash wrote, and is still the bug the squash landed, so the squash joins it by its note. The answer is read from the history alone: it must not change once the ledger is regenerated.
func (b *builder) landedNotes(hash string, written map[string]bool) (map[string]bool, error) {
	out, err := b.r.git("show", hash+":"+jsonPath)
	if err != nil {
		return nil, err
	}
	notes := map[string]bool{}
	var landed Ledger
	if json.Unmarshal([]byte(out), &landed) != nil {
		return notes, nil // a ledger of another shape names no entry of this one
	}
	for _, e := range landed.Entries {
		if e.Origin == "release note" && e.Note != "" && slices.ContainsFunc(e.Commits, func(c Commit) bool { return written[c.Hash] && !b.inHistory(c.Hash) }) {
			notes[e.Note] = true
		}
	}
	return notes, nil
}

func exemptReason(exempt map[string]string, hash, msg string) string {
	// Sorted, so that two lines that fit one commit always give the same reason.
	for _, prefix := range slices.Sorted(maps.Keys(exempt)) {
		if strings.HasPrefix(hash, prefix) {
			return exempt[prefix]
		}
	}
	for _, m := range trailerRE.FindAllStringSubmatch(msg, -1) {
		if m[1] == "exempt" && strings.Contains(m[2], ":") {
			return m[2]
		}
	}
	return ""
}

// named returns the commit that a "Bug-Ledger: see <commit>" trailer or an exempt.txt line names: the commit of HEAD's history it abbreviates, or else the name as written, which can still be the commit of a committed entry that this history lacks. Git is not asked what the name means: its answer depends on the commits of other branches the clone holds.
func (b *builder) named(target string) string {
	if full, ok := b.reach.find(target); ok {
		return full
	}
	return target
}

// supersedes reports whether the commit hash corrects the commit target its "Bug-Ledger: see" trailer names, and exempt.txt joins target to hash in return ("<target> see <hash>"). Two commits that name each other have no entry to join, so the correction, which says what the fix is, becomes the entry and the earlier commit joins it: an entry is not titled by an approach the correction replaced.
func (b *builder) supersedes(exempt map[string]string, target, hash string) bool {
	full, ok := b.reach.find(target)
	if !ok {
		return false
	}
	for prefix, reason := range exempt {
		if followed, ok := strings.CutPrefix(reason, "see "); ok && strings.HasPrefix(full, prefix) && strings.HasPrefix(hash, strings.TrimSpace(followed)) {
			return true
		}
	}
	return false
}

// seeTrailer returns the commit a "Bug-Ledger: see <commit>" trailer names.
func seeTrailer(msg string) (string, bool) {
	for _, m := range trailerRE.FindAllStringSubmatch(msg, -1) {
		if m[1] == "see" {
			return m[2], true
		}
	}
	return "", false
}

// linkCommit adds commit hash to the entry that lists the commit named target.
func (b *builder) linkCommit(target, hash string) error {
	full := b.named(target)
	for _, e := range b.entries {
		for _, c := range e.Commits {
			if len(full) >= 7 && sameCommit(full, c.Hash) {
				return b.addCommit(e, hash)
			}
		}
	}
	return fmt.Errorf("commit %s: %s has no ledger entry to join", hash[:10], target)
}

// entryID names an entry after the commit that first fixed it, so an ID survives merges and later entries. A divergence entry takes its divergence number. An entry with no commit yet is named "BF-" and seven hex digits of a hash of what makes it that bug. The name depends on the entry alone, not on its position among the others, so two branches that each add such an entry never choose the same ID; it looks like a commit hash so that the entry sorts among the others and not after them all (the ledger is listed by ID, and a common prefix would put every pending entry of every branch in the same place).
func entryID(e *Entry, used map[string]int) string {
	sum := sha256.Sum256([]byte(identity(*e)))
	id := "BF-" + hex.EncodeToString(sum[:])[:7]
	switch {
	case e.Divergence != "" && e.Origin == "divergence":
		id = "BF-" + e.Divergence
	case len(e.Commits) > 0:
		id = "BF-" + e.Commits[0].Hash[:7]
	}
	used[id]++
	if used[id] > 1 {
		id = fmt.Sprintf("%s-%d", id, used[id])
	}
	return id
}
