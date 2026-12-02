// SPDX-License-Identifier: MIT

package piglet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension/installresolver"
	sourceref "github.com/MichaelKinsy/PiG/coding/source"
	"github.com/MichaelKinsy/PiG/internal/atomicfile"
)

const (
	// PigletLockVersion is the schema version of piglet.lock.json.
	PigletLockVersion = 1
	// DefaultLockMinReleaseAgeMinutes is the default cooldown (24 hours) applied
	// when `pig piglet lock` resolves npm sources.
	DefaultLockMinReleaseAgeMinutes int64 = 1440
)

// PigletLockFile records the exact resolved remote inputs (parents and
// packages) for a Piglet manifest so builds and validations are repeatable and
// verified against content hashes.
type PigletLockFile struct {
	Version  int    `json:"version"`
	Piglet   string `json:"piglet"`
	LockedAt string `json:"lockedAt,omitempty"`
	Cooldown string `json:"cooldown,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lockfile schema with no Pi counterpart (Pi has no Piglets)
	Parents map[string]LockedInput `json:"parents,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lockfile schema with no Pi counterpart (Pi has no Piglets)
	Packages   map[string]LockedInput `json:"packages,omitempty"`
	Capability *CapabilitySnapshot    `json:"capabilities,omitempty"`
}

// LockedInput pins one remote source (npm or Git) to its resolved version or
// commit, optional npm SRI integrity, and content-addressed tree digest.
type LockedInput struct {
	Source          string `json:"source"`
	Kind            string `json:"kind"` // "npm" or "git"
	ResolvedVersion string `json:"resolvedVersion,omitempty"`
	Integrity       string `json:"integrity,omitempty"`
	Commit          string `json:"commit,omitempty"`
	Digest          string `json:"digest"`
	PigletDigest    string `json:"pigletDigest,omitempty"`
}

// CapabilitySnapshot captures the resolved effective Piglet's surface so a
// lock refresh can print a concise, reviewable diff of what changed.
type CapabilitySnapshot struct {
	//portlint:allow emptydrop PiG-only Piglet lockfile schema with no Pi counterpart (Pi has no Piglets)
	Packages []string `json:"packages,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lockfile schema with no Pi counterpart (Pi has no Piglets)
	Extensions []string `json:"extensions,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lockfile schema with no Pi counterpart (Pi has no Piglets)
	Skills []string `json:"skills,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lockfile schema with no Pi counterpart (Pi has no Piglets)
	Themes        []string `json:"themes,omitempty"`
	ToolsExplicit bool     `json:"toolsExplicit,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lockfile schema with no Pi counterpart (Pi has no Piglets)
	Tools    []string `json:"tools,omitempty"`
	Frontend string   `json:"frontend,omitempty"`
}

// LockPathFor returns the sibling lock file path for a Piglet manifest file.
// For `foo/piglet.yaml` this is `foo/piglet.lock.json`; for `<name>.yaml` it is
// `<name>.lock.json`.
func LockPathFor(pigletPath string) string {
	dir := filepath.Dir(pigletPath)
	base := filepath.Base(pigletPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		stem = "piglet"
	}
	return filepath.Join(dir, stem+".lock.json")
}

// ReadLockFile parses and strictly validates a Piglet lock file at path.
func ReadLockFile(path string) (*PigletLockFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseLockFile(data)
}

// ParseLockFile parses and validates lock file JSON bytes.
func ParseLockFile(data []byte) (*PigletLockFile, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var lf PigletLockFile
	if err := dec.Decode(&lf); err != nil {
		return nil, fmt.Errorf("parse piglet lock file: %w", err)
	}
	if err := lf.Validate(); err != nil {
		return nil, err
	}
	return &lf, nil
}

// Validate checks every field of the lock file.
func (l *PigletLockFile) Validate() error {
	if l == nil {
		return fmt.Errorf("piglet lock file is nil")
	}
	if l.Version != PigletLockVersion {
		return fmt.Errorf("unsupported piglet lock version %d (expected %d)", l.Version, PigletLockVersion)
	}
	if !pigletNamePattern.MatchString(l.Piglet) {
		return fmt.Errorf("invalid piglet name %q in lock file", l.Piglet)
	}
	for key, entry := range l.Parents {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("piglet lock parents contains empty key")
		}
		if err := entry.validate(true); err != nil {
			return fmt.Errorf("piglet lock parent %q: %w", key, err)
		}
	}
	for key, entry := range l.Packages {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("piglet lock packages contains empty key")
		}
		if err := entry.validate(false); err != nil {
			return fmt.Errorf("piglet lock package %q: %w", key, err)
		}
	}
	return nil
}

func (e LockedInput) validate(isParent bool) error {
	ref, err := sourceref.Parse(e.Source, sourceref.Options{Bare: sourceref.BareReject})
	if err != nil {
		return fmt.Errorf("invalid source %q: %w", e.Source, err)
	}
	if err := validateRemotePigletOriginSource(ref); err != nil {
		return err
	}
	switch e.Kind {
	case "npm":
		if ref.Kind != sourceref.KindNPM {
			return fmt.Errorf("kind %q does not match source %q", e.Kind, e.Source)
		}
		if strings.TrimSpace(e.ResolvedVersion) == "" {
			return fmt.Errorf("npm lock entry requires resolvedVersion")
		}
		if e.Commit != "" {
			return fmt.Errorf("npm lock entry cannot set commit")
		}
	case "git":
		if ref.Kind != sourceref.KindGit {
			return fmt.Errorf("kind %q does not match source %q", e.Kind, e.Source)
		}
		if !validGitCommit(e.Commit) {
			return fmt.Errorf("git lock entry requires a full lowercase hex commit SHA")
		}
		if e.Integrity != "" {
			return fmt.Errorf("git lock entry cannot set integrity")
		}
	default:
		return fmt.Errorf("unsupported locked source kind %q (must be npm or git)", e.Kind)
	}
	if !validSHA256Digest(e.Digest) {
		return fmt.Errorf("digest must be sha256:<64 lowercase hex characters>")
	}
	if isParent && e.PigletDigest != "" && !validSHA256Digest(e.PigletDigest) {
		return fmt.Errorf("pigletDigest must be sha256:<64 lowercase hex characters>")
	}
	return nil
}

// WriteLockFile atomically writes a deterministic JSON lock file to path.
func WriteLockFile(path string, lf *PigletLockFile) error {
	if err := lf.Validate(); err != nil {
		return err
	}
	//portlint:allow jsonescape PiG-only piglet.lock.json written and read by Go encoding/json (Pi has no Piglets)
	data, err := json.MarshalIndent(lf, "", "  ")
	if err != nil {
		return fmt.Errorf("encode piglet lock file: %w", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create lock directory: %w", err)
	}
	if err := atomicfile.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write lock file: %w", err)
	}
	return nil
}

// PinnedSource returns the exact npm version or Git commit source string that
// should be passed to the materializer when hydrating a missing cache entry
// from a lock entry.
func (e LockedInput) PinnedSource() (string, error) {
	ref, err := sourceref.Parse(e.Source, sourceref.Options{Bare: sourceref.BareReject})
	if err != nil {
		return "", err
	}
	switch e.Kind {
	case "npm":
		pinned := "npm:" + ref.NPMName + "@" + e.ResolvedVersion
		if ref.NPMRegistry != "" {
			pinned += "?registry=" + ref.NPMRegistry
		}
		return pinned, nil
	case "git":
		pinned := "git:" + ref.GitRepo + "@" + e.Commit
		if ref.GitSubdir != "" {
			pinned += "#subdirectory=" + ref.GitSubdir
		}
		return pinned, nil
	default:
		return "", fmt.Errorf("unsupported locked source kind %q", e.Kind)
	}
}

// LockOptions configures `LockPiglet`.
type LockOptions struct {
	Workspace           string
	AllowInstallScripts bool
	MinReleaseAge       int64 // minutes; 0 disables cooldown
	Cache               *SourceCache
	Now                 func() time.Time
}

// LockResult reports the written lock file and what changed compared to any
// prior lock file.
type LockResult struct {
	LockPath string
	Lock     *PigletLockFile
	Previous *PigletLockFile
	Diff     LockDiff
}

// LockDiff summarizes changes between a previous lock file and a new one.
type LockDiff struct {
	//portlint:allow emptydrop PiG-only Piglet lock diff schema with no Pi counterpart (Pi has no Piglets)
	PackagesAdded []string `json:"packagesAdded,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lock diff schema with no Pi counterpart (Pi has no Piglets)
	PackagesRemoved []string `json:"packagesRemoved,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lock diff schema with no Pi counterpart (Pi has no Piglets)
	PackagesChanged []LockedInputDiff `json:"packagesChanged,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lock diff schema with no Pi counterpart (Pi has no Piglets)
	ParentsAdded []string `json:"parentsAdded,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lock diff schema with no Pi counterpart (Pi has no Piglets)
	ParentsRemoved []string `json:"parentsRemoved,omitempty"`
	//portlint:allow emptydrop PiG-only Piglet lock diff schema with no Pi counterpart (Pi has no Piglets)
	ParentsChanged []LockedInputDiff `json:"parentsChanged,omitempty"`
	Capabilities   *CapabilityDiff   `json:"capabilities,omitempty"`
}

// LockedInputDiff describes one changed locked input.
type LockedInputDiff struct {
	Key        string `json:"key"`
	OldVersion string `json:"oldVersion,omitempty"`
	NewVersion string `json:"newVersion,omitempty"`
	OldDigest  string `json:"oldDigest"`
	NewDigest  string `json:"newDigest"`
}

// CapabilityDiff describes surface changes in extensions, skills, themes, tools, or frontend.
type CapabilityDiff struct {
	Extensions SetChange `json:"extensions"`
	Skills     SetChange `json:"skills"`
	Themes     SetChange `json:"themes"`
	Tools      SetChange `json:"tools"`
	Frontend   string    `json:"frontend,omitempty"`
}

// Empty reports whether nothing changed between locks.
func (d LockDiff) Empty() bool {
	capEmpty := d.Capabilities == nil || (d.Capabilities.Extensions.empty() && d.Capabilities.Skills.empty() && d.Capabilities.Themes.empty() && d.Capabilities.Tools.empty() && d.Capabilities.Frontend == "")
	return len(d.PackagesAdded) == 0 && len(d.PackagesRemoved) == 0 && len(d.PackagesChanged) == 0 &&
		len(d.ParentsAdded) == 0 && len(d.ParentsRemoved) == 0 && len(d.ParentsChanged) == 0 && capEmpty
}

// LockPiglet resolves every remote package (and remote parent, when present)
// of the Piglet at pigletPath, stores each verified tree in the content-addressed
// source cache, computes the capability snapshot, and writes the sibling lock
// file. It returns the diff against any previous lock file.
func LockPiglet(pigletPath string, opts LockOptions) (*LockResult, error) {
	canonical, err := canonicalPigletPath(pigletPath)
	if err != nil {
		return nil, err
	}
	cache := opts.Cache
	if cache == nil {
		cache = DefaultSourceCache()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	lockPath := LockPathFor(canonical)
	var prev *PigletLockFile
	if existing, err := ReadLockFile(lockPath); err == nil {
		prev = existing
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read existing lock file %s: %w", lockPath, err)
	}

	recordedParents := map[string]LockedInput{}
	resolved, err := ResolveEffectiveWithOptions(canonical, ResolveOptions{
		Workspace:           opts.Workspace,
		AllowInstallScripts: opts.AllowInstallScripts,
		MinReleaseAge:       opts.MinReleaseAge,
		SourceCache:         cache,
		recordParents:       recordedParents,
		skipLockRead:        true,
	})
	if err != nil {
		return nil, err
	}
	p := resolved.Piglet

	lf := &PigletLockFile{
		Version:  PigletLockVersion,
		Piglet:   p.Name,
		LockedAt: nowFn().UTC().Format(time.RFC3339),
		Parents:  recordedParents,
		Packages: map[string]LockedInput{},
	}
	if opts.MinReleaseAge > 0 {
		lf.Cooldown = fmt.Sprintf("%dm", opts.MinReleaseAge)
	}

	cwd, scope := p.materializationContext()
	for _, alias := range slices.Sorted(maps.Keys(p.Packages)) {
		rawSource := p.Packages[alias]
		ref, err := sourceref.Parse(rawSource, sourceref.Options{Bare: sourceref.BareReject, AllowContributed: true})
		if err != nil {
			return nil, fmt.Errorf("package %q: %w", alias, err)
		}
		if ref.Kind != sourceref.KindNPM && ref.Kind != sourceref.KindGit {
			continue
		}
		if err := validateRemotePigletOriginSource(ref); err != nil {
			return nil, fmt.Errorf("package %q: %w", alias, err)
		}
		matRoot, err := installresolver.Materialize(cwd, rawSource, scope, installresolver.MaterializeOptions{
			AllowInstallScripts: opts.AllowInstallScripts,
			MinReleaseAge:       opts.MinReleaseAge,
		}, io.Discard, io.Discard)
		if err != nil {
			return nil, fmt.Errorf("lock package %q (%s): %w", alias, rawSource, err)
		}
		resolvedVersion, integrity, commit, err := inspectPigletOrigin(ref, matRoot)
		if err != nil {
			return nil, fmt.Errorf("inspect package %q (%s): %w", alias, rawSource, err)
		}
		_, digest, err := cache.Store(matRoot, "")
		if err != nil {
			return nil, fmt.Errorf("cache package %q (%s): %w", alias, rawSource, err)
		}
		kind := "npm"
		if ref.Kind == sourceref.KindGit {
			kind = "git"
		}
		lf.Packages[alias] = LockedInput{
			Source:          rawSource,
			Kind:            kind,
			ResolvedVersion: resolvedVersion,
			Integrity:       integrity,
			Commit:          commit,
			Digest:          digest,
		}
	}

	if len(lf.Parents) == 0 {
		lf.Parents = nil
	}
	if len(lf.Packages) == 0 {
		lf.Packages = nil
	}
	lf.Capability = snapshotCapabilities(p)

	if err := WriteLockFile(lockPath, lf); err != nil {
		return nil, err
	}
	return &LockResult{
		LockPath: lockPath,
		Lock:     lf,
		Previous: prev,
		Diff:     diffLockFiles(prev, lf),
	}, nil
}

func snapshotCapabilities(p *Piglet) *CapabilitySnapshot {
	if p == nil {
		return nil
	}
	snap := &CapabilitySnapshot{}
	if len(p.Packages) > 0 {
		snap.Packages = slices.Sorted(maps.Keys(p.Packages))
	}
	for _, ext := range p.Extensions {
		snap.Extensions = append(snap.Extensions, ext.Name)
	}
	slices.Sort(snap.Extensions)
	for _, sk := range p.Skills {
		snap.Skills = append(snap.Skills, sk.Name)
	}
	slices.Sort(snap.Skills)
	for _, th := range p.Themes {
		snap.Themes = append(snap.Themes, th.Name)
	}
	slices.Sort(snap.Themes)
	if p.BuiltinTools != nil {
		snap.ToolsExplicit = true
		snap.Tools = slices.Clone(*p.BuiltinTools)
		slices.Sort(snap.Tools)
	}
	if p.HasFrontend() {
		snap.Frontend = p.Slots.Frontend.Member
	}
	return snap
}

func diffLockFiles(prev, next *PigletLockFile) LockDiff {
	var diff LockDiff
	var prevPkgs, prevParents map[string]LockedInput
	var prevCap *CapabilitySnapshot
	if prev != nil {
		prevPkgs = prev.Packages
		prevParents = prev.Parents
		prevCap = prev.Capability
	}
	diff.PackagesAdded, diff.PackagesRemoved, diff.PackagesChanged = diffLockedMaps(prevPkgs, next.Packages)
	diff.ParentsAdded, diff.ParentsRemoved, diff.ParentsChanged = diffLockedMaps(prevParents, next.Parents)
	if prevCap != nil && next.Capability != nil {
		cd := &CapabilityDiff{
			Extensions: diffStringSlice(prevCap.Extensions, next.Capability.Extensions),
			Skills:     diffStringSlice(prevCap.Skills, next.Capability.Skills),
			Themes:     diffStringSlice(prevCap.Themes, next.Capability.Themes),
			Tools:      diffStringSlice(prevCap.Tools, next.Capability.Tools),
		}
		if prevCap.ToolsExplicit != next.Capability.ToolsExplicit {
			if next.Capability.ToolsExplicit {
				cd.Tools.Changed = append(cd.Tools.Changed, "allowlist:explicit")
			} else {
				cd.Tools.Changed = append(cd.Tools.Changed, "allowlist:unrestricted")
			}
		}
		if prevCap.Frontend != next.Capability.Frontend {
			cd.Frontend = fmt.Sprintf("%s -> %s", emptyNone(prevCap.Frontend), emptyNone(next.Capability.Frontend))
		}
		if !cd.Extensions.empty() || !cd.Skills.empty() || !cd.Themes.empty() || !cd.Tools.empty() || cd.Frontend != "" {
			diff.Capabilities = cd
		}
	}
	return diff
}

func emptyNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func diffLockedMaps(prev, next map[string]LockedInput) (added, removed []string, changed []LockedInputDiff) {
	for _, k := range slices.Sorted(maps.Keys(next)) {
		n := next[k]
		p, ok := prev[k]
		if !ok {
			added = append(added, k)
			continue
		}
		if p.Digest != n.Digest || p.ResolvedVersion != n.ResolvedVersion || p.Commit != n.Commit {
			oldVer := p.ResolvedVersion
			if p.Kind == "git" {
				oldVer = p.Commit
			}
			newVer := n.ResolvedVersion
			if n.Kind == "git" {
				newVer = n.Commit
			}
			changed = append(changed, LockedInputDiff{
				Key:        k,
				OldVersion: oldVer,
				NewVersion: newVer,
				OldDigest:  p.Digest,
				NewDigest:  n.Digest,
			})
		}
	}
	for _, k := range slices.Sorted(maps.Keys(prev)) {
		if _, ok := next[k]; !ok {
			removed = append(removed, k)
		}
	}
	return added, removed, changed
}

func diffStringSlice(prev, next []string) SetChange {
	prevSet := make(map[string]struct{}, len(prev))
	for _, v := range prev {
		prevSet[v] = struct{}{}
	}
	nextSet := make(map[string]struct{}, len(next))
	for _, v := range next {
		nextSet[v] = struct{}{}
	}
	var out SetChange
	for _, v := range next {
		if _, ok := prevSet[v]; !ok {
			out.Added = append(out.Added, v)
		}
	}
	for _, v := range prev {
		if _, ok := nextSet[v]; !ok {
			out.Removed = append(out.Removed, v)
		}
	}
	slices.Sort(out.Added)
	slices.Sort(out.Removed)
	return out
}

// resolveLockedSource returns the verified cached directory for entry. If the
// digest is already present in cache, it verifies the tree hash without network
// access. On a cache miss it refuses when offline, or fetches the exact pinned
// version/commit and stores it in cache only if its tree hashes to entry.Digest.
func resolveLockedSource(cwd, scope string, entry LockedInput, allowInstallScripts bool, cache *SourceCache, offline bool) (string, error) {
	if err := entry.validate(false); err != nil {
		return "", err
	}
	if cache == nil {
		cache = DefaultSourceCache()
	}
	if dir, ok, err := cache.Lookup(entry.Digest); err != nil {
		return "", err
	} else if ok {
		return dir, nil
	}
	if offline {
		return "", fmt.Errorf("locked source %q (%s) is not in the verified cache and offline mode is enabled", entry.Source, entry.Digest)
	}
	pinned, err := entry.PinnedSource()
	if err != nil {
		return "", err
	}
	matRoot, err := installresolver.Materialize(cwd, pinned, scope, installresolver.MaterializeOptions{
		AllowInstallScripts: allowInstallScripts,
	}, io.Discard, io.Discard)
	if err != nil {
		return "", fmt.Errorf("fetch locked source %q (%s): %w", entry.Source, pinned, err)
	}
	cached, _, err := cache.Store(matRoot, entry.Digest)
	if err != nil {
		return "", fmt.Errorf("verify locked source %q (%s): %w", entry.Source, pinned, err)
	}
	return cached, nil
}
