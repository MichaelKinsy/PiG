// SPDX-License-Identifier: MIT

package piglet

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension/installresolver"
)

func TestSourceCacheStoreLookupAndTamperDetection(t *testing.T) {
	cache := NewSourceCache(t.TempDir())
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "package.json"), []byte(`{"name":"demo","version":"1.2.3"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "extensions", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "extensions", "demo", "index.ts"), []byte("export default () => {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// .git and node_modules must not affect the content hash.
	if err := os.MkdirAll(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dir, digest, err := cache.Store(src, "")
	if err != nil {
		t.Fatalf("Store failed: %v", err)
	}
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		t.Fatalf("unexpected digest %q", digest)
	}
	got, ok, err := cache.Lookup(digest)
	if err != nil || !ok || got != dir {
		t.Fatalf("Lookup(%s) = (%q, %v, %v), want (%q, true, nil)", digest, got, ok, err, dir)
	}
	// Expected-digest mismatch must fail closed.
	wrongDigest := "sha256:" + strings.Repeat("0", 64)
	if _, _, err := cache.Store(src, wrongDigest); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("Store with wrong expected digest = %v, want digest mismatch", err)
	}

	// Tampering with a cached file must be caught on the next Lookup.
	if err := os.WriteFile(filepath.Join(dir, "extensions", "demo", "index.ts"), []byte("export default () => { /* tampered */ }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := cache.Lookup(digest); err == nil || ok || !strings.Contains(err.Error(), "failed verification") {
		t.Fatalf("Lookup after tamper = (ok=%v, err=%v), want verification error", ok, err)
	}
}

func TestLockPigletOfflineCacheReuseTamperAndDiff(t *testing.T) {
	work := t.TempDir()
	cache := NewSourceCache(t.TempDir())

	// Create two fake npm package trees (v1.0.0 and v1.1.0) on disk.
	v1Dir := makeFakeNPMPackage(t, work, "pkg-v1", "1.0.0", "ext-one", "v1 body")
	v2Dir := makeFakeNPMPackage(t, work, "pkg-v2", "1.1.0", "ext-one", "v2 body")

	currentDir := v1Dir
	var calls []string
	var lastMinAge int64
	installresolver.SetMaterializer(func(cwd, source, scope string, opts installresolver.MaterializeOptions, stdout, stderr io.Writer) (string, error) {
		calls = append(calls, source)
		lastMinAge = opts.MinReleaseAge
		if strings.Contains(source, "@1.0.0") {
			return v1Dir, nil
		}
		if strings.Contains(source, "@1.1.0") {
			return v2Dir, nil
		}
		return currentDir, nil
	})
	t.Cleanup(func() { installresolver.SetMaterializer(nil) })

	pigletDir := filepath.Join(work, "my-piglet")
	if err := os.MkdirAll(pigletDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pigletPath := filepath.Join(pigletDir, "piglet.yaml")
	manifest := `name: my-piglet
packages:
  demo: npm:@example/demo@^1.0.0
extensions:
  - name: ext-one
    origins: [package:demo]
`
	if err := os.WriteFile(pigletPath, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Locked resolution fails before piglet.lock.json exists.
	if _, err := ResolveEffectiveWithOptions(pigletPath, ResolveOptions{Locked: true, SourceCache: cache}); err == nil || !strings.Contains(err.Error(), "piglet.lock.json") {
		t.Fatalf("ResolveEffective(Locked=true) without lockfile = %v, want lockfile error", err)
	}

	// 2. Lock with cooldown=1440m resolves v1.0.0, caches it, and writes piglet.lock.json.
	fixedNow := func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }
	res1, err := LockPiglet(pigletPath, LockOptions{
		Workspace:     work,
		MinReleaseAge: DefaultLockMinReleaseAgeMinutes,
		Cache:         cache,
		Now:           fixedNow,
	})
	if err != nil {
		t.Fatalf("LockPiglet v1 failed: %v", err)
	}
	if lastMinAge != DefaultLockMinReleaseAgeMinutes {
		t.Fatalf("MinReleaseAge passed to materializer = %d, want %d", lastMinAge, DefaultLockMinReleaseAgeMinutes)
	}
	entry1, ok := res1.Lock.Packages["demo"]
	if !ok || entry1.Kind != "npm" || entry1.ResolvedVersion != "1.0.0" || !strings.HasPrefix(entry1.Digest, "sha256:") {
		t.Fatalf("unexpected lock entry: %+v", entry1)
	}

	// 3. Offline locked resolution uses the verified cache without calling the materializer.
	calls = nil
	eff, err := ResolveEffectiveWithOptions(pigletPath, ResolveOptions{
		Workspace:   work,
		Locked:      true,
		Offline:     true,
		SourceCache: cache,
	})
	if err != nil {
		t.Fatalf("ResolveEffective(Locked, Offline) failed: %v", err)
	}
	pkgs, err := ResolvePackages(eff.Piglet)
	if err != nil {
		t.Fatalf("ResolvePackages(Locked, Offline) failed: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("offline locked resolution invoked materializer %v, want 0 calls", calls)
	}
	if len(pkgs) != 1 || !strings.HasPrefix(pkgs[0].Root, cache.Root()) {
		t.Fatalf("resolved package root = %+v, want path inside verified cache %s", pkgs, cache.Root())
	}

	// 4. Cold cache + Offline must fail closed; cold cache + online hydrates by exact pinned version and verifies digest.
	coldCache := NewSourceCache(t.TempDir())
	effColdOff, err := ResolveEffectiveWithOptions(pigletPath, ResolveOptions{
		Workspace:   work,
		Locked:      true,
		Offline:     true,
		SourceCache: coldCache,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResolvePackages(effColdOff.Piglet); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("cold offline ResolvePackages = %v, want offline error", err)
	}
	effColdOn, err := ResolveEffectiveWithOptions(pigletPath, ResolveOptions{
		Workspace:   work,
		Locked:      true,
		Offline:     false,
		SourceCache: coldCache,
	})
	if err != nil {
		t.Fatal(err)
	}
	calls = nil
	if _, err := ResolvePackages(effColdOn.Piglet); err != nil {
		t.Fatalf("cold online ResolvePackages failed: %v", err)
	}
	if len(calls) != 1 || calls[0] != "npm:@example/demo@1.0.0" {
		t.Fatalf("cold hydration calls = %v, want [npm:@example/demo@1.0.0]", calls)
	}

	// 5. Refreshing the lock to v1.1.0 produces a non-empty diff recording the version and digest change.
	currentDir = v2Dir
	res2, err := LockPiglet(pigletPath, LockOptions{
		Workspace:     work,
		MinReleaseAge: 0,
		Cache:         cache,
		Now:           fixedNow,
	})
	if err != nil {
		t.Fatalf("LockPiglet v2 failed: %v", err)
	}
	if len(res2.Diff.PackagesChanged) != 1 {
		t.Fatalf("expected 1 changed package in diff, got %+v", res2.Diff)
	}
	chg := res2.Diff.PackagesChanged[0]
	if chg.Key != "demo" || chg.OldVersion != "1.0.0" || chg.NewVersion != "1.1.0" || chg.OldDigest == chg.NewDigest {
		t.Fatalf("unexpected package diff: %+v", chg)
	}

	// 6. Manifest source change without re-locking fails closed when resolving.
	manifestV2Range := strings.Replace(manifest, "@^1.0.0", "@^2.0.0", 1)
	if err := os.WriteFile(pigletPath, []byte(manifestV2Range), 0o644); err != nil {
		t.Fatal(err)
	}
	effMismatch, err := ResolveEffectiveWithOptions(pigletPath, ResolveOptions{
		Workspace:   work,
		Locked:      true,
		SourceCache: cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResolvePackages(effMismatch.Piglet); err == nil || !strings.Contains(err.Error(), "manifest has") {
		t.Fatalf("ResolvePackages with mismatched manifest source = %v, want mismatch error", err)
	}
}

func TestCmdLockAndValidateLockedCLI(t *testing.T) {
	t.Setenv("PIG_HOME", t.TempDir())
	work := t.TempDir()
	pkgDir := makeFakeNPMPackage(t, work, "cli-pkg", "2.0.0", "ext-cli", "cli body")

	installresolver.SetMaterializer(func(cwd, source, scope string, opts installresolver.MaterializeOptions, stdout, stderr io.Writer) (string, error) {
		return pkgDir, nil
	})
	t.Cleanup(func() { installresolver.SetMaterializer(nil) })

	pigletPath := filepath.Join(work, "piglet.yaml")
	if err := os.WriteFile(pigletPath, []byte(`name: cli-lock-test
packages:
  p: npm:@example/cli@^2.0.0
extensions:
  - name: ext-cli
    origins: [package:p]
`), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := RunCommand([]string{"piglet", "lock", pigletPath, "--cooldown=2d", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("pig piglet lock failed (code=%d): stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var out pigletLockJSONOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse lock JSON: %v\n%s", err, stdout.String())
	}
	if out.Lock.Cooldown != "2880m" || out.Lock.Packages["p"].ResolvedVersion != "2.0.0" {
		t.Fatalf("unexpected lock JSON: %+v", out.Lock)
	}

	stdout.Reset()
	stderr.Reset()
	code = RunCommand([]string{"piglet", "validate", pigletPath, "--locked", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("pig piglet validate --locked failed (code=%d): stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
}

func TestParseCooldownMinutes(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"0", 0, false},
		{"24h", 1440, false},
		{"1d", 1440, false},
		{"3d", 4320, false},
		{"30m", 30, false},
		{"30s", 1, false},
		{"-1h", 0, true},
		{"bogus", 0, true},
	}
	for _, tc := range cases {
		got, err := parseCooldownMinutes(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseCooldownMinutes(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if err == nil && got != tc.want {
			t.Errorf("parseCooldownMinutes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func makeFakeNPMPackage(t *testing.T, work, name, version, extName, body string) string {
	t.Helper()
	dir := filepath.Join(work, name)
	extDir := filepath.Join(dir, "extensions", extName)
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkgJSON := `{"name":"@example/` + name + `","version":"` + version + `","pi":{"extensions":["./extensions/` + extName + `"]}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "index.ts"), []byte("// "+body+"\nexport default () => {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRemoteParentExtendsLockOfflineAndCapabilityDiff(t *testing.T) {
	work := t.TempDir()
	cache := NewSourceCache(t.TempDir())

	// Parent v0.1.0 provides ext-base; parent v0.2.0 adds ext-extra.
	parentV1 := makeFakeRemoteParentPiglet(t, work, "parent-v1", "0.1.0", `name: parent-base
release:
  version: 0.1.0
packages:
  basepkg: local:./packages/basepkg
extensions:
  - name: ext-base
    origins: [package:basepkg]
`, []string{"ext-base"})
	parentV2 := makeFakeRemoteParentPiglet(t, work, "parent-v2", "0.2.0", `name: parent-base
release:
  version: 0.2.0
packages:
  basepkg: local:./packages/basepkg
extensions:
  - name: ext-base
    origins: [package:basepkg]
  - name: ext-extra
    origins: [package:basepkg]
`, []string{"ext-base", "ext-extra"})
	nestedParent := makeFakeRemoteParentPiglet(t, work, "parent-nested", "0.1.0", `name: parent-nested
release:
  version: 0.1.0
extends:
  source: local:./other.yaml
`, nil)

	currentParent := parentV1
	var calls []string
	installresolver.SetMaterializer(func(cwd, source, scope string, opts installresolver.MaterializeOptions, stdout, stderr io.Writer) (string, error) {
		if filepath.IsAbs(source) {
			return source, nil
		}
		calls = append(calls, source)
		switch {
		case strings.Contains(source, "nested"):
			return nestedParent, nil
		case strings.Contains(source, "@0.1.0"):
			return parentV1, nil
		case strings.Contains(source, "@0.2.0"):
			return parentV2, nil
		default:
			return currentParent, nil
		}
	})
	t.Cleanup(func() { installresolver.SetMaterializer(nil) })

	childDir := filepath.Join(work, "child")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatal(err)
	}
	childPath := filepath.Join(childDir, "piglet.yaml")
	if err := os.WriteFile(childPath, []byte(`name: child-piglet
extends:
  source: npm:@example/parent-base@^0.1.0
  version: ">=0.1.0 <1.0.0"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Lock resolves parent v0.1.0 into Parents and caches it.
	res1, err := LockPiglet(childPath, LockOptions{Workspace: work, Cache: cache})
	if err != nil {
		t.Fatalf("LockPiglet remote parent v1 failed: %v", err)
	}
	pEntry, ok := res1.Lock.Parents["npm:@example/parent-base@^0.1.0"]
	if !ok || pEntry.Kind != "npm" || pEntry.ResolvedVersion != "0.1.0" || !validSHA256Digest(pEntry.Digest) || !validSHA256Digest(pEntry.PigletDigest) {
		t.Fatalf("unexpected parent lock entry: %+v", pEntry)
	}

	// 2. Offline locked resolution works from verified cache with zero materializer calls.
	calls = nil
	eff, err := ResolveEffectiveWithOptions(childPath, ResolveOptions{
		Workspace:   work,
		Locked:      true,
		Offline:     true,
		SourceCache: cache,
	})
	if err != nil {
		t.Fatalf("offline locked remote parent resolve failed: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("offline locked resolve called materializer: %v", calls)
	}
	if len(eff.Piglet.Extensions) != 1 || eff.Piglet.Extensions[0].Name != "ext-base" {
		t.Fatalf("resolved extensions = %+v, want [ext-base]", eff.Piglet.Extensions)
	}
	// Inherited local package inside the cached parent must resolve cleanly.
	exts, extErrs := ResolveExtensions(eff.Piglet)
	if len(extErrs) != 0 || len(exts) != 1 {
		t.Fatalf("ResolveExtensions = (%+v, %v), want 1 resolved extension", exts, extErrs)
	}

	// 3. Re-locking after parent updates to 0.2.0 surfaces both the parent version diff and the added extension.
	currentParent = parentV2
	res2, err := LockPiglet(childPath, LockOptions{Workspace: work, Cache: cache})
	if err != nil {
		t.Fatalf("LockPiglet remote parent v2 failed: %v", err)
	}
	if len(res2.Diff.ParentsChanged) != 1 || res2.Diff.ParentsChanged[0].NewVersion != "0.2.0" {
		t.Fatalf("expected parent change to 0.2.0, got %+v", res2.Diff.ParentsChanged)
	}
	if res2.Diff.Capabilities == nil || len(res2.Diff.Capabilities.Extensions.Added) != 1 || res2.Diff.Capabilities.Extensions.Added[0] != "ext-extra" {
		t.Fatalf("expected capability diff to show +ext-extra, got %+v", res2.Diff.Capabilities)
	}

	// 4. A remote parent that itself declares extends must be rejected.
	nestedChild := filepath.Join(work, "nested-child.yaml")
	if err := os.WriteFile(nestedChild, []byte(`name: nested-child
extends:
  source: npm:@example/parent-nested@^0.1.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveEffectiveWithOptions(nestedChild, ResolveOptions{Workspace: work, SourceCache: cache}); err == nil || !strings.Contains(err.Error(), "cannot itself declare extends") {
		t.Fatalf("nested remote parent error = %v, want nested-extends rejection", err)
	}
}

func makeFakeRemoteParentPiglet(t *testing.T, work, dirName, version, pigletYAML string, extNames []string) string {
	t.Helper()
	dir := filepath.Join(work, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkgJSON := `{"name":"@example/` + dirName + `","version":"` + version + `","pig":{"piglet":"./piglet.yaml"}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "piglet.yaml"), []byte(pigletYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if len(extNames) > 0 {
		pkgRoot := filepath.Join(dir, "packages", "basepkg")
		var extPaths []string
		for _, name := range extNames {
			ed := filepath.Join(pkgRoot, "extensions", name)
			if err := os.MkdirAll(ed, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ed, "index.ts"), []byte("export default () => {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			extPaths = append(extPaths, `"./extensions/`+name+`"`)
		}
		bpJSON := `{"name":"basepkg","version":"` + version + `","pi":{"extensions":[` + strings.Join(extPaths, ",") + `]}}`
		if err := os.WriteFile(filepath.Join(pkgRoot, "package.json"), []byte(bpJSON), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
