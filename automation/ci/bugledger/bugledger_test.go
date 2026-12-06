// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSentencesKeepCodeSpansAndAbbreviationsWhole(t *testing.T) {
	got := sentences("The `a.b()` call (e.g. on Windows) failed. Before, it hung. It now returns.")
	want := []string{"The `a.b()` call (e.g. on Windows) failed.", "Before, it hung.", "It now returns."}
	if !slices.Equal(got, want) {
		t.Fatalf("sentences = %q, want %q", got, want)
	}
}

func TestSymptomIsTheBeforeSentence(t *testing.T) {
	symptom, fix := symptomOf("The editor keeps its cursor. Before, the cursor jumped to the start on paste.")
	if symptom != "The cursor jumped to the start on paste." || fix != "The editor keeps its cursor." {
		t.Fatalf("symptom %q, fix %q", symptom, fix)
	}
	if symptom, _ := symptomOf("Ops validate again. Before this fix, `Assert` reported an error."); symptom != "`Assert` reported an error." {
		t.Fatalf("symptom after \"Before this fix,\" = %q", symptom)
	}
	symptom, _ = symptomOf("Reading a file no longer fails when it grows.")
	if symptom != "Reading a file no longer fails when it grows." {
		t.Fatalf("symptom without a Before sentence = %q", symptom)
	}
}

// A commit message that refers to another commit by hash keeps a readable sentence, and tooling words of the project's gates stay private.
func TestPublicTextRewordsCommitReferencesAndDropsGateWording(t *testing.T) {
	for in, want := range map[string]string{
		"Port of pi-mono 6b07b4e5: a long stream was aborted.":                                 "Port of pi-mono: a long stream was aborted.",
		"bdb7ad8292 replaced the cap with math.MaxInt, so the buffer grows.":                   "An earlier change replaced the cap with math.MaxInt, so the buffer grows.",
		"It added a cap (a new divergence-guard hit). Pi has one dispatcher.":                  "Pi has one dispatcher.",
		"The divguard entries follow the move. The portlint entry is deleted. It works.":       "It works.",
		"It moved three baselined literals. It works.":                                         "It works.",
		"It carries D134 for the lead to confirm. It works.":                                   "It works.",
		"The output is byte-identical to Pi's. The cap holds. It matches byte for byte.":       "The cap holds.",
		"The cap of 1024 bytes holds.":                                                         "The cap of 1024 bytes holds.",
		"It returns { ...rest, edits } and reads :433 and :578.":                               "It returns { ...rest, edits } and reads :433 and :578.",
		"It failed 2 of 12 runs on " + "imla" + "dris with a high RSS. The timer kept the VM.": "The timer kept the VM.",
		"The cache under /Users/" + "x/.dev" + "cache grew. It works.":                         "It works.",
	} {
		if got := publicText(in); got != want {
			t.Errorf("publicText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPublicTextDropsPrivateSentencesVersionsAndHashes(t *testing.T) {
	in := "The loop never exited (aca35e7ff). Red on integrate-042: it failed. The lane owner agreed. Pi 1.0.4 differs. It grew 22% too. Closes 24 rows of shard 4. Review of batch-ctor-oracle found it. Contract coding-agent/tree-selector flipped. Mutation-checked twice. Per the lead's ruling it moved. S5k (rules/functions.go) judges it. A new oracle runs it."
	got := publicText(in)
	if got != "The loop never exited ()." && got != "The loop never exited ( )." && !strings.HasPrefix(got, "The loop never exited") {
		t.Fatalf("publicText = %q", got)
	}
	for _, bad := range []string{"integrate", "lane", "1.0.4", "22%", "aca35e7", "shard", "batch", "Contract", "Mutation", "ruling", "S5k", "oracle"} {
		if strings.Contains(got, bad) {
			t.Fatalf("publicText kept %q: %q", bad, got)
		}
	}
}

func TestRootCausePrefersALabelThenCauseWordsThenTheFirstParagraph(t *testing.T) {
	labelled, from := rootCauseOf([]string{"Fix x\n\nSomething first.\n\nRoot cause: the handler never armed the timer."}, "")
	if labelled != "the handler never armed the timer." || from != "commit" {
		t.Fatalf("labelled = %q from %q", labelled, from)
	}
	because, _ := rootCauseOf([]string{"Fix x\n\nFirst paragraph.\n\nIt failed because the lock was held."}, "")
	if because != "It failed because the lock was held." {
		t.Fatalf("because = %q", because)
	}
	first, _ := rootCauseOf([]string{"Fix x\n\nPi reads the file once."}, "")
	if first != "Pi reads the file once." {
		t.Fatalf("first = %q", first)
	}
	if none, from := rootCauseOf([]string{"Fix x"}, "It fails."); none != "" || from != "" {
		t.Fatalf("no source should give no cause, got %q from %q", none, from)
	}
}

func TestDivergenceSymptomSkipsAPiBugThatOnlyCitesPiSource(t *testing.T) {
	d := divergence{
		Title:      "A title",
		PiBug:      "Pi 1.5.0 (`agent-session.ts` `_queueSteer`), fixed by Pi main 4cf69332c.",
		Observable: "A queued image reaches the model at full size.",
		What:       "PiG ports a change.",
	}
	if got := d.symptom(); got != d.Observable {
		t.Errorf("symptom() = %q, want the observable effect %q", got, d.Observable)
	}
	d.Observable = ""
	if got := d.symptom(); got != d.What {
		t.Errorf("symptom() = %q, want What %q", got, d.What)
	}
	if got := (divergence{Title: "A title"}).symptom(); got != "A title" {
		t.Errorf("symptom() = %q, want the title", got)
	}
	if got := (divergence{PiBug: "A bug.", Observable: "Seen."}).symptom(); got != "A bug." {
		t.Errorf("symptom() = %q, want the public Pi bug paragraph", got)
	}
}

func TestImpactAndPlatformComeFromTheWording(t *testing.T) {
	cases := []struct{ note, impact, platform string }{
		{"A deadlock froze the UI on macOS.", "Crash, hang or runaway process", "macOS"},
		{"A credential file was world-readable on Linux.", "Credential or permission exposure", "Linux"},
		{"The update fails with EPERM.", "An operation failed or was rejected", "Windows"},
		{"The block is drawn in the wrong colors.", "Wrong display", "All platforms"},
		{"Every frame the renderer paints allocates two fewer objects.", "Extra allocation or slower run", "All platforms"},
		{"`/fork` builds the entries from the decoded messages again instead of decoding every record twice, which doubled the allocations.", "Extra allocation or slower run", "All platforms"},
		{"Searching a long session in `/tree` allocates as many objects as in 0.7.0 again.", "Extra allocation or slower run", "All platforms"},
		{"A value is kept.", "Behavior differed from Pi", "All platforms"},
	}
	for _, c := range cases {
		if got := impactOf(c.note); got != c.impact {
			t.Errorf("impactOf(%q) = %q, want %q", c.note, got, c.impact)
		}
		if got := platformOf(c.note); got != c.platform {
			t.Errorf("platformOf(%q) = %q, want %q", c.note, got, c.platform)
		}
	}
}

// A verb that gives a value an identity says nothing about what a run costs: the duplicate-session bullet allocated a new ID, it did not allocate more objects.
func TestAnIdentityAllocationIsNotAnAllocationCost(t *testing.T) {
	note := "Go embedding hosts can bind extension appends through `coding.Session.AppendExtensionEntry`, retaining subprocess IDs and timestamps through the native Session writer and preserving `entry_appended` semantics. Previously, calling `AppendCustomEntry` allocated a new identity instead of retaining the subprocess ID and timestamp because the public Session API lacked a way to pass them through, leaving duplicate entries in the Node session mirror."
	if got := impactOf(note); got == "Extra allocation or slower run" {
		t.Fatalf("impactOf labels a duplicate-session bug %q", got)
	}
	for _, n := range []string{"The id is allocated a new value.", "A new ID is allocated per entry.", "Memory allocation of the ID is retained."} {
		if got := impactOf(n); got == "Extra allocation or slower run" {
			t.Errorf("impactOf(%q) = %q", n, got)
		}
	}
}

func TestFixedBulletsReadOnlyTheFixedSectionOfLaterReleases(t *testing.T) {
	text := "## [Unreleased]\n\n### Fixed\n\n- New fix. <!-- fix: abc1234, def5678 -->\n- Wrapped\n  bullet.\n\n### Added\n\n- Not a fix.\n\n## [0.5.0] - 2026\n\n### Fixed\n\n- Fixed in 0.5.0.\n\n## [0.4.1] - 2026\n\n### Fixed\n\n- Old fix.\n"
	got := fixedBullets(text, "0.4.1", false)
	var texts []string
	for _, b := range got {
		texts = append(texts, b.Text)
	}
	want := []string{"New fix.", "Wrapped bullet.", "Fixed in 0.5.0."}
	if !slices.Equal(texts, want) {
		t.Fatalf("bullets = %q, want %q", texts, want)
	}
	if !slices.Equal(got[0].Fix, []string{"abc1234", "def5678"}) {
		t.Fatalf("fix marker = %v", got[0].Fix)
	}
	frag := fixedBullets("### Fixed\n\n- Fragment fix.\n", "0.4.1", true)
	if len(frag) != 1 || frag[0].Version != "Unreleased" {
		t.Fatalf("fragment bullets = %+v", frag)
	}
}

type testRepo struct {
	t    *testing.T
	root string
}

func (r testRepo) run(args ...string) string {
	r.t.Helper()
	requirePinnedDates(r.t)
	cmd := exec.Command("git", append([]string{"-C", r.root, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r testRepo) write(path, content string) {
	r.t.Helper()
	full := filepath.Join(r.root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r testRepo) commit(msg string, paths ...string) string {
	r.t.Helper()
	r.run(append([]string{"add", "--"}, paths...)...)
	r.run("commit", "-q", "-m", msg)
	return r.run("rev-parse", "HEAD")
}

const divergenceFixture = "# DIVERGENCES\n\n## D1 Old\n\nWhat: old.\n\nRemove when: never.\n\nSCRUTINIZED:approved\n"

func newFixture(t *testing.T) testRepo {
	t.Helper()
	fixedGitDates(t)
	r := testRepo{t: t, root: t.TempDir()}
	r.run("init", "-q", "-b", "main")
	r.write("CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n## [0.4.1] - 2026-01-01\n")
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture)
	r.write("old_test.go", "package x\n\nfunc TestOld(t *testing.T) {}\n")
	r.commit("Release 0.4.1", "CHANGELOG.md", "docs/parity/DIVERGENCES.md", "old_test.go")
	return r
}

func TestBuildLedgerFromHistory(t *testing.T) {
	r := newFixture(t)
	r.write("loop.go", "package x\n")
	r.write("loop_test.go", "package x\n\nfunc TestLoopExits(t *testing.T) {}\n")
	r.write("changelog.d/loop.md", "### Fixed\n\n- On Windows the loop no longer hangs. Before, it never exited.\n")
	r.commit("loop: exit the loop\n\nThe loop hung.\n\nRoot cause: the loop never checked the stop flag.\n\nTestLoopExits fails without the fix.", "loop.go", "loop_test.go", "changelog.d/loop.md")
	r.write("quick.go", "package x\n")
	quick := r.commit("Fix a quick crash", "quick.go")
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture+"\n## D2 Aborted tools\n\nWhat: PiG stops.\n\nPi bug: Pi waits forever.\n\nPi issue: https://example.com/pi/issues/1\n\nRemove when: Pi stops waiting.\n\nEvidence: `TestLoopExits`.\n\nSCRUTINIZED:approved\n")
	r.commit("Record D2", "docs/parity/DIVERGENCES.md")

	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	var loop, crash, d2 *Entry
	for i := range l.Entries {
		e := &l.Entries[i]
		switch {
		case strings.Contains(e.Title, "loop no longer hangs"):
			loop = e
		case e.Origin == "commit":
			crash = e
		case e.Divergence == "D2":
			d2 = e
		}
	}
	if loop == nil || crash == nil || d2 == nil {
		t.Fatalf("missing entries: loop=%v crash=%v d2=%v in %+v", loop != nil, crash != nil, d2 != nil, l.Entries)
	}
	if loop.Platform != "Windows" || loop.Impact != "Crash, hang or runaway process" || loop.Class != ClassOwn {
		t.Errorf("loop entry fields: %+v", loop)
	}
	if loop.RootCause != "the loop never checked the stop flag." || loop.CauseFrom != "commit" {
		t.Errorf("loop root cause = %q from %q", loop.RootCause, loop.CauseFrom)
	}
	if !slices.Equal(loop.Tests, []string{"loop_test.go::TestLoopExits"}) {
		t.Errorf("loop tests = %v", loop.Tests)
	}
	if d2.Class != ClassAheadOfPi || d2.PiIssue != "https://example.com/pi/issues/1" || d2.RemoveWhen != "Pi stops waiting." {
		t.Errorf("D2 entry = %+v", d2)
	}
	if !slices.Equal(d2.Tests, []string{"loop_test.go::TestLoopExits"}) {
		t.Errorf("D2 tests = %v", d2.Tests)
	}
	if len(crash.Commits) != 1 || !strings.HasPrefix(quick, crash.Commits[0].Hash) {
		t.Errorf("crash entry commits = %+v, want %s", crash.Commits, quick)
	}
	for _, e := range l.Entries {
		if !strings.HasPrefix(e.ID, "BF-") {
			t.Errorf("entry ID %q", e.ID)
		}
	}

	// A fix-titled commit that is not a bug is listed under its category, not as an entry.
	r.write("automation/ci/bugledger/exempt.txt", quick[:10]+" Repair of a merge: not a release bug\n")
	l, err = build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Exempt["Repair of a merge"] != 1 {
		t.Errorf("exempt = %v", l.Exempt)
	}
	for _, e := range l.Entries {
		if e.Origin == "commit" {
			t.Errorf("an exempt commit became an entry: %+v", e)
		}
	}
}

func TestVerifyFailsOnAStaleLedgerAndAMissingTest(t *testing.T) {
	r := newFixture(t)
	r.write("loop.go", "package x\n")
	r.write("loop_test.go", "package x\n\nfunc TestLoopExits(t *testing.T) {}\n")
	r.write("changelog.d/loop.md", "### Fixed\n\n- The loop no longer hangs.\n")
	r.commit("loop: exit the loop\n\nTestLoopExits guards it.", "loop.go", "loop_test.go", "changelog.d/loop.md")

	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	r.commit("Add the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md")
	if err := run(r.root, "0.4.1", true, true); err != nil {
		t.Fatalf("a freshly generated ledger must verify strictly: %v", err)
	}

	// A new fix with no ledger entry fails the check.
	r.write("changelog.d/other.md", "### Fixed\n\n- A second bug no longer happens.\n")
	r.commit("other: fix it", "changelog.d/other.md")
	err := run(r.root, "0.4.1", true, false)
	if err == nil || !strings.Contains(err.Error(), "no ledger entry for") || !strings.Contains(err.Error(), "A second bug no longer happens") {
		t.Fatalf("a fix without an entry must fail the check, got %v", err)
	}
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	if err := run(r.root, "0.4.1", true, false); err != nil {
		t.Fatalf("after regeneration the check must pass: %v", err)
	}

	// A divergence record added after the ledger was generated fails the check until the ledger accounts for it.
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture+"\n## D9 A new difference\n\nWhat: new.\n\nRemove when: never.\n\nSCRUTINIZED:approved\n")
	r.commit("Record D9", "docs/parity/DIVERGENCES.md")
	err = run(r.root, "0.4.1", true, false)
	if err == nil || !strings.Contains(err.Error(), "divergence D9") || !strings.Contains(err.Error(), "not accounted for") {
		t.Fatalf("a divergence the ledger omits must fail the check, got %v", err)
	}
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}

	// An entry that names a test that no longer exists fails the check.
	r.write("loop_test.go", "package x\n")
	err = run(r.root, "0.4.1", true, false)
	if err == nil || !strings.Contains(err.Error(), "TestLoopExits") || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("a missing test must fail the check, got %v", err)
	}
}

func TestExplicitFixMarkerNamesTheFixCommit(t *testing.T) {
	r := newFixture(t)
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	fix := r.commit("a: handle empty input", "a.go", "a_test.go")
	r.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+fix[:10]+" -->\n")
	r.commit("Note the fix", "changelog.d/a.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 {
		t.Fatalf("entries = %+v", l.Entries)
	}
	e := l.Entries[0]
	if len(e.Commits) != 1 || !strings.HasPrefix(fix, e.Commits[0].Hash) || !slices.Equal(e.Tests, []string{"a_test.go::TestAFixed"}) {
		t.Fatalf("entry = %+v", e)
	}
	r.write("changelog.d/b.md", "### Fixed\n\n- Bad marker. <!-- fix: deadbeef00 -->\n")
	if _, err := build(r.root, "0.4.1"); err == nil || !strings.Contains(err.Error(), "not a commit") {
		t.Fatalf("a marker that names no commit must fail, got %v", err)
	}
}

// writeFiles adds n small data files, the bulk of a squash.
func (r testRepo) writeFiles(n int) {
	r.t.Helper()
	for i := range n {
		r.write(fmt.Sprintf("bulk/f%04d.txt", i), "x\n")
	}
}

// A commit that touches more than maxCommitFiles files is a squash or a merge. The 0.5.0 squash (13,725 files) was credited as the fix of every release note with no fix marker, and its ~11,000 tests grew the ledger from 2.1 MB to 9.8 MB. The ledger now refuses, naming the entry.
func TestTheLedgerRefusesToAttributeTheTestsOfASquash(t *testing.T) {
	r := newFixture(t)
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	r.writeFiles(maxCommitFiles)
	r.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes.\n")
	squashed := r.commit("PiG 0.5.0 (#213)", ".")

	// No marker: the note is located at the squash, which wrote it.
	_, err := build(r.root, "0.4.1")
	if err == nil {
		t.Fatal("a release note whose only commit is a squash must fail the build")
	}
	for _, want := range []string{"Empty input no longer crashes", "commit " + squashed[:10], fmt.Sprint(maxCommitFiles + 3), "squash", "<!-- fix: <commit> -->"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}

	// A marker that names the squash is refused the same way.
	r.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+squashed[:10]+" -->\n")
	r.commit("Name the squash", "changelog.d/a.md")
	if _, err := build(r.root, "0.4.1"); err == nil || !strings.Contains(err.Error(), "squash") {
		t.Fatalf("a marker naming a squash must fail the build, got %v", err)
	}

	// A marker that names a small fix commit attributes that commit's tests only.
	r.write("b.go", "package x\n")
	r.write("b_test.go", "package x\n\nfunc TestBFixed(t *testing.T) {}\n")
	fix := r.commit("b: handle empty input", "b.go", "b_test.go")
	r.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+fix[:10]+" -->\n")
	r.commit("Name the fix", "changelog.d/a.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 || !slices.Equal(l.Entries[0].Tests, []string{"b_test.go::TestBFixed"}) {
		t.Fatalf("entries = %+v", l.Entries)
	}
}

// The threshold is the number of files a commit touches: a commit at it still counts, one file above it does not.
func TestTheSquashThresholdIsTheCountOfTouchedFiles(t *testing.T) {
	for _, c := range []struct {
		extra   int
		refused bool
	}{{0, false}, {1, true}} {
		r := newFixture(t)
		r.write("a.go", "package x\n")
		r.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
		r.writeFiles(maxCommitFiles - 2 + c.extra)
		fix := r.commit("a: handle empty input", ".")
		r.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+fix[:10]+" -->\n")
		r.commit("Note the fix", "changelog.d/a.md")
		_, err := build(r.root, "0.4.1")
		if refused := err != nil; refused != c.refused {
			t.Errorf("%d files: refused = %v (%v), want %v", maxCommitFiles+c.extra, refused, err, c.refused)
		}
	}
}

// A fix-titled commit with no release note becomes an entry of its own; a squash cannot be one.
func TestAFixTitledSquashWithNoNoteIsRefusedNotAttributed(t *testing.T) {
	r := newFixture(t)
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	r.writeFiles(maxCommitFiles)
	r.commit("Fix everything (#9)", ".")
	_, err := build(r.root, "0.4.1")
	if err == nil || !strings.Contains(err.Error(), "Fix everything") || !strings.Contains(err.Error(), "Bug-Ledger: exempt") {
		t.Fatalf("a fix-titled squash must be refused with the way out, got %v", err)
	}
}

func TestBuildNeedsTheReleaseCommit(t *testing.T) {
	fixedGitDates(t)
	r := testRepo{t: t, root: t.TempDir()}
	r.run("init", "-q", "-b", "main")
	r.write("CHANGELOG.md", "# Changelog\n")
	r.commit("start", "CHANGELOG.md")
	if _, err := build(r.root, "0.4.1"); err == nil || !strings.Contains(err.Error(), "fetch-depth") {
		t.Fatalf("a history without the baseline release must fail with a clear message, got %v", err)
	}
}

func TestReleaseNotesDraftComesFromTheLedgers(t *testing.T) {
	r := newFixture(t)
	r.write("internal/coding/pigversion/pigversion.go", "package pigversion\n\nconst UpstreamVersion = \"1.1.0\"\n")
	r.write("CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n## [0.5.0] - 2026-02-01\n\n### Upgrading from 0.4.x\n\n- Change your call.\n\n### Added\n\n- A new flag.\n\n### Fixed\n\n- A hang on Windows no longer happens.\n\n## [0.4.1] - 2026-01-01\n\n### Added\n\n- Old thing.\n")
	r.write("loop.go", "package x\n")
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture+"\n## D2 New\n\nWhat: new.\n\nRemove when: never.\n\nSCRUTINIZED:approved\n")
	r.commit("loop: stop hanging\n\nRoot cause: the loop never checked the stop flag.", "CHANGELOG.md", "loop.go", "docs/parity/DIVERGENCES.md", "internal/coding/pigversion/pigversion.go")
	r.write("changelog.d/x.md", "### Changed\n\n- A fragment change.\n")
	notes, err := releaseNotes(r.root, "0.4.1", "0.5.0")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# PiG 0.5.0 release notes (draft)", "Draft. Not published.", "## Upgrading from 0.4.x", "- Change your call.", "- A new flag.", "- A fragment change.", "PiG 0.5.0 follows Pi 1.1.0", "Crash, hang or runaway process: 1", "- D2: New"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the draft lacks %q:\n%s", want, notes)
		}
	}
	if strings.Contains(notes, "Old thing") {
		t.Errorf("the draft includes a note of the previous release:\n%s", notes)
	}
}

// A fix that edits the body of an existing test, or a helper after it, names the test it edits and no other: git names the nearest preceding function in the hunk header, and only an indented added line sits inside that function.
func TestTestsOfCommitNamesAnEditedTestNotATrailingHelper(t *testing.T) {
	r := newFixture(t)
	r.write("edit_test.go", "package x\n\nfunc TestEdited(t *testing.T) {\n\tone()\n\ttwo()\n\tthree()\n}\n\nfunc TestOther(t *testing.T) {\n\tone()\n\ttwo()\n\tthree()\n}\n")
	r.commit("add tests", "edit_test.go")
	r.write("edit_test.go", "package x\n\nfunc TestEdited(t *testing.T) {\n\tone()\n\ttwo()\n\tthree()\n\tfour()\n}\n\nfunc TestOther(t *testing.T) {\n\tone()\n\ttwo()\n\tthree()\n}\n\nvar helper = 1\n")
	hash := r.commit("Fix an edge", "edit_test.go")
	idx, err := buildTestIndex(r.root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := testsOfCommit(repo{root: r.root}, idx, nil, hash, "Fix an edge")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"edit_test.go::TestEdited"}; !slices.Equal(got, want) {
		t.Errorf("tests = %v, want %v (TestOther is untouched, and the helper after it is not its body)", got, want)
	}
}

// A note whose commit carries both its fragment and its test, in a lane of several unrelated commits, keeps that commit's tests: the commit stands in for the fix, and its own tests guard the bug.
func TestEntryMatchedByNoteTextKeepsTheFixCommitsTests(t *testing.T) {
	r := newFixture(t)
	for _, n := range []string{"a", "b", "c", "d"} {
		r.write("docs/"+n+".md", n+"\n")
		r.commit("docs: "+n, "docs/"+n+".md")
	}
	r.write("parse_test.go", "package x\n\nfunc TestParseKeepsEmptyList(t *testing.T) {}\n")
	r.write("changelog.d/parse.md", "### Fixed\n\n- The parser keeps an empty list instead of dropping it.\n")
	r.commit("Unrelated words", "parse_test.go", "changelog.d/parse.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l.Entries {
		if strings.Contains(e.Title, "parser keeps an empty list") {
			if !slices.Equal(e.Tests, []string{"parse_test.go::TestParseKeepsEmptyList"}) {
				t.Errorf("tests = %v (commits %+v)", e.Tests, e.Commits)
			}
			return
		}
	}
	t.Fatalf("no entry for the note in %+v", l.Entries)
}

// A record in the form the Pi-bug lanes write, with "Pi #N" in its title and no "Pi bug:" paragraph, is a Pi defect fixed ahead of Pi with that issue; a record that cites no Pi issue is a deliberate difference. Every record added since the baseline is accounted for.
func TestEveryNewDivergenceIsAccountedFor(t *testing.T) {
	r := newFixture(t)
	r.write("loop_test.go", "package x\n\nfunc TestNoStdin(t *testing.T) {}\n")
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture+
		"\n## D3 `--no-stdin` skips the startup read (Pi #10415)\n\nWhat: PiG adds the flag.\n\nWhy: Pi waits for the end of an open pipe.\n\nObservable effect: PiG starts; Pi hangs.\n\nLocked by: `TestNoStdin`.\n\nRemove when: Pi fixes #10415.\n\nSCRUTINIZED:approved\n"+
		"\n## D5 A streamed call without an id (pi-mono #10299)\n\nWhat: PiG gives it an id.\n\nWhy: the session wedges.\n\nRemove when: Pi fixes it.\n\nSCRUTINIZED:approved\n"+
		"\n## D4 Terminal input\n\nWhat: the driver owns input.\n\nWhy: no blocking call on the loop.\n\nRemove when: never.\n\nSCRUTINIZED:approved\n")
	r.commit("Record D3 and D4", "docs/parity/DIVERGENCES.md", "loop_test.go")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range l.Divergences {
		got = append(got, d.ID+"="+d.Entry)
	}
	if want := []string{"D3=BF-D3", "D4=", "D5=BF-D5"}; !slices.Equal(got, want) {
		t.Fatalf("divergences = %v, want %v", got, want)
	}
	for _, e := range l.Entries {
		if e.Divergence == "D3" {
			if e.PiIssue != "https://github.com/earendil-works/pi/issues/10415" || e.Class != ClassAheadOfPi || e.Symptom != "PiG starts; Pi hangs." || !slices.Equal(e.Tests, []string{"loop_test.go::TestNoStdin"}) {
				t.Errorf("D3 entry = %+v", e)
			}
			return
		}
	}
	t.Fatal("no entry for D3")
}

// extractArchive unpacks the tree of rev from the repository at dev into dest. dest is slash-form because the MSYS shell C-unescapes the backslash paths it converts for tar: Go 1.27 numbers t.TempDir subdirectories \001, \002, ..., and tar would look for a directory whose name holds those control bytes.
func extractArchive(t *testing.T, dev, rev, dest string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "git -C \"$1\" archive \"$2\" | tar -x -C \"$3\"", "sh", dev, rev, filepath.ToSlash(dest))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("archive %s: %v\n%s", rev, err, out)
	}
}

// squash copies the development repository dev into a new repository whose history is the release commit and one commit with the tree of HEAD, as a squash merge to a public branch leaves it. The development commits are not in the new repository.
func squash(t *testing.T, dev testRepo, release string) testRepo {
	t.Helper()
	pub := testRepo{t: t, root: t.TempDir()}
	pub.run("init", "-q", "-b", "main")
	extract := func(rev string) {
		t.Helper()
		extractArchive(t, dev.root, rev, pub.root)
	}
	extract(release)
	pub.run("add", "-A")
	pub.run("commit", "-q", "-m", "Release 0.4.1")
	pub.run("rm", "-q", "-r", ".")
	extract("HEAD")
	pub.run("add", "-A")
	pub.run("commit", "-q", "-m", "Land the development branch (#7)")
	return pub
}

func TestASquashLandingKeepsTheCommittedLedger(t *testing.T) {
	dev := newFixture(t)
	release := dev.run("rev-parse", "HEAD")
	dev.write("a.go", "package x\n")
	dev.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	fix := dev.commit("Port Pi 1.1.0 empty input handling\n\nPi 1.1.0 a.ts (#123) guards empty input.", "a.go", "a_test.go")
	dev.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+fix[:10]+" -->\n- The loop no longer hangs.\n")
	dev.write("loop.go", "package x\n")
	dev.commit("loop: exit the loop", "changelog.d/a.md", "loop.go")
	dev.write("b.go", "package x\n")
	dev.commit("Fix a crash in b", "b.go")
	dev.write("b.go", "package x\n\n// follow-up\n")
	followUp := dev.commit("Fix the crash in b again", "b.go")
	dev.write("c.go", "package x\n")
	repair := dev.commit("Fix the merge fallout in c", "c.go")
	if err := run(dev.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	dev.write("automation/ci/bugledger/exempt.txt", followUp[:10]+" see "+dev.run("rev-parse", "HEAD~2")[:10]+"\n"+repair[:10]+" Repair of a merge: fallout\n")
	// A strict check compares with the ledger the history implies, which only a refresh writes.
	if err := runWith(dev.root, "0.4.1", false, false, true); err != nil {
		t.Fatal(err)
	}
	dev.commit("Add the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md", "automation/ci/bugledger/exempt.txt")
	if err := run(dev.root, "0.4.1", true, true); err != nil {
		t.Fatalf("the development history must verify strictly: %v", err)
	}
	committed, err := os.ReadFile(filepath.Join(dev.root, jsonPath))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(committed), `"class": "pi-port"`) || !strings.Contains(string(committed), `"Repair of a merge": 1`) {
		t.Fatalf("the ported fix is not classed as a Pi port:\n%s", committed)
	}

	pub := squash(t, dev, release)
	if err := run(pub.root, "0.4.1", true, true); err != nil {
		t.Fatalf("a squash landing must keep the committed ledger valid: %v", err)
	}
	if err := run(pub.root, "0.4.1", false, false); err != nil {
		t.Fatalf("regenerating the ledger on a squash landing: %v", err)
	}
	regenerated, err := os.ReadFile(filepath.Join(pub.root, jsonPath))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(regenerated, committed) {
		t.Fatalf("regenerating on a squash landing changed the ledger:\n%s\nwant\n%s", regenerated, committed)
	}
}

// Folding a fragment into CHANGELOG.md moves its bullets to a release heading. A bullet whose marker was re-pointed at the squash that replaced its fix commit would take the tests of every file the squash changes; it must keep the tests its own fix had.
func TestAFoldedBulletRePointedAtASquashKeepsItsOwnFixsTests(t *testing.T) {
	dev := newFixture(t)
	release := dev.run("rev-parse", "HEAD")
	dev.write("a.go", "package x\n")
	dev.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	fix := dev.commit("a: handle empty input", "a.go", "a_test.go")
	dev.write("other.go", "package x\n")
	dev.write("other_test.go", "package x\n\nfunc TestSomeOtherFix(t *testing.T) {}\n")
	dev.commit("other: a change of another fix", "other.go", "other_test.go")
	dev.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+fix[:10]+" -->\n")
	dev.commit("Note the fix", "changelog.d/a.md")
	if err := run(dev.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	dev.commit("Add the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md")

	pub := squash(t, dev, release)
	landed := pub.run("rev-parse", "HEAD")
	pub.write("CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n## [0.4.2] - 2026-02-01\n\n### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+landed[:10]+" -->\n\n## [0.4.1] - 2026-01-01\n")
	pub.run("rm", "-q", "changelog.d/a.md")
	pub.commit("Fold the changelog", "CHANGELOG.md")
	if err := run(pub.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	l, _, err := readCommitted(pub.root)
	if err != nil {
		t.Fatal(err)
	}
	var got *Entry
	for i := range l.Entries {
		if l.Entries[i].Origin == "release note" {
			got = &l.Entries[i]
		}
	}
	if got == nil {
		t.Fatalf("no release note entry in %+v", l.Entries)
	}
	if got.FixedIn != "0.4.2" || !slices.Equal(got.Tests, []string{"a_test.go::TestAFixed"}) || len(got.Commits) != 1 || got.Commits[0].Hash != fix[:10] {
		t.Fatalf("entry = %+v, want fixed in 0.4.2 with only a_test.go::TestAFixed from %s", got, fix[:10])
	}
}

func TestASquashLandingDropsATestThePortRetired(t *testing.T) {
	dev := newFixture(t)
	release := dev.run("rev-parse", "HEAD")
	dev.write("a.go", "package x\n")
	dev.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	dev.commit("Fix a crash in a", "a.go", "a_test.go")
	if err := run(dev.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	dev.commit("Add the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md")
	committed, err := os.ReadFile(filepath.Join(dev.root, jsonPath))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(committed), "a_test.go::TestAFixed") {
		t.Fatalf("the fix does not name its test:\n%s", committed)
	}

	pub := squash(t, dev, release)
	pub.write("a_test.go", "package x\n\nfunc TestARenamed(t *testing.T) {}\n")
	if err := run(pub.root, "0.4.1", false, false); err != nil {
		t.Fatalf("regenerating after a port retired the test: %v", err)
	}
	regenerated, err := os.ReadFile(filepath.Join(pub.root, jsonPath))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(regenerated), "TestAFixed") {
		t.Fatalf("the regenerated ledger still names the retired test:\n%s", regenerated)
	}
	if err := run(pub.root, "0.4.1", true, true); err != nil {
		t.Fatalf("the regenerated ledger must verify: %v", err)
	}
}

func TestAPortCommitClassesItsReleaseNoteAsAPiPort(t *testing.T) {
	for _, c := range []struct {
		msg, class string
	}{
		{"Port Pi 1.1.0 empty input handling", ClassPiPort},
		{"Follow Pi 1.0.4 durable: growing reads", ClassPiPort},
		{"mcp: cancellable sign-in (Pi 1.1.0)", ClassPiPort},
		{"Retry a cancelled stream\n\nPi 1.0.4 packages/ai/src/utils/retry.ts (#10379).", ClassPiPort},
		{"fix(mcp/oauth): reject an iss parameter\n\nPort of Pi main c5f5b328 (RFC 9207).", ClassPiPort},
		{"Ports to the new API", ClassOwn},
		{"mcp: name the issuer\n\nPort of Pi mainline behavior to the cache.", ClassOwn},
		{"mcp: end stdio servers on exit\n\nPi's transport kills them.\n\nThe scenario compares with Pi 1.1.0 (#10562).", ClassOwn},
	} {
		if got := classOf("Empty input no longer crashes.", []string{c.msg}); got != c.class {
			t.Errorf("classOf(%q) = %q, want %q", c.msg, got, c.class)
		}
	}
}

func TestADivergenceJoinsTheNoteThatCitesItAlone(t *testing.T) {
	r := newFixture(t)
	r.write("tool.go", "package x\n")
	r.write("changelog.d/tool.md", "### Fixed\n\n- Escape lets a stuck tool go after a grace period (D2).\n")
	r.commit("tool: abandon a stuck tool", "tool.go", "changelog.d/tool.md")
	r.write("changelog.d/docs.md", "### Fixed\n\n- The divergence page lists D2 and D3.\n")
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture+
		"\n## D2 Aborted tools\n\nWhat: PiG stops.\n\nPi bug: Pi waits forever.\n\nRemove when: Pi stops waiting.\n\nSCRUTINIZED:approved\n"+
		"\n## D3 Queued messages (Pi #9886)\n\nWhat: PiG keeps queued custom messages.\n\nRemove when: Pi keeps them.\n\nSCRUTINIZED:approved\n")
	r.commit("Document D2 and D3", "changelog.d/docs.md", "docs/parity/DIVERGENCES.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	byNote := map[string]Entry{}
	var d3 *Entry
	for i, e := range l.Entries {
		byNote[e.Note] = e
		if e.Origin == "divergence" && e.Divergence == "D3" {
			d3 = &l.Entries[i]
		}
	}
	if e := byNote["Escape lets a stuck tool go after a grace period (D2)."]; e.Class != ClassAheadOfPi || e.Divergence != "D2" {
		t.Errorf("the fix note of D2 = %+v", e)
	}
	if e := byNote["The divergence page lists D2 and D3."]; e.Class != ClassOwn || e.Divergence != "" {
		t.Errorf("a note that lists several divergences took one: %+v", e)
	}
	if d3 == nil || d3.Class != ClassAheadOfPi || d3.PiIssue != piRepo+"/issues/9886" || d3.Title != "Queued messages (Pi #9886)" || d3.Symptom != "PiG keeps queued custom messages." {
		t.Errorf("a record whose heading names a Pi issue is a Pi defect fixed first: %+v", d3)
	}
}

// A fix that landed on the public branch first and reached the development branch twice (the public commit and the development commit it follows up) keeps its one entry after the squash landing, which drops the development commit.
func TestASquashLandingKeepsAFollowUpOfAMissingCommit(t *testing.T) {
	dev := newFixture(t)
	dev.run("checkout", "-q", "-b", "dev")
	dev.write("overlay.go", "package x\n")
	first := dev.commit("Fix a deadlock in the overlay", "overlay.go")
	dev.run("checkout", "-q", "main")
	dev.write("overlay.go", "package x\n\n// landed\n")
	public := dev.commit("Fix a deadlock in the overlay (#5)", "overlay.go")
	dev.run("checkout", "-q", "dev")
	dev.run("-c", "user.name=T", "-c", "user.email=t@example.com", "merge", "-q", "--no-edit", "-X", "theirs", "main")
	dev.write("automation/ci/bugledger/exempt.txt", public[:10]+" see "+first[:10]+"\n")
	if err := run(dev.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	dev.commit("Add the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md", "automation/ci/bugledger/exempt.txt")
	committed, err := os.ReadFile(filepath.Join(dev.root, jsonPath))
	if err != nil {
		t.Fatal(err)
	}

	pubRoot := filepath.Join(t.TempDir(), "pub")
	dev.run("clone", "-q", "--no-local", "--single-branch", "--branch", "main", dev.root, pubRoot)
	pub := testRepo{t: t, root: pubRoot}
	extractArchive(t, dev.root, "dev", pubRoot)
	pub.run("add", "-A")
	pub.run("commit", "-q", "-m", "Land the development branch (#6)")
	if _, ok := (repo{root: pubRoot}).resolve(first); ok {
		t.Fatal("the squashed repository must not hold the development commit")
	}
	if err := run(pub.root, "0.4.1", true, true); err != nil {
		t.Fatalf("a follow-up whose target the squash dropped must keep the ledger valid: %v", err)
	}
	if err := run(pub.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	if regenerated, _ := os.ReadFile(filepath.Join(pub.root, jsonPath)); !bytes.Equal(regenerated, committed) {
		t.Fatalf("regenerating on a squash landing changed the ledger:\n%s\nwant\n%s", regenerated, committed)
	}
}

func TestACommitTitleKeepsItsPublicHead(t *testing.T) {
	r := newFixture(t)
	r.write("render.go", "package x\n")
	r.commit("fix: the renderer draws on the options terminal (review 14's reuse silenced it)", "render.go")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 || l.Entries[0].Title != "fix: the renderer draws on the options terminal" {
		t.Fatalf("entries = %+v", l.Entries)
	}
}

// A pull request that fixes a bug regenerates the ledger before it merges, so the ledger names the pull request's commits. The squash merge replaces them with one commit titled after the pull request. That commit is the landing of the entries it carries, so the branch it lands on still passes the check, and regenerating there records the squash commit as a fix commit of those entries.
func TestAFixTitledSquashMergeJoinsTheEntriesItLands(t *testing.T) {
	for _, c := range []struct {
		name, msg string
		fragment  bool
	}{
		{name: "release note", msg: "b: stop the loop", fragment: true},
		{name: "fix-titled commit", msg: "Fix a hang in b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dev := newFixture(t)
			release := dev.run("rev-parse", "HEAD")
			dev.write("b.go", "package x\n")
			paths := []string{"b.go"}
			if c.fragment {
				dev.write("changelog.d/b.md", "### Fixed\n\n- The b loop no longer hangs.\n")
				paths = append(paths, "changelog.d/b.md")
			}
			fix := dev.commit(c.msg, paths...)
			if err := run(dev.root, "0.4.1", false, false); err != nil {
				t.Fatal(err)
			}
			dev.commit("Regenerate the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md")
			if err := run(dev.root, "0.4.1", true, true); err != nil {
				t.Fatalf("the pull request's history must verify strictly: %v", err)
			}

			pub := testRepo{t: t, root: t.TempDir()}
			pub.run("init", "-q", "-b", "main")
			extract := func(rev string) {
				t.Helper()
				extractArchive(t, dev.root, rev, pub.root)
			}
			extract(release)
			pub.run("add", "-A")
			pub.run("commit", "-q", "-m", "Release 0.4.1")
			pub.run("rm", "-q", "-r", ".")
			extract("HEAD")
			pub.run("add", "-A")
			squashed := pub.commit("Fix a hang in b (#7)", ".")
			if _, ok := (repo{root: pub.root}).resolve(fix); ok {
				t.Fatal("the squashed repository must not hold the pull request's commit")
			}
			if err := run(pub.root, "0.4.1", true, false); err != nil {
				t.Fatalf("a fix-titled squash merge must keep the check green: %v", err)
			}
			l, err := build(pub.root, "0.4.1")
			if err != nil {
				t.Fatal(err)
			}
			if len(l.Entries) != 1 {
				t.Fatalf("the squash commit must join the landed entry, not add one: %+v", l.Entries)
			}
			var hashes []string
			for _, cm := range l.Entries[0].Commits {
				hashes = append(hashes, cm.Hash)
			}
			if !slices.Contains(hashes, fix[:10]) || !slices.Contains(hashes, squashed[:10]) || l.Entries[0].Commits[slices.Index(hashes, squashed[:10])].PR != "7" {
				t.Fatalf("entry commits = %+v, want the pull request's %s and the squash %s (#7)", l.Entries[0].Commits, fix[:10], squashed[:10])
			}
			// The next pull request lands only its own entry: the earlier squash commit is not a fix commit of it.
			dev.write("c.go", "package x\n")
			fixC := dev.commit("Fix a crash in c", "c.go")
			if err := run(dev.root, "0.4.1", false, false); err != nil {
				t.Fatal(err)
			}
			dev.commit("Regenerate the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md")
			pub.run("rm", "-q", "-r", ".")
			extract("HEAD")
			pub.run("add", "-A")
			squashedC := pub.commit("Fix a crash in c (#8)", ".")
			if err := run(pub.root, "0.4.1", true, false); err != nil {
				t.Fatalf("a second fix-titled squash merge must keep the check green: %v", err)
			}
			if l, err = build(pub.root, "0.4.1"); err != nil {
				t.Fatal(err)
			}
			got := map[string][]string{}
			for _, e := range l.Entries {
				for _, cm := range e.Commits {
					got[e.Title] = append(got[e.Title], cm.Hash)
				}
			}
			titleB := c.msg
			if c.fragment {
				titleB = "The b loop no longer hangs"
			}
			for title, want := range map[string][]string{titleB: {fix[:10], squashed[:10]}, "Fix a crash in c": {fixC[:10], squashedC[:10]}} {
				g := slices.Sorted(slices.Values(got[title]))
				if !slices.Equal(g, slices.Sorted(slices.Values(want))) {
					t.Errorf("entry %q commits = %v, want %v", title, g, want)
				}
			}
			if len(l.Entries) != 2 {
				t.Errorf("entries = %+v, want two", l.Entries)
			}
			if err := runWith(pub.root, "0.4.1", false, false, true); err != nil {
				t.Fatal(err)
			}
			pub.commit("Regenerate the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md")
			if err := run(pub.root, "0.4.1", true, true); err != nil {
				t.Fatalf("the ledger regenerated after the squash must verify strictly: %v", err)
			}
		})
	}
}

// A fix-titled commit that changes only tests, documents, generated records or build tooling is not a bug in a release and needs no entry.
func TestAFixTitledCommitOutsideShippedCodeHasNoEntry(t *testing.T) {
	r := newFixture(t)
	r.write("x_test.go", "package x\n\nfunc TestX(t *testing.T) {}\n")
	r.write("docs/guide.md", "# Guide\n")
	r.write("Makefile", "all:\n")
	r.write("automation/make/ci.mk", "ci:\n")
	r.commit("Fix a flaky test, the guide and the build", "x_test.go", "docs/guide.md", "Makefile", "automation/make/ci.mk")
	r.write("x.go", "package x\n")
	shippedFix := r.commit("Fix the x crash", "x.go")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 || len(l.Entries[0].Commits) != 1 || !strings.HasPrefix(shippedFix, l.Entries[0].Commits[0].Hash) {
		t.Fatalf("entries = %+v, want only the fix of shipped code %s", l.Entries, shippedFix[:10])
	}
}

// A divergence record that gains a Pi defect after the ledger was written fails the check: the committed ledger calls it a deliberate difference.
func TestVerifyFailsWhenADeliberateDifferenceBecomesAPiDefect(t *testing.T) {
	r := newFixture(t)
	r.write("tool.go", "package x\n")
	record := "\n## D2 Aborted tools\n\nWhat: PiG stops.\n\nRemove when: Pi stops waiting.\n\nSCRUTINIZED:approved\n"
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture+record)
	r.commit("tool: stop an aborted tool (D2)", "tool.go", "docs/parity/DIVERGENCES.md")
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	r.commit("Add the ledger", "docs/bug-ledger.json", "docs/site/docs/bug-ledger.md")
	if err := run(r.root, "0.4.1", true, false); err != nil {
		t.Fatal(err)
	}
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture+strings.Replace(record, "Remove when:", "Pi bug: Pi waits forever.\n\nRemove when:", 1))
	r.commit("Record the Pi defect of D2", "docs/parity/DIVERGENCES.md")
	err := run(r.root, "0.4.1", true, false)
	if err == nil || !strings.Contains(err.Error(), "divergence D2 fixes a Pi defect but the ledger lists it as a deliberate difference") {
		t.Fatalf("err = %v", err)
	}
}

// A ledger written while a merge is in progress would read HEAD's history without the merged branch's fix commits and fail the check once the merge is committed, so the tool refuses until the merge is committed.
func TestTheLedgerWaitsForAPendingMergeToBeCommitted(t *testing.T) {
	r := newFixture(t)
	r.run("checkout", "-q", "-b", "side")
	r.write("side.go", "package x\n")
	r.commit("Fix a crash on the side branch", "side.go")
	r.run("checkout", "-q", "main")
	r.write("main.go", "package x\n")
	r.commit("Add main", "main.go")
	r.run("-c", "user.name=T", "-c", "user.email=t@example.com", "merge", "-q", "--no-commit", "--no-ff", "side")
	if err := run(r.root, "0.4.1", false, false); err == nil || !strings.Contains(err.Error(), "a merge is in progress") {
		t.Fatalf("regenerating during a merge: err = %v", err)
	}
	r.run("-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--no-edit")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 || l.Entries[0].Title != "Fix a crash on the side branch" {
		t.Fatalf("after the merge commit the side branch's fix has its entry: %+v", l.Entries)
	}
}

// A shallow clone shows its oldest commit as a root that adds every file, so a small fix reads as a squash; the tool says the clone is shallow instead.
func TestTheLedgerRefusesAShallowClone(t *testing.T) {
	r := newFixture(t)
	r.write("a.go", "package x\n")
	r.commit("Add a", "a.go")
	r.write("b.go", "package x\n")
	r.commit("Add b", "b.go")
	dst := filepath.Join(t.TempDir(), "shallow")
	r.run("clone", "-q", "--depth=1", "file://"+r.root, dst)
	for _, check := range []bool{false, true} {
		if err := run(dst, "0.4.1", check, false); err == nil || !strings.Contains(err.Error(), "shallow clone") {
			t.Fatalf("check=%v on a shallow clone: err = %v", check, err)
		}
	}
}

// A fix committed on the first-parent line and followed directly by a merge keeps its fix commit: the merge's first parent is the fix itself, so the merge did not bring it in.
func TestAFixFollowedByAMergeKeepsItsCommit(t *testing.T) {
	r := newFixture(t)
	r.run("checkout", "-q", "-b", "side")
	r.write("side.go", "package x\n")
	r.commit("Add side", "side.go")
	r.run("checkout", "-q", "main")
	r.write("tree.go", "package x\n")
	r.write("changelog.d/tree.md", "### Fixed\n\n- A request after tree navigation no longer fails.\n")
	fix := r.commit("tree: end the tool flow", "tree.go", "changelog.d/tree.md")
	r.run("-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "--no-edit", "side")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 || len(l.Entries[0].Commits) != 1 || !strings.HasPrefix(fix, l.Entries[0].Commits[0].Hash) {
		t.Fatalf("entries = %+v, want the note fixed by %s", l.Entries, fix[:10])
	}
}

// A fragment of several notes in a short lane must not give every note every commit of the lane: a divergence number names one fix, so a note that cites D3 carries the commits that cite D3, their tests and their root cause, and nothing that belongs to the note that cites D4.
func TestNotesThatCiteDifferentDivergencesDoNotShareFixes(t *testing.T) {
	r := newFixture(t)
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestAFix(t *testing.T) {}\n")
	r.commit("Fix a stalled stream (D3)\n\nRoot cause: the reader never saw the idle timer.", "a.go", "a_test.go")
	r.write("b.go", "package x\n")
	r.write("b_test.go", "package x\n\nfunc TestBFix(t *testing.T) {}\n")
	r.commit("Fix a lost signature (D4)\n\nRoot cause: the detail filter required text.", "b.go", "b_test.go")
	r.write("changelog.d/two.md", "### Fixed\n\n- A stalled stream ends after the idle timeout (D3).\n- A signature-only reasoning detail is kept (D4).\n")
	r.commit("changelog.d: two", "changelog.d/two.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct{ test, cause string }{
		"D3": {"a_test.go::TestAFix", "the reader never saw the idle timer."},
		"D4": {"b_test.go::TestBFix", "the detail filter required text."},
	}
	seen := 0
	for _, e := range l.Entries {
		for d, w := range want {
			if !strings.Contains(e.Note, "("+d+")") {
				continue
			}
			seen++
			if !slices.Equal(e.Tests, []string{w.test}) {
				t.Errorf("%s tests = %v, want only %s", d, e.Tests, w.test)
			}
			if e.RootCause != w.cause {
				t.Errorf("%s root cause = %q, want %q", d, e.RootCause, w.cause)
			}
			if len(e.Commits) != 1 {
				t.Errorf("%s commits = %+v, want only the commit that cites it", d, e.Commits)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("found %d of the 2 entries in %+v", seen, l.Entries)
	}
}

// A fix marker that names the commit of another divergence fails the build instead of publishing a wrong attribution.
func TestAMarkerNamingAnotherDivergencesCommitFailsTheBuild(t *testing.T) {
	r := newFixture(t)
	r.write("a.go", "package x\n")
	a := r.commit("Fix a stalled stream (D3)", "a.go")
	r.write("b.go", "package x\n")
	b := r.commit("Fix a lost signature (D4)", "b.go")
	r.write("changelog.d/two.md", "### Fixed\n\n- A stalled stream ends after the idle timeout (D3). <!-- fix: "+b[:10]+" -->\n- A signature-only reasoning detail is kept (D4). <!-- fix: "+b[:10]+" -->\n")
	r.commit("changelog.d: two", "changelog.d/two.md")
	_ = a
	_, err := build(r.root, "0.4.1")
	if err == nil || !strings.Contains(err.Error(), "cross-attribution") || !strings.Contains(err.Error(), "D4") {
		t.Fatalf("build must fail with a cross-attribution error naming D4, got %v", err)
	}
}

// A commit that writes several notes does not make its short lane part of every note: each note of the fragment would otherwise carry the fix commits of all the others.
func TestAFragmentOfSeveralNotesDoesNotShareItsShortLane(t *testing.T) {
	r := newFixture(t)
	r.write("alpha.go", "package x\n")
	alpha := r.commit("Fix the alpha parser crash", "alpha.go")
	r.write("beta.go", "package x\n")
	beta := r.commit("Fix the beta renderer", "beta.go")
	r.write("changelog.d/two.md", "### Fixed\n\n- The alpha parser no longer crashes on empty input.\n- The beta renderer draws the last line.\n")
	r.commit("changelog.d: two notes", "changelog.d/two.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l.Entries {
		if e.Origin != "release note" {
			continue
		}
		other := beta
		if strings.Contains(e.Note, "beta") {
			other = alpha
		}
		for _, c := range e.Commits {
			if strings.HasPrefix(other, c.Hash) {
				t.Errorf("%q carries the other note's fix %s: %+v", e.Note, c.Hash, e.Commits)
			}
		}
	}
}

// The commit that wrote a note stands in for its fix when no commit cites the note's divergence. Its message may cite another note's divergence; that is not a cross-attribution.
func TestTheNoteCommitMayCiteAnotherDivergence(t *testing.T) {
	r := newFixture(t)
	r.write("b.go", "package x\n")
	r.write("changelog.d/two.md", "### Fixed\n\n- A stalled stream ends after the idle timeout (D3).\n- A signature-only reasoning detail is kept (D4).\n")
	note := r.commit("Keep a signature-only detail (D4) and record both notes", "b.go", "changelog.d/two.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatalf("the note commit's own divergence is not a cross-attribution: %v", err)
	}
	for _, e := range l.Entries {
		if strings.Contains(e.Note, "(D3)") && (len(e.Commits) != 1 || !strings.HasPrefix(note, e.Commits[0].Hash)) {
			t.Errorf("D3 entry commits = %+v, want the note commit %s", e.Commits, note[:10])
		}
	}
}

// A note that cites no divergence never takes a commit that cites a divergence another note claims, even from a short lane.
func TestANoteWithoutADivergenceSkipsAnotherNotesDivergenceCommit(t *testing.T) {
	r := newFixture(t)
	r.write("a.go", "package x\n")
	stalled := r.commit("Fix a stalled stream (D3)", "a.go")
	r.write("changelog.d/stream.md", "### Fixed\n\n- A stalled stream ends after the idle timeout (D3).\n")
	r.commit("changelog.d: stream", "changelog.d/stream.md")
	r.write("b.go", "package x\n")
	r.write("changelog.d/beta.md", "### Fixed\n\n- The beta renderer draws the last line.\n")
	r.commit("beta: draw the last line", "b.go", "changelog.d/beta.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l.Entries {
		if !strings.Contains(e.Note, "beta") {
			continue
		}
		for _, c := range e.Commits {
			if strings.HasPrefix(stalled, c.Hash) {
				t.Errorf("the beta note took the D3 fix %s: %+v", c.Hash, e.Commits)
			}
		}
	}
}

// A maintainer who lands a contributor's change inside a larger commit credits them with a Co-authored-by trailer
// (.github/CONTRIBUTING.md), so the release notes thank a co-author as they thank a commit author. One person credited by
// two names (same email) or two emails (same name) is thanked once, under the name of the first commit that credits them;
// the maintainer, bots, coding agents and a trailer without an email are not thanked.
func TestContributorsCountCoAuthoredByTrailers(t *testing.T) {
	r := newFixture(t)
	base := r.run("rev-parse", "HEAD")
	land := func(file, author, message string) {
		r.write(file, "package x\n")
		r.run("add", "--", file)
		r.run("commit", "-q", "--author", author, "-m", message)
	}
	land("a.go", "Yu LI <liyu1981@gmail.com>", "a: change")
	land("b.go", "Michael Kinsy <mrkinsy5@gmail.com>", "b: land a contributor's login carrier\n\nCo-authored-by: Dávid Balatoni <balcsida@gmail.com>\nSigned-off-by: Michael Kinsy <mrkinsy5@gmail.com>")
	land("c.go", "Michael Kinsy <mrkinsy5@gmail.com>", "c: more\n\n"+
		"Co-authored-by: balcsida <balcsida@gmail.com>\n"+
		"Co-authored-by: Yu LI <yu@example.com>\n"+
		"Co-authored-by: Volker Mauel <volkermauel@gmail.com>\n"+
		"Co-authored-by: Michael Kinsy <54590707+MichaelKinsy@users.noreply.github.com>\n"+
		"Co-authored-by: dependabot[bot] <49699333+dependabot[bot]@users.noreply.github.com>\n"+
		"Co-authored-by: Cursor <cursoragent@cursor.com>\n"+
		"Co-authored-by: a reviewer\n"+
		"Signed-off-by: Michael Kinsy <mrkinsy5@gmail.com>")
	var b strings.Builder
	if err := writeContributors(&b, repo{root: r.root}, base); err != nil {
		t.Fatal(err)
	}
	want := "## Contributors\n\nThanks to the contributors whose commits are in this release: Dávid Balatoni, Volker Mauel, Yu LI.\n\n"
	if b.String() != want {
		t.Fatalf("contributors =\n%q\nwant\n%q", b.String(), want)
	}
}

// squashOf commits a fix with a test on a side branch and lands the same files on main as one squash commit whose message message(side) builds; it then removes the side commit from the repository, as the host's garbage collection does after a squash merge. It returns the side commit's full sha and the squash commit's.
func (r testRepo) squashOf(message func(side string) string) (side, squash string) {
	r.t.Helper()
	r.run("checkout", "-q", "-b", "side")
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	side = r.commit("a: handle empty input", "a.go", "a_test.go")
	r.run("checkout", "-q", "main")
	r.run("branch", "-q", "-D", "side")
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	squash = r.commit(message(side), "a.go", "a_test.go")
	r.run("reflog", "expire", "--expire=now", "--all")
	r.run("gc", "-q", "--prune=now")
	return side, squash
}

// A marker that names a commit a squash removed resolves through the squash commit's "Fix-Commit: <full sha>" trailer, and the entry takes the tests of the squash commit's diff. Without a trailer, or with one that names another or an abbreviated sha, the marker still names no commit.
func TestAFixMarkerResolvesThroughTheFixCommitTrailerOfASquash(t *testing.T) {
	other := strings.Repeat("ab", 20)
	for _, tc := range []struct {
		name    string
		message func(side string) string
		marker  func(side string) string
		ok      bool
	}{
		{"matching trailer", func(s string) string { return "Squash (#9)\n\nFix-Commit: " + s }, func(s string) string { return s[:10] }, true},
		{"matching trailer among others, full-length marker", func(s string) string { return "Squash (#9)\n\nFix-Commit: " + other + "\nFix-Commit: " + s }, func(s string) string { return s }, true},
		{"no trailer", func(string) string { return "Squash (#9)" }, func(s string) string { return s[:10] }, false},
		{"a trailer naming a different sha", func(string) string { return "Squash (#9)\n\nFix-Commit: " + other }, func(s string) string { return s[:10] }, false},
		{"an abbreviated trailer", func(s string) string { return "Squash (#9)\n\nFix-Commit: " + s[:12] }, func(s string) string { return s[:10] }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFixture(t)
			side, squash := r.squashOf(tc.message)
			r.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+tc.marker(side)+" -->\n")
			r.commit("Note the fix", "changelog.d/a.md")
			l, err := build(r.root, "0.4.1")
			if !tc.ok {
				if err == nil || !strings.Contains(err.Error(), "not a commit") {
					t.Fatalf("the marker must not resolve, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(l.Entries) != 1 {
				t.Fatalf("entries = %+v", l.Entries)
			}
			e := l.Entries[0]
			if len(e.Commits) != 1 || !strings.HasPrefix(squash, e.Commits[0].Hash) || !slices.Equal(e.Tests, []string{"a_test.go::TestAFixed"}) {
				t.Fatalf("entry = %+v, want the squash commit %s and its test", e, squash[:10])
			}
		})
	}
}

// A marker that names a commit HEAD reaches stays that commit even when a later commit carries a trailer for it.
func TestAReachableFixMarkerIgnoresFixCommitTrailers(t *testing.T) {
	r := newFixture(t)
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestAFixed(t *testing.T) {}\n")
	fix := r.commit("a: handle empty input", "a.go", "a_test.go")
	r.write("b.go", "package x\n")
	r.commit("b: unrelated\n\nFix-Commit: "+fix, "b.go")
	r.write("changelog.d/a.md", "### Fixed\n\n- Empty input no longer crashes. <!-- fix: "+fix[:10]+" -->\n")
	r.commit("Note the fix", "changelog.d/a.md")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if e := l.Entries[0]; len(e.Commits) != 1 || !strings.HasPrefix(fix, e.Commits[0].Hash) {
		t.Fatalf("entry = %+v, want the reachable commit %s", e, fix[:10])
	}
}

// fixedGitDates makes every commit of a test repository reproducible: a commit hash is the ID of its entries, and a rule of the check
// starts on a day (causeRequiredFrom), so no test may depend on the clock. newFixture pins this date, a day before that rule; a test
// about a later day names it with commitAt.
func fixedGitDates(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_AUTHOR_DATE", "2026-02-03T04:05:06Z")
	t.Setenv("GIT_COMMITTER_DATE", "2026-02-03T04:05:06Z")
}

// gitDateVars are the variables that pin the dates of the commits git writes.
var gitDateVars = []string{"GIT_AUTHOR_DATE", "GIT_COMMITTER_DATE"}

// TestMain drops the commit dates the caller's environment pins, so that only a test's own pin (fixedGitDates, commitAt) satisfies
// requirePinnedDates.
func TestMain(m *testing.M) {
	for _, name := range gitDateVars {
		if err := os.Unsetenv(name); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

// unpinnedDates names the commit dates the test has left to the clock, or returns "".
func unpinnedDates() string {
	var missing []string
	for _, name := range gitDateVars {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	return strings.Join(missing, ", ")
}

// requirePinnedDates fails a test that runs git in a test repository without pinning the author and committer dates: such a commit
// is dated by the clock, and the seven tests that made one failed from the first day of the cause rule on.
func requirePinnedDates(t *testing.T) {
	t.Helper()
	if missing := unpinnedDates(); missing != "" {
		t.Fatalf("the test runs git in a test repository without pinning %s: call fixedGitDates or commitAt first, a commit must not be dated by the clock", missing)
	}
}

// The guard names each date a test leaves to the clock.
func TestAnUnpinnedCommitDateIsNamed(t *testing.T) {
	fixedGitDates(t)
	if got := unpinnedDates(); got != "" {
		t.Fatalf("with both dates pinned the guard names %q", got)
	}
	t.Setenv("GIT_COMMITTER_DATE", "")
	if got := unpinnedDates(); got != "GIT_COMMITTER_DATE" {
		t.Fatalf("the guard names %q, want the committer date", got)
	}
	t.Setenv("GIT_AUTHOR_DATE", "")
	if got := unpinnedDates(); got != "GIT_AUTHOR_DATE, GIT_COMMITTER_DATE" {
		t.Fatalf("the guard names %q, want both dates", got)
	}
}

// addFix writes a changelog fragment for one fix, adds its entry to the ledger the way a contributor does (make bug-ledger), and commits.
func addFix(t *testing.T, r testRepo, name, text string) {
	t.Helper()
	r.write("changelog.d/"+name+".md", "### Fixed\n\n- "+text+"\n")
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	r.commit(name+": fix it", "changelog.d/"+name+".md", jsonPath, pagePath)
}

func ledgerIDs(t *testing.T, r testRepo) []string {
	t.Helper()
	l, _, err := readCommitted(r.root)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range l.Entries {
		ids = append(ids, e.ID)
	}
	return ids
}

// merge merges branch into the checked-out branch, failing the test on a conflict.
func merge(t *testing.T, r testRepo, branch string) {
	t.Helper()
	requirePinnedDates(t)
	cmd := exec.Command("git", "-C", r.root, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "--no-edit", branch)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		diff, _ := exec.Command("git", "-C", r.root, "diff").CombinedOutput()
		if len(diff) > 3000 {
			diff = diff[:3000]
		}
		t.Fatalf("merging %s: %v\n%s\n%s", branch, err, out, diff)
	}
}

// Two pull requests that each add a fix change the committed ledger. They must merge without a conflict in either order, the merged ledger
// must be the same either way, and the check must still pass on it, so no merge of main needs a regeneration.
func TestTwoBranchesThatAddFixesMergeCleanlyInEitherOrder(t *testing.T) {
	fixedGitDates(t)
	r := newFixture(t)
	for i := range 24 {
		r.write("changelog.d/base"+strconv.Itoa(i)+".md", "### Fixed\n\n- Base bug number "+strconv.Itoa(i)+" no longer happens.\n")
		r.write("base"+strconv.Itoa(i)+".go", "package x\n")
		r.commit("base "+strconv.Itoa(i)+": fix it", "changelog.d/base"+strconv.Itoa(i)+".md", "base"+strconv.Itoa(i)+".go")
	}
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	r.commit("Add the ledger", jsonPath, pagePath)
	r.run("branch", "base")

	const textA, textB = "The first new bug no longer happens.", "The second new bug no longer happens."
	r.run("checkout", "-q", "-b", "a", "base")
	addFix(t, r, "alpha", textA)
	r.run("checkout", "-q", "-b", "b", "base")
	addFix(t, r, "beta", textB)

	merged := map[string][]byte{}
	for _, order := range [][2]string{{"a", "b"}, {"b", "a"}} {
		r.run("checkout", "-q", "-B", "merge-"+order[0]+order[1], order[0])
		merge(t, r, order[1])
		if err := run(r.root, "0.4.1", true, false); err != nil {
			t.Fatalf("merging %s into %s: the check fails on the merged ledger: %v", order[1], order[0], err)
		}
		ids := ledgerIDs(t, r)
		if !slices.IsSorted(ids) {
			t.Fatalf("the ledger is not listed by ID: %v", ids)
		}
		l, data, err := readCommitted(r.root)
		if err != nil {
			t.Fatal(err)
		}
		notes := 0
		var at []int
		for i, e := range l.Entries {
			if e.Note == textA || e.Note == textB {
				notes++
				at = append(at, i)
			}
		}
		// The premise: the two entries land in different places. Two entries that sort into the same gap of the list do conflict, as any two
		// insertions at one place do; the IDs here are fixed by the dates above, so this holds on every run.
		if len(at) != 2 || at[1]-at[0] < 3 || at[1] == len(l.Entries)-1 {
			t.Fatalf("the new entries sit at %v of %d; pick texts whose IDs sort apart", at, len(l.Entries))
		}
		if notes != 2 || len(l.Entries) != 26 {
			t.Fatalf("merged ledger has %d entries, %d of the new ones, want 26 and 2", len(l.Entries), notes)
		}
		page, err := os.ReadFile(filepath.Join(r.root, pagePath))
		if err != nil {
			t.Fatal(err)
		}
		merged[order[0]+order[1]] = append(data, page...)
	}
	if !bytes.Equal(merged["ab"], merged["ba"]) {
		t.Error("merging in the other order gives a different ledger")
	}
}

// The gate is as strict as before: a branch that adds a fix and leaves the ledger as it was fails, whether or not main moved.
func TestTheCheckStillFailsOnAStaleLedgerAfterAMerge(t *testing.T) {
	fixedGitDates(t)
	r := newFixture(t)
	addFix(t, r, "alpha", "The first bug no longer happens.")
	r.run("branch", "base")
	r.run("checkout", "-q", "-b", "side", "base")
	addFix(t, r, "beta", "The second bug no longer happens.")
	r.run("checkout", "-q", "-b", "forgot", "base")
	r.write("changelog.d/gamma.md", "### Fixed\n\n- The third bug no longer happens.\n")
	r.commit("gamma: fix it", "changelog.d/gamma.md")
	merge(t, r, "side")
	err := run(r.root, "0.4.1", true, false)
	if err == nil || !strings.Contains(err.Error(), "no ledger entry for") || !strings.Contains(err.Error(), "The third bug no longer happens") {
		t.Fatalf("a fragment without a ledger entry must fail the check after a merge, got %v", err)
	}
	if strings.Contains(err.Error(), "The second bug") {
		t.Errorf("the merged-in entry is in the ledger, but the check names it: %v", err)
	}
	// An entry edited out of the JSON while the page keeps it fails too.
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	l, _, err := readCommitted(r.root)
	if err != nil {
		t.Fatal(err)
	}
	l.Entries = l.Entries[1:]
	data, err := marshalJSON(l)
	if err != nil {
		t.Fatal(err)
	}
	r.write(jsonPath, string(data))
	if err := run(r.root, "0.4.1", true, false); err == nil {
		t.Fatal("a ledger from which an entry was dropped must fail the check")
	}
}

// make bug-ledger changes only what the branch adds: a committed entry whose fix is recorded stays as it was even when the history would now
// give it another commit list, and a refresh recomputes it.
func TestRegenerationKeepsCommittedEntriesUntilARefresh(t *testing.T) {
	fixedGitDates(t)
	r := newFixture(t)
	r.write("b.go", "package x\n")
	r.commit("Fix a crash in b", "b.go")
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	r.commit("Add the ledger", jsonPath, pagePath)
	before, err := os.ReadFile(filepath.Join(r.root, jsonPath))
	if err != nil {
		t.Fatal(err)
	}
	// A follow-up commit joins the entry of the first, which gives it a second commit.
	r.write("b.go", "package x\n\n// again\n")
	followUp := r.commit("Fix the crash in b again\n\nBug-Ledger: see "+r.run("rev-parse", "HEAD~1")[:10], "b.go")
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(filepath.Join(r.root, jsonPath)); !bytes.Equal(before, after) {
		t.Fatal("make bug-ledger rewrote a committed entry that records its fix")
	}
	if err := runWith(r.root, "0.4.1", false, false, true); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(filepath.Join(r.root, jsonPath)); !strings.Contains(string(after), followUp[:10]) {
		t.Fatal("a refresh must give the entry the follow-up commit")
	}
}

var pendingID = regexp.MustCompile(`^BF-[0-9a-f]{7}$`)

// An entry with no commit yet is named after its text, not after its place in the list, so a pending entry keeps its ID when another branch's
// entry lands before it and two branches never pick the same pending ID. The ID looks like a commit hash, so pending entries do not all sort last.
func TestPendingEntriesAreNamedAfterTheirText(t *testing.T) {
	r := newFixture(t)
	r.write("changelog.d/one.md", "### Fixed\n\n- The first bug no longer happens.\n")
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	first := ledgerIDs(t, r)
	r.write("changelog.d/two.md", "### Fixed\n\n- The second bug no longer happens.\n")
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	both := ledgerIDs(t, r)
	if len(first) != 1 || len(both) != 2 || !slices.Contains(both, first[0]) {
		t.Fatalf("the first entry's ID changed when another was added: %v then %v", first, both)
	}
	for _, id := range both {
		if !pendingID.MatchString(id) {
			t.Errorf("pending ID %q is not named after the entry's text", id)
		}
	}
}

// commitAt commits with a fixed author and committer date, so a test can say which commit is older and gets the same hashes on every run.
func commitAt(t *testing.T, r testRepo, date, msg string, paths ...string) string {
	t.Helper()
	t.Setenv("GIT_AUTHOR_DATE", date)
	t.Setenv("GIT_COMMITTER_DATE", date)
	return r.commit(msg, paths...)
}

// writeLedger replaces the committed ledger by l, listing the entries in the order l has them.
func writeLedger(t *testing.T, r testRepo, l *Ledger) {
	t.Helper()
	data, err := marshalJSON(l)
	if err != nil {
		t.Fatal(err)
	}
	r.write(jsonPath, string(data))
	r.write(pagePath, renderMarkdown(l))
}

// entriesByFirstCommit counts the committed entries by their first fix commit, and returns the number of entries.
func entriesByFirstCommit(t *testing.T, r testRepo) (map[string]int, int) {
	t.Helper()
	l, _, err := readCommitted(r.root)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, e := range l.Entries {
		if len(e.Commits) > 0 {
			counts[e.Commits[0].Hash]++
		}
	}
	return counts, len(l.Entries)
}

func committedBytes(t *testing.T, r testRepo) []byte {
	t.Helper()
	var out []byte
	for _, p := range []string{jsonPath, pagePath} {
		data, err := os.ReadFile(filepath.Join(r.root, p))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, data...)
	}
	return out
}

// squashedThenMerged builds the history of a branch that a squash landing replaced the development commits of, and that then merged a branch cut
// from the development history, which brings back all but the last of those commits and adds one fix. The development fixes share one title, so
// their entries share one identity, and the committed ledger, written on the development history, lists the entry of fixes[dup] twice, as an
// earlier regeneration left it. With reversed, the committed files list their entries in reverse order. It returns the repository, the
// development fixes and the fix the merged branch adds.
func squashedThenMerged(t *testing.T, dup int, reversed bool) (r testRepo, fixes []string, other string) {
	t.Helper()
	fixedGitDates(t)
	r = newFixture(t)
	r.run("checkout", "-q", "-b", "dev")
	for i := range 3 {
		name := "crash" + strconv.Itoa(i) + ".go"
		r.write(name, "package x\n\n// crash "+strconv.Itoa(i)+"\n")
		fixes = append(fixes, r.commit("Fix the crash", name))
	}
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	l, _, err := readCommitted(r.root)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 3 {
		t.Fatalf("the development ledger has %d entries, want 3", len(l.Entries))
	}
	at := slices.IndexFunc(l.Entries, func(e Entry) bool { return e.Commits[0].Hash == fixes[dup][:10] })
	if at < 0 {
		t.Fatalf("no entry for %s in %v", fixes[dup], l.Entries)
	}
	twin := l.Entries[at]
	twin.ID += "-2"
	l.Entries = append(l.Entries, twin)
	canonical(l)
	if reversed {
		slices.Reverse(l.Entries)
	}
	writeLedger(t, r, l)
	r.commit("Add the ledger", jsonPath, pagePath)

	r.run("branch", "follow", fixes[1])
	r.run("checkout", "-q", "follow")
	r.write("other.go", "package x\n")
	other = r.commit("Fix a different crash", "other.go")
	r.run("checkout", "-q", "main")
	r.run("checkout", "-q", "dev", "--", ".")
	r.commit("Land the development branch (#7)", ".")
	r.run("branch", "-D", "-q", "dev")
	merge(t, r, "follow")
	return r, fixes, other
}

// A squash landing keeps the development commits out of the history, and a merge of a branch cut from the development history brings some of
// them back. When the committed ledger lists the entry of a commit twice (an earlier regeneration left the copy), the first regeneration must drop
// the copy and nothing else, and the second must change nothing. Matching the committed entries to the generated ones by their position among
// equal titles dropped the entry that sorted last, whatever its commit, and then another on every run. The copy of the entry of the commit that
// stays out of the merged history is a kept entry like any other and stays, as on the branch the squash landed on.
func TestRegenerationAfterAMergeThatBringsBackSquashedCommitsDropsOnlyTheDuplicate(t *testing.T) {
	for dup := range 3 {
		t.Run("copy of entry "+strconv.Itoa(dup), func(t *testing.T) {
			r, fixes, other := squashedThenMerged(t, dup, false)
			if err := run(r.root, "0.4.1", true, false); err == nil {
				t.Fatal("the committed ledger lacks the entry of the merged-in fix, so the check must fail")
			}
			if err := run(r.root, "0.4.1", false, false); err != nil {
				t.Fatal(err)
			}
			want := map[string]int{other[:10]: 1}
			for _, f := range fixes {
				want[f[:10]] = 1
			}
			wantTotal := len(want)
			if dup == len(fixes)-1 {
				want[fixes[dup][:10]] = 2
				wantTotal++
			}
			if counts, total := entriesByFirstCommit(t, r); !maps.Equal(counts, want) || total != wantTotal {
				t.Fatalf("entries by first commit after the regeneration = %v (%d entries), want %v", counts, total, want)
			}
			if err := run(r.root, "0.4.1", true, false); err != nil {
				t.Fatalf("the regenerated ledger must pass the check: %v", err)
			}
			once := committedBytes(t, r)
			if err := run(r.root, "0.4.1", false, false); err != nil {
				t.Fatal(err)
			}
			if twice := committedBytes(t, r); !bytes.Equal(once, twice) {
				t.Fatal("a second regeneration with no new commit changed the ledger")
			}
		})
	}
}

// The order in which the committed files list their entries is not part of the history, so it must not change the regenerated ledger.
func TestRegenerationDoesNotDependOnTheOrderOfTheCommittedEntries(t *testing.T) {
	for dup := range 3 {
		t.Run("copy of entry "+strconv.Itoa(dup), func(t *testing.T) {
			var got [2][]byte
			for i, reversed := range []bool{false, true} {
				r, _, _ := squashedThenMerged(t, dup, reversed)
				if err := run(r.root, "0.4.1", false, false); err != nil {
					t.Fatal(err)
				}
				got[i] = committedBytes(t, r)
			}
			if !bytes.Equal(got[0], got[1]) {
				t.Fatal("the regenerated ledger depends on the order of the committed entries")
			}
		})
	}
}

// mergedOlderFix builds a release branch whose committed ledger lists two fixes that share a title, then merges a branch with a third fix of that
// title that is older than both. It returns the repository and the three fix commits, the committed two first.
func mergedOlderFix(t *testing.T) (testRepo, []string) {
	t.Helper()
	fixedGitDates(t)
	r := newFixture(t)
	base := r.run("rev-parse", "HEAD")
	var fixes []string
	for i, day := range []string{"2026-02-10", "2026-02-11"} {
		name := "crash" + strconv.Itoa(i) + ".go"
		r.write(name, "package x\n\n// crash "+strconv.Itoa(i)+"\n")
		fixes = append(fixes, commitAt(t, r, day+"T12:00:00Z", "Fix the crash", name))
	}
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	commitAt(t, r, "2026-02-12T12:00:00Z", "Add the ledger", jsonPath, pagePath)
	r.run("checkout", "-q", "-b", "side", base)
	r.write("side.go", "package x\n")
	fixes = append(fixes, commitAt(t, r, "2026-02-05T12:00:00Z", "Fix the crash", "side.go"))
	r.run("checkout", "-q", "main")
	merge(t, r, "side")
	return r, fixes
}

// A fix that a merge brings in, older than the committed fixes of the same title, is a new entry. Taking the place of a committed entry (the
// generated entries are in the order of their commit times, the committed ones in the order of their IDs) lists another fix twice and leaves
// this one out of the ledger.
func TestAMergedFixOlderThanCommittedFixesOfTheSameTitleStaysAnEntry(t *testing.T) {
	r, fixes := mergedOlderFix(t)
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{fixes[0][:10]: 1, fixes[1][:10]: 1, fixes[2][:10]: 1}
	if counts, total := entriesByFirstCommit(t, r); !maps.Equal(counts, want) || total != 3 {
		t.Fatalf("entries by first commit = %v (%d entries), want %v", counts, total, want)
	}
	if err := run(r.root, "0.4.1", true, false); err != nil {
		t.Fatalf("the regenerated ledger must pass the check: %v", err)
	}
	once := committedBytes(t, r)
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	if twice := committedBytes(t, r); !bytes.Equal(once, twice) {
		t.Fatal("a second regeneration with no new commit changed the ledger")
	}
}

// A fragment the fold into CHANGELOG.md reworded is matched to the fragments by word overlap. Two fragments that score alike and were written in
// the same second must not be told apart by the order a map lists them in: the same history must give the same ledger on every run.
func TestLocateDoesNotDependOnTheOrderOfAMap(t *testing.T) {
	first := map[string]intro{
		"The loop no longer hangs on exit.":  {Hash: "aaaaaaaaaa", Fragment: true},
		"The loop no longer stalls on exit.": {Hash: "bbbbbbbbbb", Fragment: true},
	}
	b := &builder{order: map[string]int{"aaaaaaaaaa": 7, "bbbbbbbbbb": 7}}
	for range 100 {
		if got := b.locate(first, "The loop no longer freezes on exit."); got != "aaaaaaaaaa" {
			t.Fatalf("locate = %q, want the fragment that sorts first, aaaaaaaaaa", got)
		}
	}
}

// noteOf returns the committed entry that carries note.
func noteOf(t *testing.T, r testRepo, note string) Entry {
	t.Helper()
	l, _, err := readCommitted(r.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l.Entries {
		if e.Note == note {
			return e
		}
	}
	t.Fatalf("no entry for the note %q", note)
	return Entry{}
}

// A divergence that fixes a Pi defect ahead of Pi ends when Pi ships the fix, and its record leaves docs/parity/DIVERGENCES.md. The release note
// of the fix, which a squash landing kept from the committed ledger because the landing replaced its commits, must then lose the divergence and
// the class "fixed ahead of Pi", as it does when the full history regenerates it. Left as it was, the ledger names a divergence that no record
// holds and DIVERGENCES.md and the ledger disagree on every later run.
func TestARetiredDivergenceEndsTheAheadOfPiClassOfAKeptNote(t *testing.T) {
	const note = "Escape lets a stuck tool go after a grace period (D2)."
	retired := divergenceFixture
	dev := newFixture(t)
	release := dev.run("rev-parse", "HEAD")
	dev.write("tool.go", "package x\n")
	dev.write("changelog.d/tool.md", "### Fixed\n\n- "+note+"\n")
	dev.commit("tool: abandon a stuck tool", "tool.go", "changelog.d/tool.md")
	dev.write("docs/parity/DIVERGENCES.md", divergenceFixture+"\n## D2 Aborted tools\n\nWhat: PiG stops.\n\nPi bug: Pi waits forever.\n\nPi issue: https://example.com/pi/issues/1\n\nRemove when: Pi stops waiting.\n\nSCRUTINIZED:approved\n")
	dev.commit("Record D2", "docs/parity/DIVERGENCES.md")
	if err := run(dev.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	dev.commit("Add the ledger", jsonPath, pagePath)
	if e := noteOf(t, dev, note); e.Class != ClassAheadOfPi || e.Divergence != "D2" || e.RemoveWhen == "" {
		t.Fatalf("the note of D2 is not fixed ahead of Pi: %+v", e)
	}

	// The full history regenerates the note without the divergence.
	dev.write("docs/parity/DIVERGENCES.md", retired)
	if err := runWith(dev.root, "0.4.1", false, false, true); err != nil {
		t.Fatal(err)
	}
	full := noteOf(t, dev, note)
	if full.Class == ClassAheadOfPi || full.Divergence != "" || full.PiIssue != "" || full.RemoveWhen != "" {
		t.Fatalf("the full history keeps the retired divergence: %+v", full)
	}
	dev.run("checkout", "-q", "--", "docs/parity/DIVERGENCES.md", jsonPath, pagePath)

	pub := squash(t, dev, release)
	pub.write("docs/parity/DIVERGENCES.md", retired)
	pub.commit("Retire D2", "docs/parity/DIVERGENCES.md")
	if err := run(pub.root, "0.4.1", true, false); err == nil {
		t.Fatal("the committed ledger still names the retired D2, so the check must fail")
	}
	if err := run(pub.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	kept := noteOf(t, pub, note)
	if kept.Class != full.Class || kept.Divergence != "" || kept.PiIssue != "" || kept.RemoveWhen != "" || kept.ID != full.ID {
		t.Fatalf("a kept note after the retirement = %+v, want the class %q and ID %s of the full history", kept, full.Class, full.ID)
	}
	if err := run(pub.root, "0.4.1", true, false); err != nil {
		t.Fatalf("the regenerated ledger must pass the check: %v", err)
	}
	once := committedBytes(t, pub)
	if err := run(pub.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	if twice := committedBytes(t, pub); !bytes.Equal(once, twice) {
		t.Fatal("a second regeneration with no new commit changed the ledger")
	}
}

// An Upgrading bullet that opens with "**Breaking (Go API):**" breaks a program that embeds PiG; the draft lists those under their own heading after the other Upgrading notes, which stay plain bullets, in the changelog and in a fragment.
func TestReleaseNotesGroupBreakingGoAPIUpgrades(t *testing.T) {
	r := newFixture(t)
	r.write("CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n## [0.5.0] - 2026-02-01\n\n### Upgrading from 0.4.x\n\n- **Breaking (Go API):** `a`: one moves.\n- Change your call.\n\n## [0.4.1] - 2026-01-01\n\n### Added\n\n- Old thing.\n")
	r.commit("changelog", "CHANGELOG.md")
	r.write("changelog.d/x.md", "### Upgrading\n\n- Go API `c`: an opt-in, not a break.\n- **Breaking (Go API):** `b`: two moves.\n")
	notes, err := releaseNotes(r.root, "0.4.1", "0.5.0")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"## Upgrading from 0.4.x\n\n- Change your call.\n\n### Breaking changes for Go embedders\n\n- **Breaking (Go API):** `a`: one moves.\n\n",
		"## Upgrading\n\n- Go API `c`: an opt-in, not a break.\n\n### Breaking changes for Go embedders\n\n- **Breaking (Go API):** `b`: two moves.\n\n",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the draft lacks %q:\n%s", want, notes)
		}
	}
}

// A release's notes cover the changes since the release before it. Without an explicit since, the draft starts after the newest released section of CHANGELOG.md that is older than the target, so 0.6.0 prints no 0.5.x bullet, and it links the notes of the earlier releases.
func TestReleaseNotesStartAfterThePreviousRelease(t *testing.T) {
	r := newFixture(t)
	r.write("CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n## [0.5.3] - 2026-02-03\n\n### Upgrading\n\n- Change a 0.5.3 call.\n\n### Added\n\n- A 0.5.3 flag.\n\n## [0.5.0] - 2026-02-01\n\n### Upgrading from 0.4.x\n\n- Change a 0.5.0 call.\n\n### Added\n\n- A 0.5.0 flag.\n\n## [0.4.1] - 2026-01-01\n\n### Added\n\n- Old thing.\n")
	r.commit("changelog", "CHANGELOG.md")
	r.write("changelog.d/x.md", "### Added\n\n- A 0.6.0 flag.\n")
	notes, err := releaseNotes(r.root, "", "0.6.0")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"- A 0.6.0 flag.", "since PiG 0.5.3.", "https://github.com/MichaelKinsy/PiG/releases"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the draft lacks %q:\n%s", want, notes)
		}
	}
	for _, bad := range []string{"A 0.5.3 flag", "Change a 0.5.3 call", "A 0.5.0 flag", "Change a 0.5.0 call", "Old thing"} {
		if strings.Contains(notes, bad) {
			t.Errorf("the 0.6.0 draft includes %q of an earlier release:\n%s", bad, notes)
		}
	}
}

func TestPreviousRelease(t *testing.T) {
	text := "## [Unreleased]\n\n## [0.5.3] - x\n\n## [0.5.10] - x\n\n## [0.6.0] - x\n\n## [0.5.0] - x\n"
	for target, want := range map[string]string{"0.6.0": "0.5.10", "0.7.0": "0.6.0", "0.5.3": "0.5.0", "0.5.0": ""} {
		if got := previousRelease(text, target); got != want {
			t.Errorf("previousRelease(%q) = %q, want %q", target, got, want)
		}
	}
}

// movedTestsFixture is a repository whose fix commit adds TestMoved and TestRenamed to a_test.go, and whose later commit moves
// both out of it: TestMoved keeps its name, TestRenamed becomes TestRenamedNow.
func movedTestsFixture(t *testing.T) testRepo {
	t.Helper()
	fixedGitDates(t)
	r := newFixture(t)
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestMoved(t *testing.T) {}\n\nfunc TestRenamed(t *testing.T) {}\n")
	r.commit("Fix a crash in a", "a.go", "a_test.go")
	r.run("rm", "-q", "a_test.go")
	r.write("pkg/b_test.go", "package pkg\n\nfunc TestMoved(t *testing.T) {}\n\nfunc TestRenamedNow(t *testing.T) {}\n")
	r.commit("Move the tests of a", "pkg/b_test.go")
	return r
}

func ledgerTests(t *testing.T, root string) []string {
	t.Helper()
	l, _, err := readCommitted(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l.Entries {
		if strings.Contains(e.Title, "crash in a") {
			return e.Tests
		}
	}
	t.Fatalf("no entry for the crash in a: %+v", l.Entries)
	return nil
}

// A fix commit adds its tests to a file a later commit deletes. A test that moved keeps its name, so the one file that declares it
// now is where the fix's test is; a refresh, which recomputes every entry from the history, keeps it instead of dropping it.
// Before: the entry named no test, because the diff's file no longer declares it.
func TestARefreshFollowsATestThatMovedAndKeptItsName(t *testing.T) {
	r := movedTestsFixture(t)
	if err := runWith(r.root, "0.4.1", false, false, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"pkg/b_test.go::TestMoved"}
	if got := ledgerTests(t, r.root); !slices.Equal(got, want) {
		t.Fatalf("tests = %v, want %v (TestRenamed has no declaration to follow)", got, want)
	}
}

// A renamed test is mapped by a line of moved-tests.txt, and the check fails on a line that says nothing true.
func TestMovedTestsMapARenamedTestAndTheCheckFailsOnAStaleLine(t *testing.T) {
	r := movedTestsFixture(t)
	r.write(movedTestsPath, "# TestRenamed became TestRenamedNow when the tests moved.\na_test.go::TestRenamed pkg/b_test.go::TestRenamedNow\n")
	r.commit("Map the renamed test", movedTestsPath)
	if err := runWith(r.root, "0.4.1", false, false, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"pkg/b_test.go::TestMoved", "pkg/b_test.go::TestRenamedNow"}
	if got := ledgerTests(t, r.root); !slices.Equal(got, want) {
		t.Fatalf("tests = %v, want %v", got, want)
	}
	r.commit("Add the ledger", jsonPath, pagePath)
	if err := run(r.root, "0.4.1", true, true); err != nil {
		t.Fatalf("a refreshed ledger with a true line must verify strictly: %v", err)
	}

	for _, c := range []struct{ name, line, want string }{
		{"new test missing", "a_test.go::TestRenamed pkg/b_test.go::TestRenamedGone\n", "TestRenamedGone, which does not exist"},
		{"old test still declared", "pkg/b_test.go::TestMoved pkg/b_test.go::TestRenamedNow\n", "still exists"},
		{"mapped twice", "a_test.go::TestRenamed pkg/b_test.go::TestRenamedNow\na_test.go::TestRenamed pkg/b_test.go::TestMoved\n", "is mapped twice"},
		{"malformed", "a_test.go::TestRenamed\n", "must be"},
	} {
		r.write(movedTestsPath, c.line)
		err := run(r.root, "0.4.1", true, false)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: check = %v, want a problem containing %q", c.name, err, c.want)
		}
	}
}

// A committed entry that records a test a later commit moved follows moved-tests.txt to the test it became, where it used to be
// dropped: the rows of the lane that moved the tests reach the ledger through the generator, not through a hand edit.
func TestRegenerationFollowsAMovedTestsLineForACommittedEntry(t *testing.T) {
	fixedGitDates(t)
	r := newFixture(t)
	r.write("a.go", "package x\n")
	r.write("a_test.go", "package x\n\nfunc TestMoved(t *testing.T) {}\n\nfunc TestRenamed(t *testing.T) {}\n")
	r.commit("Fix a crash in a", "a.go", "a_test.go")
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	r.commit("Add the ledger", jsonPath, pagePath)
	if got := ledgerTests(t, r.root); !slices.Equal(got, []string{"a_test.go::TestMoved", "a_test.go::TestRenamed"}) {
		t.Fatalf("tests before the move = %v", got)
	}
	r.run("rm", "-q", "a_test.go")
	r.write("pkg/b_test.go", "package pkg\n\nfunc TestMoved(t *testing.T) {}\n\nfunc TestRenamedNow(t *testing.T) {}\n")
	r.write(movedTestsPath, "a_test.go::TestRenamed pkg/b_test.go::TestRenamedNow\n")
	r.commit("Move the tests of a", "pkg/b_test.go", movedTestsPath)
	if err := run(r.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	// TestMoved has no line: make bug-ledger drops it as before (a refresh follows it by its name).
	want := []string{"pkg/b_test.go::TestRenamedNow"}
	if got := ledgerTests(t, r.root); !slices.Equal(got, want) {
		t.Fatalf("tests after make bug-ledger = %v, want %v", got, want)
	}
	if err := run(r.root, "0.4.1", true, false); err != nil {
		t.Fatalf("the regenerated ledger must verify: %v", err)
	}
}

// An entry a squash landing keeps (its fix commits are not in this history, so its tests cannot be recomputed) follows the line too.
func TestASquashLandingFollowsAMovedTestsLine(t *testing.T) {
	dev := newFixture(t)
	release := dev.run("rev-parse", "HEAD")
	dev.write("a.go", "package x\n")
	dev.write("a_test.go", "package x\n\nfunc TestRenamed(t *testing.T) {}\n")
	dev.commit("Fix a crash in a", "a.go", "a_test.go")
	if err := run(dev.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	dev.commit("Add the ledger", jsonPath, pagePath)

	pub := squash(t, dev, release)
	pub.write("a_test.go", "package x\n\nfunc TestRenamedNow(t *testing.T) {}\n")
	pub.write(movedTestsPath, "a_test.go::TestRenamed a_test.go::TestRenamedNow\n")
	if err := run(pub.root, "0.4.1", false, false); err != nil {
		t.Fatal(err)
	}
	if got := ledgerTests(t, pub.root); !slices.Equal(got, []string{"a_test.go::TestRenamedNow"}) {
		t.Fatalf("tests = %v, want the renamed test", got)
	}
}

// Two files that declare the name leave the move ambiguous: the ledger names no test rather than guess one.
func TestATestNameTwoFilesDeclareIsNotGuessedAfterAMove(t *testing.T) {
	r := movedTestsFixture(t)
	r.write("other/c_test.go", "package other\n\nfunc TestMoved(t *testing.T) {}\n")
	r.commit("Add another TestMoved", "other/c_test.go")
	if err := runWith(r.root, "0.4.1", false, false, true); err != nil {
		t.Fatal(err)
	}
	if got := ledgerTests(t, r.root); len(got) != 0 {
		t.Fatalf("tests = %v, want none", got)
	}
}

// A fix that replaces the approach of an earlier fix names it with a "see" trailer, and exempt.txt joins the earlier commit to the
// correction. Before, the two commits had no entry to join and the build failed; the entry now carries the correction's title.
func TestACorrectionAndTheCommitItReplacesShareTheCorrectionsEntry(t *testing.T) {
	fixedGitDates(t)
	r := newFixture(t)
	r.write("b.go", "package x\n")
	first := r.commit("Fix a crash in b by hiding it", "b.go")
	r.write("b.go", "package x\n\n// cause\n")
	second := r.commit("Fix a crash in b at its cause\n\nBug-Ledger: see "+first[:10], "b.go")
	r.write("automation/ci/bugledger/exempt.txt", first[:10]+" see "+second[:10]+"\n")
	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 || !strings.Contains(l.Entries[0].Title, "at its cause") {
		t.Fatalf("entries = %+v, want one titled after the correction", l.Entries)
	}
	var hashes []string
	for _, c := range l.Entries[0].Commits {
		hashes = append(hashes, c.Hash)
	}
	want := []string{first[:10], second[:10]}
	slices.Sort(hashes)
	slices.Sort(want)
	if !slices.Equal(hashes, want) {
		t.Fatalf("commits = %v, want %v", hashes, want)
	}
	// Without the line the correction joins the entry of the commit it names, which keeps that commit's title.
	r.write("automation/ci/bugledger/exempt.txt", "")
	l, err = build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 || !strings.Contains(l.Entries[0].Title, "by hiding it") {
		t.Fatalf("entries = %+v, want one titled after the first commit", l.Entries)
	}
}

// A commit that names a divergence only to mark its call site, and that a "Bug-Ledger: exempt" trailer or an exempt.txt line excuses, is not a fix commit of the divergence's entry.
func TestADivergenceEntryOmitsAnExemptMarkerCommit(t *testing.T) {
	r := newFixture(t)
	r.write("docs/parity/DIVERGENCES.md", divergenceFixture+"\n## D2 Aborted tools\n\nWhat: PiG stops.\n\nPi bug: Pi waits forever.\n\nPi issue: https://example.com/pi/issues/1\n\nRemove when: Pi stops waiting.\n\nSCRUTINIZED:approved\n")
	r.write("loop.go", "package x\n")
	fix := r.commit("Record D2 and stop on abort", "docs/parity/DIVERGENCES.md", "loop.go")
	r.write("loop.go", "package x\n\n// pig divergence (D2): stops on abort.\n")
	trailer := r.commit("loop: mark D2\n\nBug-Ledger: exempt Follow-up to unreleased work: comment-only marker", "loop.go")
	r.write("loop.go", "package x\n\n// pig divergence (D2): stops on abort.\n// D2 again.\n")
	listed := r.commit("loop: mark D2 again", "loop.go")
	r.write("loop.go", "package x\n\n// pig divergence (D2): stops on abort.\n// D2 again.\n// and again, D2.\n")
	plain := r.commit("loop: mark D2 a third time", "loop.go")
	r.write("automation/ci/bugledger/exempt.txt", listed[:10]+" Follow-up to unreleased work: comment-only marker\n")

	l, err := build(r.root, "0.4.1")
	if err != nil {
		t.Fatal(err)
	}
	var hashes []string
	for _, e := range l.Entries {
		if e.Divergence == "D2" {
			for _, c := range e.Commits {
				hashes = append(hashes, c.Hash)
			}
		}
	}
	slices.Sort(hashes)
	want := []string{fix[:10], plain[:10]}
	slices.Sort(want)
	if !slices.Equal(hashes, want) {
		t.Errorf("D2 commits = %v, want %v (not the exempt %s and %s)", hashes, want, trailer[:10], listed[:10])
	}
}

// A test a fix commit edits in place is one of the fix's tests unless uncredited-tests.txt says that it does not guard the bug.
func TestAnUncreditedTestIsNotOneOfTheFixCommitsTests(t *testing.T) {
	r := newFixture(t)
	r.write("loop.go", "package x\n")
	r.write("edit_test.go", "package x\n\nfunc TestEdited(t *testing.T) {\n\tone()\n}\n\nfunc TestGuard(t *testing.T) {\n\tone()\n}\n")
	r.commit("add tests", "loop.go", "edit_test.go")
	r.write("loop.go", "package x\n\nvar fixed = 1\n")
	r.write("edit_test.go", "package x\n\nfunc TestEdited(t *testing.T) {\n\tone()\n\ttwo()\n}\n\nfunc TestGuard(t *testing.T) {\n\tone()\n\ttwo()\n}\n")
	fix := r.commit("Fix a loop crash", "loop.go", "edit_test.go")
	tests := func() []string {
		t.Helper()
		l, err := build(r.root, "0.4.1")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range l.Entries {
			if slices.ContainsFunc(e.Commits, func(c Commit) bool { return c.Hash == fix[:10] }) {
				return e.Tests
			}
		}
		t.Fatalf("no entry lists the fix commit %s", fix[:10])
		return nil
	}
	if got, want := tests(), []string{"edit_test.go::TestEdited", "edit_test.go::TestGuard"}; !slices.Equal(got, want) {
		t.Fatalf("tests = %v, want %v", got, want)
	}
	r.write("automation/ci/bugledger/uncredited-tests.txt", "# not guards\n"+fix[:10]+" edit_test.go::TestEdited: edited for a new argument\n")
	if got, want := tests(), []string{"edit_test.go::TestGuard"}; !slices.Equal(got, want) {
		t.Errorf("tests = %v, want %v (the listed test does not guard the fix)", got, want)
	}
	r.write("automation/ci/bugledger/uncredited-tests.txt", fix[:10]+" edit_test.go::TestEdited\n")
	if _, err := build(r.root, "0.4.1"); err == nil || !strings.Contains(err.Error(), "uncredited-tests.txt") {
		t.Errorf("a line without a reason: err = %v, want the line refused", err)
	}
}

// The prefetched commit cache must hold a whole body: a body containing \x01 split the old record framing, and the cache accepted the five-field prefix, truncating what commit() returns.
func TestAPrefetchedCommitKeepsAControlByteInTheBody(t *testing.T) {
	dev := newFixture(t)
	dev.write("b.go", "package x\n")
	hash := dev.commit("Explain the fix\n\nfirst part\x01second part", "b.go")
	cachedRepo := repo{root: dev.root}
	if err := cachedRepo.prefetchCommits(); err != nil {
		t.Fatal(err)
	}
	cached, ok := cachedRepo.lookupCommit(hash)
	if !ok {
		t.Fatal("the commit is not in the prefetched cache")
	}
	direct, err := repo{root: dev.root}.commit(hash)
	if err != nil {
		t.Fatal(err)
	}
	if cached.Body != direct.Body {
		t.Fatalf("cached body = %q, git returns %q", cached.Body, direct.Body)
	}
	if !strings.Contains(cached.Body, "second part") {
		t.Fatalf("cached body = %q, want the whole body", cached.Body)
	}
}

// A baseline read that fails for a reason other than the path being absent must not become the baseline's answer: the next lookup reads again, as every lookup did before the cache existed.
func TestABaselineReadFailureIsRetried(t *testing.T) {
	dev := newFixture(t)
	release := dev.run("rev-parse", "HEAD")
	b := &builder{r: repo{root: dev.root}, base: "no-such-revision"}
	added, err := b.addedSinceBase("docs/parity/DIVERGENCES.md", "D1")
	if err != nil || !added {
		t.Fatalf("added with an unreadable baseline = %v, %v; want true, nil", added, err)
	}
	b.base = release
	added, err = b.addedSinceBase("docs/parity/DIVERGENCES.md", "D1")
	if err != nil {
		t.Fatal(err)
	}
	if added {
		t.Fatal("D1 is held by the baseline release; a failed earlier read must not make it look added")
	}
}

// Two git invocations of one subcommand share one aggregate row, so retained keys stay bounded by the subcommands the gate runs.
func TestTraceGitAggregatesBySubcommand(t *testing.T) {
	trace.mu.Lock()
	oldOn, oldOut, oldGit := trace.on, trace.out, trace.git
	trace.on = true
	trace.out = &bytes.Buffer{}
	trace.git = map[string]*traceStat{}
	trace.mu.Unlock()
	defer func() {
		trace.mu.Lock()
		trace.on, trace.out, trace.git = oldOn, oldOut, oldGit
		trace.mu.Unlock()
	}()
	traceGit("git", []string{"show", strings.Repeat("a", 40)}, time.Millisecond)
	traceGit("git", []string{"show", strings.Repeat("b", 40)}, time.Millisecond)
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if len(trace.git) != 1 {
		t.Fatalf("aggregate keys = %d, want one row per subcommand", len(trace.git))
	}
	if s := trace.git["git show"]; s == nil || s.n != 2 {
		t.Fatalf("git show row = %+v, want n=2", trace.git["git show"])
	}
}
