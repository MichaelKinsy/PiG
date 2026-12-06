package codingagent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MichaelKinsy/PiG/internal/fsretry"
	"github.com/MichaelKinsy/PiG/internal/linkerexec"
	"github.com/MichaelKinsy/PiG/internal/nodepath"
	"github.com/MichaelKinsy/PiG/internal/noderealpath"
	"github.com/MichaelKinsy/PiG/internal/resolvepath"
)

// quarantineDirName is the directory, in the node_modules holding the
// installed package, that holds native images moved out of an installation npm
// is about to replace.
const quarantineDirName = ".pig-native-quarantine"

// GetPackageDir is upstream getPackageDir (config.ts:393): PIG_PACKAGE_DIR or PI_PACKAGE_DIR when set, normalized as Pi's normalizePath does (a leading ~ expands, a file:// URL becomes its path); otherwise the installation directory of a compiled pig, the
// directory holding the running executable. It returns "" when the executable cannot be located.
func GetPackageDir() string {
	for _, name := range []string{"PIG_PACKAGE_DIR", "PI_PACKAGE_DIR"} {
		if override := os.Getenv(name); override != "" {
			// normalizePath: ~ expands and a file:// URL becomes its path. Pi throws for an invalid URL, which a string result cannot do, so the directory is reported as unlocated.
			normalized, err := resolvepath.Normalize(override)
			if err != nil {
				return ""
			}
			return normalized
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Dir(exe)
}

// CleanupWindowsStandaloneUpdateBackups removes the old executable images that
// a Windows standalone self-update renamed aside beside the running executable
// (exePath.old-<pid>). An image whose process has not exited yet cannot be
// deleted; it stays for the next start, as the npm quarantine does. Removal is
// best effort: a file still in use is retried on a later start.
func CleanupWindowsStandaloneUpdateBackups() {
	exe, err := linkerexec.Executable()
	if err != nil {
		return
	}
	if resolved, err := noderealpath.Eval(exe); err == nil {
		exe = resolved
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return
	}
	dir := filepath.Dir(exe)
	prefix := strings.ToLower(filepath.Base(exe) + ".old-")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(strings.ToLower(entry.Name()), prefix) {
			continue
		}
		// A still-running old image stays for the next start.
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}

// normalizeWindowsPath is windows-self-update.ts normalizePath: toNamespacedPath(resolve(path)).
func normalizeWindowsPath(path string) (string, error) {
	resolved, err := nodepath.Resolve(path)
	if err != nil {
		return "", err
	}
	return nodepath.ToNamespacedPath(resolved)
}

// getQuarantineRoot is the quarantine in the nearest node_modules holding
// packageDir, as upstream's, except that it skips the node_modules inside the
// launcher package PackageName. npm nests the platform package that holds
// pig.exe there and replaces the launcher's whole tree on an update, so a
// quarantine inside it would hold the running image in the tree npm removes.
// Upstream's packageDir is the installed package itself, whose nearest
// node_modules is outside it.
func getQuarantineRoot(packageDir string) (string, bool) {
	if packageDir == "" {
		return "", false
	}
	current, err := nodepath.Resolve(packageDir)
	if err != nil {
		return "", false
	}
	launcher := strings.Split(PackageName, "/")
	for {
		if strings.ToLower(filepath.Base(current)) == "node_modules" && !isPackageDir(filepath.Dir(current), launcher) {
			return filepath.Join(current, quarantineDirName), true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", false
		}
		current = parent
	}
}

// isPackageDir reports whether dir ends in the path segments of a package name.
func isPackageDir(dir string, name []string) bool {
	segments := make([]string, len(name))
	for i := len(name) - 1; i >= 0; i-- {
		segments[i] = filepath.Base(dir)
		dir = filepath.Dir(dir)
	}
	return samePathSegments(runtime.GOOS, segments, name)
}

// loadedSharedObjectsInPackageDir returns the loaded images inside
// packageDir, compared case-insensitively and each listed once.
func loadedSharedObjectsInPackageDir(packageDir string, sharedObjects []string) []string {
	root := strings.ToLower(packageDir)
	seen := make(map[string]bool)
	var loadedFiles []string
	for _, value := range sharedObjects {
		filePath, err := normalizeWindowsPath(longWindowsPath(value))
		if err != nil {
			continue
		}
		comparisonPath := strings.ToLower(filePath)
		if !pathWithin(comparisonPath, root) || seen[comparisonPath] {
			continue
		}
		seen[comparisonPath] = true
		loadedFiles = append(loadedFiles, filePath)
	}
	return loadedFiles
}

func pathWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// CleanupWindowsSelfUpdateQuarantine removes the images an earlier npm
// self-update quarantined beside packageDir. A previous pig process may still
// be exiting and holding one, so a failure leaves the quarantine for the next
// start.
func CleanupWindowsSelfUpdateQuarantine(packageDir string) {
	quarantineRoot, ok := getQuarantineRoot(packageDir)
	if !ok {
		return
	}
	// upstream: packages/coding-agent/src/utils/windows-self-update.ts:cleanupWindowsSelfUpdateQuarantine
	_ = os.RemoveAll(quarantineRoot)
}

// QuarantineWindowsNativeDependencies moves each image this process loaded
// from packageDir into the quarantine and copies it back. Windows lets a
// loaded image be renamed but not overwritten or deleted, so the copy leaves
// npm free to replace packageDir while this process runs. A rename that
// another process's handle blocks is retried until the handle closes, within
// fsretry.RenameBudget, or until ctx ends.
func QuarantineWindowsNativeDependencies(ctx context.Context, packageDir string) error {
	return quarantineNativeDependencies(ctx, packageDir, loadedSharedObjects())
}

// quarantineRenameWait performs each retry delay of a quarantine rename; nil waits on a timer.
var quarantineRenameWait func(context.Context, time.Duration) error

func quarantineNativeDependencies(ctx context.Context, packageDir string, sharedObjects []string) error {
	// The loaded images carry their long names (loadedSharedObjects), so the package directory must too: a pig started
	// through a short path (C:\Users\RUNNER~1\...) reports that spelling from os.Executable, and the images would never
	// fall within it.
	resolvedPackageDir, err := normalizeWindowsPath(longWindowsPath(packageDir))
	if err != nil {
		return err
	}
	quarantineRoot, ok := getQuarantineRoot(resolvedPackageDir)
	if !ok {
		return nil
	}
	loadedFiles := loadedSharedObjectsInPackageDir(resolvedPackageDir, sharedObjects)
	if len(loadedFiles) == 0 {
		return nil
	}
	quarantineRunDir := filepath.Join(quarantineRoot, fmt.Sprintf("%d-%d-%s", time.Now().UnixMilli(), os.Getpid(), uuid.NewString()))
	for _, loadedFile := range loadedFiles {
		if _, err := os.Stat(loadedFile); err != nil {
			continue
		}
		rel, err := filepath.Rel(resolvedPackageDir, loadedFile)
		if err != nil {
			return err
		}
		quarantinePath := filepath.Join(quarantineRunDir, rel)
		if err := os.MkdirAll(filepath.Dir(quarantinePath), 0o755); err != nil {
			return err
		}
		// pig divergence (D99): Pi's renameSync (windows-self-update.ts:81) fails while anti-virus or an indexer holds the image open without delete sharing, as it does for a short time after the image is written or started; the rename waits that hold out.
		if err := fsretry.Rename(ctx, loadedFile, quarantinePath, quarantineRenameWait); err != nil {
			return err
		}
		if err := copyQuarantinedImage(quarantinePath, loadedFile); err != nil {
			return err
		}
	}
	return nil
}

func copyQuarantinedImage(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// PrepareWindowsNpmSelfUpdate readies the npm installation holding exePath
// for npm to replace: it clears an earlier quarantine and quarantines the
// images this process loaded from it, which for pig is the running
// executable. It does nothing outside Windows.
func PrepareWindowsNpmSelfUpdate(ctx context.Context, exePath string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	packageDir := filepath.Dir(exePath)
	CleanupWindowsSelfUpdateQuarantine(packageDir)
	return QuarantineWindowsNativeDependencies(ctx, packageDir)
}
