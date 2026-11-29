package runtimecell

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/version"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/internal/configroot"
	"github.com/MichaelKinsy/PiG/internal/lazyregexp"
	"github.com/MichaelKinsy/PiG/internal/linkerexec"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	extsource "github.com/MichaelKinsy/PiG/coding/extension/source"
	"github.com/MichaelKinsy/PiG/internal/buildprogress"
	"github.com/MichaelKinsy/PiG/internal/pigsdklock"
	"github.com/MichaelKinsy/PiG/internal/toolchain"
)

// GoExtension describes one factory-style Go SDK extension that can be packed
// into a generated subprocess runner. The extension package must expose a
// factory function with signature:
//
//	func Extension() *sdk.Extension
//
// or the Factory name supplied here.
type GoExtension struct {
	Name             string
	Root             string
	ModulePath       string
	Package          string
	Factory          string
	Hash             string
	WorkspaceModules []string
	// Verify, when set, reports an error when the extension's source no longer matches Hash. A caller that derived Hash from the
	// source files sets it, so that a build proves the compiler read the source that was hashed (see cellInputsUnchanged).
	Verify func() error
}

// goPackedBuildFlags are the `go build` flags for a packed cell.
// VCS stamping is disabled so the cell does not depend on metadata in the generated build directory or an extension's repository.
// -s -w drop the symbol table and DWARF, which a cell never needs. Go stack traces come from pclntab, so panics stay legible and only debugger attachment is given up.
// Cells are embedded verbatim in Piglet/Piglet Binaries, so the saving is paid back per fused cell.
// These flags are part of the cell hash below because they change the produced binary. A cached cell built with different flags must not be reused.
var goPackedBuildFlags = []string{"-buildvcs=false", "-trimpath", "-ldflags", "-s -w"}

// hasGoCompilerDiagnostic recognizes diagnostics emitted by the Go compiler for
// source that cannot compile. Module resolution, network, toolchain, and other
// setup failures do not have both the package header and file position.
func hasGoCompilerDiagnostic(output []byte) bool {
	sawPackageHeader := false
	for line := range bytes.SplitSeq(output, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("# ")) {
			sawPackageHeader = true
			continue
		}
		if sawPackageHeader && isGoSourceDiagnostic(line) {
			return true
		}
	}
	return false
}

func isGoSourceDiagnostic(line []byte) bool {
	marker := bytes.LastIndex(line, []byte(".go:"))
	if marker < 0 {
		return false
	}
	rest := line[marker+len(".go:"):]
	consumeNumber := func() bool {
		start := len(rest)
		for len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
			rest = rest[1:]
		}
		return len(rest) < start
	}
	if !consumeNumber() || len(rest) == 0 || rest[0] != ':' {
		return false
	}
	rest = rest[1:]
	if consumeNumber() {
		if len(rest) == 0 || rest[0] != ':' {
			return false
		}
		rest = rest[1:]
	}
	return len(bytes.TrimSpace(rest)) > 0
}

// GoPackedCell describes a generated runner artifact. Packing is an execution
// optimization only: the generated binary is still a subprocess and each
// contained extension uses its own host socket.
type GoPackedCell struct {
	Key           string
	Hash          string
	CacheDir      string
	BinaryPath    string
	Cached        bool
	BuildDuration time.Duration
	Extensions    []GoExtension
	// Generation is this spawn attempt's packed-cell generation number
	// (pig additive, CNC-002), claimed by the caller before any build work so
	// an async crash report for a process this attempt is replacing cannot
	// mistake itself for still current. Zero (the default, for callers that
	// never claim one) makes the host claim the generation at spawn.
	Generation int
}

// BuildGoPackedCell generates and builds a Go runner that hosts multiple
// factory-style Go SDK extensions in one subprocess artifact. The artifact is
// cached by a deterministic cell hash derived from the extension hashes and
// factory/package metadata.
func BuildGoPackedCell(ctx context.Context, cacheRoot, key string, extensions []GoExtension) (*GoPackedCell, error) {
	return buildGoPackedCell(ctx, cacheRoot, key, extensions, "")
}

// BuildGoPackedCellWithSDKRoot builds a packed cell using preferredSDKRoot when
// the extensions do not declare their own valid SDK replacement. Hosts use
// this to keep packed builds on the running process's resolved config root.
func BuildGoPackedCellWithSDKRoot(ctx context.Context, cacheRoot, key string, extensions []GoExtension, preferredSDKRoot string) (*GoPackedCell, error) {
	return buildGoPackedCell(ctx, cacheRoot, key, extensions, preferredSDKRoot)
}

func buildGoPackedCell(ctx context.Context, cacheRoot, key string, extensions []GoExtension, preferredSDKRoot string) (*GoPackedCell, error) {
	if len(extensions) == 0 {
		return nil, fmt.Errorf("packed cell requires at least one extension")
	}
	prebuiltExtensions, err := normalizeGoExtensions(extensions, false)
	if err != nil {
		return nil, err
	}
	if bin, ok := resolvePrebuilt(PrebuiltRequest{
		Language: "go", Key: key, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		Extensions: goPrebuiltExtensions(prebuiltExtensions),
	}); ok {
		return &GoPackedCell{Key: key, Hash: "prebuilt:" + bin, CacheDir: filepath.Dir(bin), BinaryPath: bin, Cached: true, Extensions: prebuiltExtensions}, nil
	}
	normalized, err := normalizeGoExtensions(extensions, true)
	if err != nil {
		return nil, err
	}
	if cell, ok := reuseGoPackedCell(ctx, cacheRoot, key, normalized, preferredSDKRoot); ok {
		return cell, nil
	}
	lockCandidates := []string{preferredSDKRoot, os.Getenv("PIG_SDK_GO_ROOT")}
	for _, extension := range normalized {
		lockCandidates = append(lockCandidates, goSDKPathOverride(extension.Root, currentGoStagedSDK(preferredSDKRoot)))
	}
	lockCandidates = append(lockCandidates, stagedGoSDKRoots()...)
	return pigsdklock.WithBuildCandidates(ctx, lockCandidates, func() (*GoPackedCell, error) {
		sdkRoot, err := findSDKRootWithPreferred(normalized, preferredSDKRoot)
		if err != nil {
			return nil, err
		}
		return pigsdklock.WithBuildForRoot(ctx, sdkRoot, func() (*GoPackedCell, error) {
			hash := goPackedCellHash(cacheRoot, key, normalized, sdkRoot)
			if after, ok := strings.CutPrefix(hash, "error:"); ok {
				return nil, fmt.Errorf("hash Go packed cell: %s", after)
			}
			cellDir := filepath.Join(cacheRoot, "cells", "go", hash)
			start := time.Now()
			artifactName := packedRunnerName(runtime.GOOS, "go")
			entry, err := publishArtifactWithFailureCache(ctx, cellDir, artifactName, hash, "go", func(scratch string) (string, error) {
				names := make([]string, len(normalized))
				for i, ext := range normalized {
					names[i] = ext.Name
				}
				// Build generated source outside the cache root. A user's home can contain
				// an unrelated or malformed .git directory; Go VCS discovery must not bind
				// a generated cell to that parent repository. The finished artifact is
				// still published atomically from the cache-local scratch directory.
				buildDir, err := os.MkdirTemp("", "pig-go-cell-build-*")
				if err != nil {
					return "", fmt.Errorf("create generated Go build directory: %w", err)
				}
				defer func() { _ = os.RemoveAll(buildDir) }()
				if err := writeGoBuildDir(buildDir, normalized, sdkRoot); err != nil {
					return "", err
				}
				out := filepath.Join(scratch, artifactName)
				goToolchain, err := toolchain.ResolveGo()
				if err != nil {
					explained, _ := explainMissingToolchain("go", err)
					return "", explained
				}
				if known, ok := brokenToolchain(goToolchain); ok {
					return "", cacheBuildFailure(known)
				}
				buildprogress.Phase(ctx, "Compiling Go members", strings.Join(names, ", ")+" (module resolution, compile, link)")
				args := append(append([]string{"build"}, goPackedBuildFlags...), "-o", out, ".")
				cmd := linkerexec.CommandContext(ctx, goToolchain.Command, buildprogress.ToolArgs(ctx, "go", args)...)
				cmd.Dir = buildDir
				cmd.Env = toolchain.WorkDirEnv(buildDir, append(goToolchain.Environ(cacheBuildEnvironment(buildDir)), GoBuildCgoEnv(runtime.GOOS, runtime.GOARCH), "GOWORK=off"))
				if combined, err := buildprogress.CombinedOutput(ctx, cmd); err != nil {
					invalidateCommandVersion(cacheRoot, goToolchain.Command, "version")
					if explained, ok := explainMissingToolchain("go", err); ok {
						return "", explained
					}
					generatedMod, _ := os.ReadFile(filepath.Join(buildDir, "go.mod"))
					failure, recordable := GoBuildFailure(cacheRoot, hash, buildDir, goToolchain, err, combined, generatedMod)
					if ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() < 0 || !recordable {
						return "", failure
					}
					return "", cacheBuildFailure(failure)
				}
				if err := cellInputsUnchanged(key, hash, goPackedCellHash(cacheRoot, key, normalized, sdkRoot), goExtensionVerifiers(normalized)); err != nil {
					return "", err
				}
				return out, nil
			})
			if err != nil {
				return nil, err
			}
			var dur time.Duration
			if !entry.Reused {
				dur = time.Since(start)
			}
			return &GoPackedCell{Key: key, Hash: hash, CacheDir: entry.Dir, BinaryPath: entry.ArtifactPath, Cached: entry.Reused, BuildDuration: dur, Extensions: normalized}, nil
		})
	})
}

// reuseGoPackedCell returns an already-built cell without the staged-SDK
// lease. The cell hash covers the SDK tree, so a hash read while another
// process restages the SDK names no published entry and the caller falls back
// to the leased path. A hit therefore proves the entry was built from exactly
// the SDK content just read, which is what the leased lookup would return.
// The cells of one load read the SDK tree once between them (WithLoadTreeHashes),
// so for them the content just read is the content the load's first cell read.
func reuseGoPackedCell(ctx context.Context, cacheRoot, key string, normalized []GoExtension, preferredSDKRoot string) (*GoPackedCell, bool) {
	sdkRoot, err := findSDKRootWithPreferred(normalized, preferredSDKRoot)
	if err != nil {
		return nil, false
	}
	hash := goPackedCellHashOfSDK(cacheRoot, key, normalized, loadTreeHash(ctx, sdkRoot))
	if strings.HasPrefix(hash, "error:") {
		return nil, false
	}
	entry, ok := ReusePublishedArtifact(filepath.Join(cacheRoot, "cells", "go", hash), EntryIdentity{InputDigest: hash, Artifact: packedRunnerName(runtime.GOOS, "go"), Language: "go"})
	if !ok {
		return nil, false
	}
	return &GoPackedCell{Key: key, Hash: hash, CacheDir: entry.Dir, BinaryPath: entry.ArtifactPath, Cached: true, Extensions: normalized}, true
}

func normalizeGoExtensions(extensions []GoExtension, requireFactory bool) ([]GoExtension, error) {
	out := append([]GoExtension(nil), extensions...)
	for i := range out {
		ext := &out[i]
		ext.Name = strings.TrimSpace(ext.Name)
		ext.Root = strings.TrimSpace(ext.Root)
		ext.ModulePath = strings.TrimSpace(ext.ModulePath)
		ext.Package = strings.TrimSpace(ext.Package)
		ext.Factory = strings.TrimSpace(ext.Factory)
		ext.Hash = strings.TrimSpace(ext.Hash)
		for j := range ext.WorkspaceModules {
			ext.WorkspaceModules[j] = filepath.Clean(ext.WorkspaceModules[j])
			if physical, err := filepath.EvalSymlinks(ext.WorkspaceModules[j]); err == nil {
				ext.WorkspaceModules[j] = physical
			}
		}
		sort.Strings(ext.WorkspaceModules)
		if ext.Name == "" {
			return nil, fmt.Errorf("extension[%d]: name is required", i)
		}
		if ext.Root == "" {
			return nil, fmt.Errorf("extension %q: root is required", ext.Name)
		}
		abs, err := filepath.Abs(ext.Root)
		if err != nil {
			return nil, fmt.Errorf("extension %q: resolve root: %w", ext.Name, err)
		}
		ext.Root = abs
		if physical, err := filepath.EvalSymlinks(ext.Root); err == nil {
			ext.Root = physical
		}
		if ext.ModulePath == "" {
			return nil, fmt.Errorf("extension %q: module path is required", ext.Name)
		}
		if ext.Package == "" {
			ext.Package = ext.ModulePath
		}
		if requireFactory && ext.Factory != "Extension" {
			return nil, fmt.Errorf("extension %q: factory must be func Extension() *sdk.Extension", ext.Name)
		}
		if ext.Hash == "" {
			ext.Hash = "unknown"
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func goPackedCellHash(cacheRoot, key string, extensions []GoExtension, sdkRoot string) string {
	return goPackedCellHashOfSDK(cacheRoot, key, extensions, hashTree(sdkRoot))
}

// goPackedCellHashOfSDK is goPackedCellHash for an SDK tree whose hashTree the caller holds.
func goPackedCellHashOfSDK(cacheRoot, key string, extensions []GoExtension, sdkHash string) string {
	if strings.HasPrefix(sdkHash, "error:") {
		return sdkHash
	}
	h := sha256.New()
	h.Write([]byte("pig-go-packed-cell\x00"))
	h.Write([]byte(key))
	h.Write([]byte("\x00"))
	hashBuildInput(h, "sdk", sdkHash)
	goToolchain, err := toolchain.ResolveGo()
	if err != nil {
		return "error:" + err.Error()
	}
	hashBuildInput(h, "runtime", commandVersion(cacheRoot, goToolchain.Command, "version"))
	hashBuildInput(h, "goroot", goToolchain.Root)
	hashBuildInput(h, "compiler", goCompilerRevision(goToolchain))
	hashBuildInput(h, "buildflags", strings.Join(goPackedBuildFlags, " "))
	hashBuildInput(h, "template", renderGoRunner(extensions))
	if requiresLegacyGoSDK(extensions) {
		hashBuildInput(h, "sdk-alias", extsource.LegacyGoSDKModulePath)
	}
	for _, ext := range extensions {
		for _, part := range []string{ext.Name, ext.ModulePath, ext.Package, ext.Factory, ext.Hash} {
			h.Write([]byte(part))
			h.Write([]byte("\x00"))
		}
		for _, moduleRoot := range ext.WorkspaceModules {
			workspaceHash := hashGoModule(moduleRoot)
			if after, ok := strings.CutPrefix(workspaceHash, "error:"); ok {
				return "error:hash Go workspace module " + moduleRoot + ": " + after
			}
			hashBuildInput(h, "workspace:"+moduleRoot, workspaceHash)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// findSDKRoot locates the Go SDK source directory. Explicit author overrides
// win; otherwise packed builds use the running Pig config root's staged SDK,
// matching ordinary source builds. Checkout/source-tree fallbacks serve tests
// and development binaries that have not staged an SDK yet. Every candidate is
// validated for its go.mod before use: a stale override (a moved checkout, a
// dead PIG_SDK_GO_ROOT) falls through to the stable staged SDK instead of
// baking a dead replace path into the generated go.mod.
func findSDKRoot(extensions []GoExtension) (string, error) {
	return findSDKRootWithPreferred(extensions, "")
}

// goRunnerSDKRequirements parses the generated packed Go runner template once
// to derive the package-level `sdk.<Ident>` functions and `runnable` methods
// that the template invokes, so adding any new SDK call to renderGoRunner
// automatically tightens SDK compatibility checks with no separate hardcoded list.
var goRunnerSDKRequirements = sync.OnceValues(func() ([]string, []string) {
	return extractRunnerSDKRequirements(renderGoRunner(nil))
})

// extractRunnerSDKRequirements parses a rendered packed Go runner source and
// returns the sorted package-level `sdk.<Ident>` selectors and `runnable`
// interface method names it depends on.
func extractRunnerSDKRequirements(runnerSrc string) (pkgSymbols, runnableMethods []string) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "runner.go", runnerSrc, 0)
	if err != nil {
		return nil, nil
	}
	pkgSeen := map[string]struct{}{}
	methodSeen := map[string]struct{}{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := node.X.(*ast.Ident); ok && id.Name == "sdk" && node.Sel != nil {
				pkgSeen[node.Sel.Name] = struct{}{}
			}
		case *ast.TypeSpec:
			if node.Name != nil && node.Name.Name == "runnable" {
				if iface, ok := node.Type.(*ast.InterfaceType); ok && iface.Methods != nil {
					for _, field := range iface.Methods.List {
						for _, name := range field.Names {
							methodSeen[name.Name] = struct{}{}
						}
					}
				}
			}
		}
		return true
	})
	for name := range pkgSeen {
		pkgSymbols = append(pkgSymbols, name)
	}
	for name := range methodSeen {
		runnableMethods = append(runnableMethods, name)
	}
	sort.Strings(pkgSymbols)
	sort.Strings(runnableMethods)
	return pkgSymbols, runnableMethods
}

// missingGoSDKRunnerSymbols checks dir (a candidate Go SDK module root) against
// the package-level `sdk.<Ident>` symbols and `runnable` methods derived from
// the packed runner template. Synthetic test fixtures that write only go.mod or
// minimal files without an Extension runtime (no runnable method declared) return
// nil; any real SDK source tree must export every required symbol.
// sdkSymbolWitnesses records the specific .go files in an SDK directory that
// proved every required runner symbol is exported. Re-checking only those
// witness files by size and modification time avoids re-reading the directory
// or re-parsing 125+ SDK source files on warm reloads.
//
// Soundness: only positive ("compatible") verdicts are cached. Adding another
// .go file to the same package cannot remove an exported declaration from an
// unchanged witness file, so a compatible verdict can turn incompatible only if
// a witness file is edited, removed, or replaced (which changes its stat size or
// mtime or fails stat, triggering a full directory rescan). Incompatible verdicts
// are never cached, so adding a missing symbol is observed immediately. Like
// sdk_tree_memo.go, mtime+size validation guards newly written files with
// racyTreeWindow and cannot detect a same-size edit whose mtime is preserved
// identically past that window.
type sdkSymbolWitnesses struct {
	files []treeStamp
}

// maxMemoizedSDKSymbolChecks bounds the process-wide compatible-SDK witness cache.
// pig additive (D20): the shared cell cache and its keys have no upstream equivalent.
const maxMemoizedSDKSymbolChecks = 32

var memoizedSDKSymbolChecks struct {
	mu     sync.Mutex
	byRoot map[string]*sdkSymbolWitnesses
}

func sdkWitnessesMatch(witnesses []treeStamp) bool {
	for _, w := range witnesses {
		info, err := os.Stat(w.path) //perf:ok warm witness-file stamp check avoids re-parsing 125+ SDK Go files
		if err != nil || info.Size() != w.size || info.ModTime().UnixNano() != w.mtime {
			return false
		}
	}
	return len(witnesses) > 0
}

func missingGoSDKRunnerSymbols(dir string, pkgSymbols, runnableMethods []string) []string {
	missing, _ := inspectGoSDKRunnerSymbols(dir, pkgSymbols, runnableMethods)
	return missing
}

func inspectGoSDKRunnerSymbols(dir string, pkgSymbols, runnableMethods []string) ([]string, []treeStamp) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	fset := token.NewFileSet()
	exportedPkg := map[string]string{}
	exportedMethods := map[string]string{}
	needPkg := make(map[string]struct{}, len(pkgSymbols))
	for _, sym := range pkgSymbols {
		needPkg[sym] = struct{}{}
	}
	needMethods := make(map[string]struct{}, len(runnableMethods))
	for _, m := range runnableMethods {
		needMethods[m] = struct{}{}
	}
	fileMayMatch := func(data []byte) bool {
		for sym := range needPkg {
			if _, found := exportedPkg[sym]; !found && bytes.Contains(data, []byte(sym)) {
				return true
			}
		}
		for m := range needMethods {
			if _, found := exportedMethods[m]; !found && bytes.Contains(data, []byte(m)) {
				return true
			}
		}
		return false
	}
	allFound := func() bool {
		for sym := range needPkg {
			if _, ok := exportedPkg[sym]; !ok {
				return false
			}
		}
		for m := range needMethods {
			if _, ok := exportedMethods[m]; !ok {
				return false
			}
		}
		return len(needPkg) > 0 || len(needMethods) > 0
	}
	for _, entry := range entries {
		if allFound() {
			break
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		data, err := os.ReadFile(fullPath)
		if err != nil || !fileMayMatch(data) {
			continue
		}
		file, err := parser.ParseFile(fset, fullPath, data, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name == nil || !d.Name.IsExported() {
					continue
				}
				if d.Recv == nil {
					exportedPkg[d.Name.Name] = fullPath
				} else {
					exportedMethods[d.Name.Name] = fullPath
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch sp := spec.(type) {
					case *ast.TypeSpec:
						if sp.Name != nil && sp.Name.IsExported() {
							exportedPkg[sp.Name.Name] = fullPath
						}
					case *ast.ValueSpec:
						for _, id := range sp.Names {
							if id.IsExported() {
								exportedPkg[id.Name] = fullPath
							}
						}
					}
				}
			}
		}
	}
	// Treat marker-only or minimal fixtures (no runnable method declared) as synthetic test roots.
	hasRuntime := false
	for _, m := range runnableMethods {
		if _, ok := exportedMethods[m]; ok {
			hasRuntime = true
			break
		}
	}
	if !hasRuntime {
		return nil, nil
	}
	var missing []string
	witnessPaths := map[string]struct{}{}
	for _, sym := range pkgSymbols {
		if path, ok := exportedPkg[sym]; !ok {
			missing = append(missing, "sdk."+sym)
		} else {
			witnessPaths[path] = struct{}{}
		}
	}
	for _, m := range runnableMethods {
		if path, ok := exportedMethods[m]; !ok {
			missing = append(missing, "Extension."+m)
		} else {
			witnessPaths[path] = struct{}{}
		}
	}
	if len(missing) > 0 || len(witnessPaths) == 0 {
		return missing, nil
	}
	var witnesses []treeStamp
	for path := range witnessPaths {
		info, err := os.Stat(path) //perf:ok records witness-file stamp once on cold SDK scan
		if err != nil {
			return nil, nil
		}
		witnesses = append(witnesses, stampOf(path, info))
	}
	return nil, witnesses
}

func missingRunnerSymbolsForSDK(dir string) []string {
	clean := filepath.Clean(dir)
	memoizedSDKSymbolChecks.mu.Lock()
	cached := memoizedSDKSymbolChecks.byRoot[clean]
	memoizedSDKSymbolChecks.mu.Unlock()
	if cached != nil && sdkWitnessesMatch(cached.files) {
		return nil
	}
	began := treeMemoClock()
	pkgSymbols, runnableMethods := goRunnerSDKRequirements()
	missing, witnesses := inspectGoSDKRunnerSymbols(clean, pkgSymbols, runnableMethods)
	if len(missing) == 0 && len(witnesses) > 0 && !anyRacy(witnesses, began) {
		memoizedSDKSymbolChecks.mu.Lock()
		if _, known := memoizedSDKSymbolChecks.byRoot[clean]; memoizedSDKSymbolChecks.byRoot == nil || (!known && len(memoizedSDKSymbolChecks.byRoot) >= maxMemoizedSDKSymbolChecks) {
			memoizedSDKSymbolChecks.byRoot = make(map[string]*sdkSymbolWitnesses, 4)
		}
		memoizedSDKSymbolChecks.byRoot[clean] = &sdkSymbolWitnesses{files: witnesses}
		memoizedSDKSymbolChecks.mu.Unlock()
	}
	return missing
}

func findSDKRootWithPreferred(extensions []GoExtension, preferred string) (string, error) {
	var incompatiblePath, incompatibleSource string
	var incompatibleMissing []string
	accept := func(candidate, source string) bool {
		if !statHasFile(candidate, "go.mod") {
			return false
		}
		missing := missingRunnerSymbolsForSDK(candidate)
		if len(missing) == 0 {
			return true
		}
		if incompatiblePath == "" {
			incompatiblePath = candidate
			incompatibleSource = source
			incompatibleMissing = missing
		}
		return false
	}

	for _, ext := range extensions {
		if candidate := goSDKPathOverrideRaw(ext.Root, currentGoStagedSDK(preferred)); candidate != "" {
			if accept(candidate, "extension go.mod replace in "+ext.Root) {
				return candidate, nil
			}
		}
	}
	if preferred = strings.TrimSpace(preferred); preferred != "" {
		if abs, err := filepath.Abs(preferred); err == nil {
			if accept(abs, "staged SDK") {
				return abs, nil
			}
		}
	}
	if root := strings.TrimSpace(os.Getenv("PIG_SDK_GO_ROOT")); root != "" {
		if abs, err := filepath.Abs(root); err == nil {
			if accept(abs, "PIG_SDK_GO_ROOT") {
				return abs, nil
			}
		}
	}
	// pig additive (D92): only an author override serves a Go SDK the active Piglet strips; this binary staged none.
	if err := StrippedSDKError("go"); err != nil {
		return "", err
	}
	for _, sdk := range stagedGoSDKRoots() {
		if accept(sdk, "staged SDK") {
			return sdk, nil
		}
	}
	wd, err := os.Getwd()
	if err == nil {
		for dir := wd; ; dir = filepath.Dir(dir) {
			data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
			if err == nil && strings.Contains(string(data), "module github.com/MichaelKinsy/PiG") {
				if sdk := filepath.Join(dir, "extensions", "sdk"); accept(sdk, "working-directory PiG checkout") {
					return sdk, nil
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
		}
	}
	for _, root := range installedPigSourceRoots() {
		sdk := filepath.Join(root, "extensions", "sdk")
		if accept(sdk, "installed PiG source") {
			return sdk, nil
		}
	}
	if incompatiblePath != "" {
		return "", fmt.Errorf("Go SDK at %s (from %s) is older than this pig binary (missing %s) and no compatible staged SDK was found; remove the stale SDK override or update the PiG checkout", incompatiblePath, incompatibleSource, strings.Join(incompatibleMissing, ", "))
	}
	return "", fmt.Errorf("cannot locate github.com/MichaelKinsy/PiG SDK; install pig (so ~/.pig/source exists), run inside the pig source tree, or set PIG_SDK_GO_ROOT")
}

// GoSDKPathOverride returns an extension module's explicit local SDK replace,
// judging a retired staged SDK against the config root the environment names.
func GoSDKPathOverride(root string) string {
	return goSDKPathOverride(root, ambientStagedSDKDir("go"))
}

// currentGoStagedSDK is the Go SDK staged now: the caller's preferred staged
// directory, else the one under the environment's config root.
func currentGoStagedSDK(preferred string) string {
	if preferred = strings.TrimSpace(preferred); preferred != "" {
		return preferred
	}
	return ambientStagedSDKDir("go")
}

// goSDKPathOverride returns an extension module's explicit local SDK replace
// unless it is missing, a retired staging of stagedDir's config root, or an
// older SDK tree incompatible with this binary's runner template.
func goSDKPathOverride(root, stagedDir string) string {
	candidate := goSDKPathOverrideRaw(root, stagedDir)
	if candidate == "" || len(missingRunnerSymbolsForSDK(candidate)) > 0 {
		return ""
	}
	return candidate
}

func goSDKPathOverrideRaw(root, stagedDir string) string {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	file, err := modfile.Parse(filepath.Join(root, "go.mod"), data, nil)
	if err != nil {
		return ""
	}
	for _, replacement := range file.Replace {
		if replacement.Old.Path != "github.com/MichaelKinsy/PiG/extensions/sdk" || replacement.New.Version != "" {
			continue
		}
		candidate := replacement.New.Path
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(root, candidate)
		}
		candidate = filepath.Clean(candidate)
		if !statHasFile(candidate, "go.mod") {
			continue
		}
		// A replace into the config root's SDK staging area that misses the
		// current staging is left from an earlier host build; it is treated as
		// absent so the build uses the SDK staged now.
		if RetiredStagedSDK(candidate, stagedDir) {
			continue
		}
		return candidate
	}
	return ""
}

func stagedGoSDKRoots() []string {
	return stagedSDKRoots("go")
}

// statHasFile reports whether dir/name exists. It validates a candidate SDK root
// by its marker file (go.mod / Cargo.toml / pig_sdk/__init__.py) before the root
// is baked into a generated manifest, so a stale override never emits a dead
// replace/path directive.
func statHasFile(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// stagedSDKRoots returns the directory this binary stages lang's SDK in under the active config root, or nil when the root cannot be resolved or this binary embeds no SDK for lang.
func stagedSDKRoots(lang string) []string {
	root, err := configroot.Resolve()
	if err != nil {
		return nil
	}
	dir, err := pigsdklock.StagedSDKDir(root, lang)
	if err != nil {
		return nil
	}
	return []string{dir}
}

// installedPigSourceRoots returns candidate pig source roots staged outside the
// build cwd: PIG_SOURCE_ROOT and the copy under the config root (source/) that
// pig writes at install time. These let an installed pig resolve its SDK with no
// per-extension configuration.
func installedPigSourceRoots() []string {
	var roots []string
	if r := strings.TrimSpace(os.Getenv("PIG_SOURCE_ROOT")); r != "" {
		roots = append(roots, r)
	}
	if root, err := configroot.Resolve(); err == nil {
		roots = append(roots, filepath.Join(root, "source"))
	}
	return roots
}

func renderGoMod(extensions []GoExtension, sdkRoot string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "module pig.generated/packed-cell\n\ngo %s\n\n", goDirectiveFor(extensions))
	fmt.Fprintf(&b, "require github.com/MichaelKinsy/PiG/extensions/sdk %s // indirect\n", sdkVersionFor(extensions))
	legacySDK := requiresLegacyGoSDK(extensions)
	if legacySDK {
		fmt.Fprintf(&b, "require %s v0.0.0 // indirect\n", extsource.LegacyGoSDKModulePath)
	}
	modules := make(map[string]string, len(extensions))
	for _, ext := range extensions {
		if !extsource.IsGoSDKModulePath(ext.ModulePath) {
			modules[ext.ModulePath] = ext.Root
		}
		for _, moduleRoot := range ext.WorkspaceModules {
			if modulePath, err := modulePathAt(moduleRoot); err == nil && !extsource.IsGoSDKModulePath(modulePath) {
				modules[modulePath] = moduleRoot
			}
		}
	}
	modulePaths := make([]string, 0, len(modules))
	for modulePath := range modules {
		modulePaths = append(modulePaths, modulePath)
	}
	sort.Strings(modulePaths)
	// Promote requirements and local replacements from extension and workspace modules into the generated main module. Go ignores dependency-module replacements; local sources still retain their minimum-version constraints.
	extraReqs, extraReps := collectExtensionDeps(extensions)
	extraVersions := map[string]string{}
	for _, requirement := range extraReqs {
		fields := strings.Fields(requirement)
		if len(fields) < 2 {
			continue
		}
		if current := extraVersions[fields[0]]; current == "" || semver.Compare(fields[1], current) > 0 {
			extraVersions[fields[0]] = fields[1]
		}
	}
	// pig additive (D20): local source replacements retain the maximum required version.
	for _, modulePath := range modulePaths {
		version := extraVersions[modulePath]
		if version == "" {
			version = "v0.0.0"
		}
		fmt.Fprintf(&b, "require %s %s\n", modulePath, version)
		delete(extraVersions, modulePath)
	}
	extraModules := make([]string, 0, len(extraVersions))
	for modulePath := range extraVersions {
		extraModules = append(extraModules, modulePath)
	}
	sort.Strings(extraModules)
	for _, modulePath := range extraModules {
		fmt.Fprintf(&b, "require %s %s // indirect\n", modulePath, extraVersions[modulePath])
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "replace github.com/MichaelKinsy/PiG/extensions/sdk => %s\n", modfile.AutoQuote(filepath.ToSlash(sdkRoot)))
	// A legacy SDK import resolves to a build-local copy of the current SDK
	// (see StageLegacyGoSDK). The extension's own legacy replace is dropped with
	// its other SDK lines: it names the SDK staged by an older Pig, whose wire
	// may not match this host.
	if legacySDK {
		fmt.Fprintf(&b, "replace %s => ./%s\n", extsource.LegacyGoSDKModulePath, legacyGoSDKDir)
	}
	for _, modulePath := range modulePaths {
		fmt.Fprintf(&b, "replace %s => %s\n", modulePath, modfile.AutoQuote(filepath.ToSlash(modules[modulePath])))
	}
	for _, rep := range extraReps {
		if fields := strings.Fields(rep); len(fields) > 0 {
			if _, localModule := modules[fields[0]]; localModule {
				continue
			}
		}
		fmt.Fprintf(&b, "replace %s\n", rep)
	}
	return b.String()
}

func goModuleRoots(extensions []GoExtension) []string {
	var roots []string
	for _, ext := range extensions {
		if ext.Root != "" {
			roots = append(roots, ext.Root)
		}
		for _, root := range ext.WorkspaceModules {
			if root != "" {
				roots = append(roots, root)
			}
		}
	}
	slices.Sort(roots)
	return slices.Compact(roots)
}

// packedCellGoFloor is the language floor of the generated module: the extension SDK's.
const packedCellGoFloor = "1.26.0"

// goDirectiveFor returns the go directive of the generated module: the SDK floor, or the highest directive an extension module or
// workspace module declares. The go command rejects a main module that declares less than a module it requires ("updates to go.mod
// needed"), and a module that requires the root PiG module, as the Porter extension does, declares the root's floor.
func goDirectiveFor(extensions []GoExtension) string {
	floor := packedCellGoFloor
	for _, root := range goModuleRoots(extensions) {
		data, err := os.ReadFile(filepath.Join(root, "go.mod"))
		if err != nil {
			continue
		}
		file, err := modfile.ParseLax(filepath.Join(root, "go.mod"), data, nil)
		if err != nil || file.Go == nil {
			continue
		}
		declared := file.Go.Version
		if lang := "go" + declared; strings.Contains(declared, ".") && version.Lang(lang) == lang { // a language version ("go1.27"), not a release, a candidate or a beta
			//perf:ok one append per extension module at registration, a handful of modules, cold path
			declared += ".0" // "1.27" and "1.27.0" name the same language version; the generated module spells it the second way
		}
		if version.Compare("go"+declared, "go"+floor) > 0 {
			floor = declared
		}
	}
	return floor
}

func sdkVersionFor(extensions []GoExtension) string {
	version := "v0.0.0"
	for _, root := range goModuleRoots(extensions) {
		data, err := os.ReadFile(filepath.Join(root, "go.mod"))
		if err != nil {
			continue
		}
		file, err := modfile.Parse(filepath.Join(root, "go.mod"), data, nil)
		if err != nil {
			continue
		}
		for _, requirement := range file.Require {
			if requirement.Mod.Path == "github.com/MichaelKinsy/PiG/extensions/sdk" && semver.Compare(requirement.Mod.Version, version) > 0 {
				version = requirement.Mod.Version
			}
		}
	}
	return version
}

// legacyGoSDKDir is the generated-module directory holding the current SDK
// under its legacy module path. Go rejects one directory replacing two module
// paths, so the legacy path needs its own copy.
const legacyGoSDKDir = "legacy-sdk"

// requiresLegacyGoSDK reports whether any extension module (or one of its
// workspace modules) requires the legacy Go SDK module path.
func requiresLegacyGoSDK(extensions []GoExtension) bool {
	for _, root := range goModuleRoots(extensions) {
		data, err := os.ReadFile(filepath.Join(root, "go.mod"))
		if err != nil {
			continue
		}
		file, err := modfile.Parse(filepath.Join(root, "go.mod"), data, nil)
		if err != nil {
			continue
		}
		for _, requirement := range file.Require {
			if requirement.Mod.Path == extsource.LegacyGoSDKModulePath {
				return true
			}
		}
	}
	return false
}

// StageLegacyGoSDK copies the SDK module and its subpackages into dst under the legacy import path. Self-imports follow the alias, including internal packages. Authored SDK sources remain untouched.
// pig additive (D19): legacy Go imports use the running host's SDK contract.
func StageLegacyGoSDK(sdkRoot, dst string) error {
	return filepath.WalkDir(sdkRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("read Go SDK for legacy module path: %w", err)
		}
		name, err := filepath.Rel(sdkRoot, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(dst, name), 0o755)
		}
		if !entry.Type().IsRegular() || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("copy Go SDK for legacy module path: %w", err)
		}
		if name == "go.mod" {
			file, err := modfile.Parse(filepath.Join(sdkRoot, name), data, nil)
			if err != nil {
				return fmt.Errorf("parse Go SDK module: %w", err)
			}
			if err := file.AddModuleStmt(extsource.LegacyGoSDKModulePath); err != nil {
				return fmt.Errorf("declare legacy Go SDK module: %w", err)
			}
			if data, err = file.Format(); err != nil {
				return fmt.Errorf("format legacy Go SDK module: %w", err)
			}
		} else if strings.HasSuffix(name, ".go") {
			data, err = aliasGoSDKImports(path, data)
			if err != nil {
				return err
			}
		}
		if err := os.WriteFile(filepath.Join(dst, name), data, 0o644); err != nil {
			return fmt.Errorf("write legacy Go SDK copy: %w", err)
		}
		return nil
	})
}

func aliasGoSDKImports(path string, data []byte) ([]byte, error) {
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, path, data, parser.ImportsOnly)
	if err != nil {
		return nil, fmt.Errorf("parse SDK imports: %w", err)
	}
	// Replace from the end so import offsets remain valid. Do not rewrite strings or comments outside import declarations.
	for _, spec := range slices.Backward(file.Imports) {
		literal := spec.Path
		path, err := strconv.Unquote(literal.Value)
		if err != nil {
			return nil, err
		}
		if path != extsource.GoSDKModulePath && !strings.HasPrefix(path, extsource.GoSDKModulePath+"/") {
			continue
		}
		replacement := strconv.Quote(extsource.LegacyGoSDKModulePath + strings.TrimPrefix(path, extsource.GoSDKModulePath))
		start, end := positions.Position(literal.Pos()).Offset, positions.Position(literal.End()).Offset
		data = append(append(append([]byte(nil), data[:start]...), replacement...), data[end:]...)
	}
	return data, nil
}

func modulePathAt(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if modulePath, ok := strings.CutPrefix(line, "module "); ok && strings.TrimSpace(modulePath) != "" {
			return strings.TrimSpace(modulePath), nil
		}
	}
	return "", fmt.Errorf("%s has no module directive", filepath.Join(root, "go.mod"))
}

func renderGoRunner(extensions []GoExtension) string {
	var b strings.Builder
	b.WriteString("package main\n\nimport (\n")
	b.WriteString("\t\"bufio\"\n\t\"errors\"\n\t\"fmt\"\n\t\"net\"\n\t\"os\"\n\t\"runtime/debug\"\n\t\"slices\"\n\t\"strings\"\n\t\"sync\"\n\n")
	// The SDK's ReportLoadFailure closes the connection a failed factory's host helpers dialled. An extension that imports the legacy SDK path runs the legacy copy, whose helper state is its own.
	legacySDK := requiresLegacyGoSDK(extensions)
	fmt.Fprintf(&b, "\tsdk %q\n", extsource.GoSDKModulePath)
	if legacySDK {
		fmt.Fprintf(&b, "\tlegacysdk %q\n", extsource.LegacyGoSDKModulePath)
	}
	for _, ext := range extensions {
		pkgName := extPackageName(ext.Name)
		fmt.Fprintf(&b, "\t%s %q\n", pkgName, ext.Package)
	}
	b.WriteString(")\n\n")
	b.WriteString("func main() {\n")
	b.WriteString("\ttype item struct { name string; env string; run func(string, func()) error }\n")
	b.WriteString(goRunnerFactoryScope)
	b.WriteString("\treportFailure := func(sock string) {\n\t\t_ = sdk.ReportLoadFailure(sock)\n")
	if legacySDK {
		b.WriteString("\t\t_ = legacysdk.ReportLoadFailure(sock)\n")
	}
	b.WriteString("\t}\n")
	b.WriteString("\titems := []item{\n")
	for _, ext := range extensions {
		pkgName := extPackageName(ext.Name)
		fmt.Fprintf(&b, "\t\t{name: %q, env: %q, run: func(sock string, built func()) error { extension := build(sock, func() runnable { if member := %s.%s(); member != nil { return member }; return nil }); built(); if extension == nil { return errNoExtension }; return extension.RunWithSocket(sock) }},\n", ext.Name, SocketEnvName(ext.Name), pkgName, ext.Factory)
	}
	b.WriteString("\t}\n")
	b.WriteString(goRunnerBody)
	b.WriteString("}\n")
	return b.String()
}

// goRunnerFactoryScope builds one member at a time with PIG_EXT_SOCKET set to that member's socket, which is what an isolated extension's factory sees: a
// helper the factory calls before Run (the SDK's ParseFrontmatter, ParseDate) dials that socket. The members' factories run one at a time, as Pi loads
// extensions one at a time.
const goRunnerFactoryScope = `	type runnable interface{ RunWithSocket(string) error }
	errNoExtension := errors.New("factory returned nil")
	var factoryMu sync.Mutex
	build := func(sock string, factory func() runnable) runnable {
		factoryMu.Lock()
		defer factoryMu.Unlock()
		previous, had := os.LookupEnv("PIG_EXT_SOCKET")
		_ = os.Setenv("PIG_EXT_SOCKET", sock)
		defer func() {
			if had {
				_ = os.Setenv("PIG_EXT_SOCKET", previous)
			} else {
				_ = os.Unsetenv("PIG_EXT_SOCKET")
			}
		}()
		return factory()
	}
`

// goRunnerBody starts each member's factory, then admits a further generation of a member's factory for every "admit" line on stdin: Pi re-invokes an extension's factory in the process that already holds its package state. The runner exits once every generation has ended, unless the host parked it for a replacement Session. A "park" line names a socket the runner connects to once it holds the process open, so the host retires its last generation only after the notice took effect.
const goRunnerBody = `	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	live, parked, inputClosed := 0, false, false
	var failures []error
	// A panic in a member's factory or serve loop is that member's failure, reported as an error return is: a factory that throws fails its own load in Pi and in an isolated process, and must not end the process that serves the other members. The stack goes to the log indented, so the failure line stays the last unindented line the host reads as the cause.
	runMember := func(it item, sock string, built func()) (err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				fmt.Fprintf(os.Stderr, "panic stack of %s:\n\t%s\n", it.name, strings.ReplaceAll(strings.TrimSpace(string(debug.Stack())), "\n", "\n\t"))
				err = fmt.Errorf("panic: %v", recovered)
			}
		}()
		return it.run(sock, built)
	}
	start := func(it item, sock string) <-chan struct{} {
		mu.Lock()
		live++
		mu.Unlock()
		ready := make(chan struct{})
		var once sync.Once
		built := func() { once.Do(func() { close(ready) }) }
		go func() {
			defer built()
			err := runMember(it, sock, built)
			if err != nil && !errors.Is(err, net.ErrClosed) {
				fmt.Fprintf(os.Stderr, "extension \"%s\" load failed: %v\n", it.name, err)
				reportFailure(sock)
				mu.Lock()
				failures = append(failures, fmt.Errorf("%s: %w", it.name, err))
				mu.Unlock()
			}
			mu.Lock()
			live--
			cond.Broadcast()
			mu.Unlock()
		}()
		return ready
	}
	active := os.Getenv("PIG_EXT_ACTIVE_MEMBERS")
	for _, it := range items {
		if active != "" && !slices.Contains(strings.Split(active, ","), it.name) { continue }
		sock := os.Getenv(it.env)
		if sock == "" && len(items) == 1 { sock = os.Getenv("PIG_EXT_SOCKET") }
		if sock == "" { mu.Lock(); failures = append(failures, fmt.Errorf("%s not set for %s", it.env, it.name)); mu.Unlock(); continue }
		// The host accepts the members in order and serves a connection only after the members before it. A factory that calls the host before it returns (a subscription on the event bus) waits for that service, so a later member must not take the factory turn before an earlier one: it would hold the turn while the host waits for the earlier member's connection.
		<-start(it, sock)
	}
	// The host percent-encodes the four characters that delimit a control line (packed_go.go encodeAdmissionField); one pass decodes each escape.
	unescape := strings.NewReplacer("%25", "%", "%09", "\t", "%0A", "\n", "%0D", "\r")
	go func() {
		input := bufio.NewScanner(os.Stdin)
		input.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for input.Scan() {
			fields := strings.Split(input.Text(), "\t")
			for i := range fields { fields[i] = unescape.Replace(fields[i]) }
			switch fields[0] {
			case "park":
				mu.Lock()
				parked = true
				cond.Broadcast()
				mu.Unlock()
				if len(fields) > 2 && fields[2] != "" { if c, dialErr := net.Dial("unix", fields[2]); dialErr == nil { _ = c.Close() } }
			case "admit":
				if len(fields) < 3 { continue }
				for _, it := range items {
					if it.name == fields[1] {
						mu.Lock()
						parked = false
						mu.Unlock()
						start(it, fields[2])
					}
				}
			}
		}
		mu.Lock()
		inputClosed = true
		cond.Broadcast()
		mu.Unlock()
	}()
	mu.Lock()
	for live > 0 || (parked && !inputClosed) { cond.Wait() }
	failed := failures
	mu.Unlock()
	for _, err := range failed { fmt.Fprintln(os.Stderr, err) }
	if len(failed) > 0 { os.Exit(1) }
`

var nonEnv = lazyregexp.New(`[^A-Za-z0-9_]`)

// SocketEnvName returns the environment variable used to pass one extension's
// socket into a packed-cell runner.
func SocketEnvName(name string) string {
	name = strings.ToUpper(nonEnv.ReplaceAllString(name, "_"))
	return "PIG_EXT_SOCKET_" + name
}

// extPackageName converts an extension name to a valid Go package name for
// the local subpackage used in packed cells. Hyphens become underscores.
var nonIdent = lazyregexp.New(`[^a-zA-Z0-9_]`)

func extPackageName(name string) string {
	return "ext_" + nonIdent.ReplaceAllString(strings.ReplaceAll(name, "-", "_"), "")
}

// ExtPackageName returns a deterministic import alias for a generated packed
// or fused extension registry.
func ExtPackageName(name string) string { return extPackageName(name) }

// collectExtensionDeps reads extension and workspace go.mod files and collects non-SDK require and replace directives as go.mod directive bodies. Relative replacements become absolute against their declaring module root; paths containing spaces are quoted.
func collectExtensionDeps(extensions []GoExtension) (requires, replaces []string) {
	seenReq := map[string]bool{}
	seenRep := map[string]bool{}
	for _, root := range goModuleRoots(extensions) {
		path := filepath.Join(root, "go.mod")
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		file, err := modfile.Parse(path, data, nil)
		if err != nil {
			continue
		}
		for _, requirement := range file.Require {
			if extsource.IsGoSDKModulePath(requirement.Mod.Path) {
				continue
			}
			value := requirement.Mod.Path + " " + requirement.Mod.Version
			if requirement.Indirect {
				value += " // indirect"
			}
			if !seenReq[value] {
				seenReq[value] = true
				requires = append(requires, value)
			}
		}
		for _, replacement := range file.Replace {
			if extsource.IsGoSDKModulePath(replacement.Old.Path) || extsource.IsGoSDKModulePath(replacement.New.Path) {
				continue
			}
			value := extensionReplaceDirective(root, replacement)
			if !seenRep[value] {
				seenRep[value] = true
				replaces = append(replaces, value)
			}
		}
	}
	sort.Strings(requires)
	sort.Strings(replaces)
	return
}

func extensionReplaceDirective(root string, replacement *modfile.Replace) string {
	old := modfile.AutoQuote(replacement.Old.Path)
	if replacement.Old.Version != "" {
		old += " " + replacement.Old.Version
	}
	target := replacement.New.Path
	if replacement.New.Version == "" && !filepath.IsAbs(target) && strings.HasPrefix(target, ".") {
		target = filepath.ToSlash(filepath.Clean(filepath.Join(root, target)))
	}
	target = modfile.AutoQuote(target)
	if replacement.New.Version != "" {
		target += " " + replacement.New.Version
	}
	return old + " => " + target
}

// mergeGoSum returns the union of extension and workspace checksums so packed builds do not need go mod tidy or downloads.
func mergeGoSum(extensions []GoExtension) string {
	seen := map[string]bool{}
	var lines []string
	for _, root := range goModuleRoots(extensions) {
		data, err := os.ReadFile(filepath.Join(root, "go.sum"))
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || seen[line] {
				continue
			}
			seen[line] = true
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n"
}

// CurrentGoPackedCellEntry returns the valid cache entry selected by the same
// normalization and hash inputs as BuildGoPackedCell, without building it.
func CurrentGoPackedCellEntry(cacheRoot, key string, extensions []GoExtension) (string, bool, error) {
	normalized, err := normalizeGoExtensions(extensions, true)
	if err != nil {
		return "", false, err
	}
	lockCandidates := []string{os.Getenv("PIG_SDK_GO_ROOT")}
	for _, extension := range normalized {
		lockCandidates = append(lockCandidates, GoSDKPathOverride(extension.Root))
	}
	lockCandidates = append(lockCandidates, stagedGoSDKRoots()...)
	return pigsdklock.WithBuildEntryCandidates(context.Background(), lockCandidates, func() (string, bool, error) {
		sdkRoot, err := findSDKRoot(normalized)
		if err != nil {
			return "", false, err
		}
		return pigsdklock.WithBuildEntryForRoot(context.Background(), sdkRoot, func() (string, bool, error) {
			hash := goPackedCellHash(cacheRoot, key, normalized, sdkRoot)
			if after, ok := strings.CutPrefix(hash, "error:"); ok {
				return "", false, fmt.Errorf("hash Go packed cell: %s", after)
			}
			entry := filepath.Join(cacheRoot, "cells", "go", hash)
			_, valid := validCellEntry(entry, EntryIdentity{InputDigest: hash, Artifact: packedRunnerName(runtime.GOOS, "go"), Language: "go"})
			return entry, valid, nil
		})
	})
}

// writeGoBuildDir writes the generated module a build of extensions compiles: its go.mod, merged go.sum, runner and, for a legacy SDK import, the staged SDK copy.
func writeGoBuildDir(buildDir string, extensions []GoExtension, sdkRoot string) error {
	if requiresLegacyGoSDK(extensions) {
		if err := StageLegacyGoSDK(sdkRoot, filepath.Join(buildDir, legacyGoSDKDir)); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(buildDir, "go.mod"), []byte(renderGoMod(extensions, sdkRoot)), 0o644); err != nil {
		return fmt.Errorf("write generated go.mod: %w", err)
	}
	if goSum := mergeGoSum(extensions); goSum != "" {
		if err := os.WriteFile(filepath.Join(buildDir, "go.sum"), []byte(goSum), 0o644); err != nil {
			return fmt.Errorf("write merged go.sum: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(buildDir, "main.go"), []byte(renderGoRunner(extensions)), 0o644); err != nil {
		return fmt.Errorf("write generated runner: %w", err)
	}
	return nil
}
