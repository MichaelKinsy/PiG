package cli

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	legacySDKModulePath  = "github.com/MichaelKinsy/PiG/extensions/sdk"
	currentSDKModulePath = "github.com/Pi-in-Go/PiG/extensions/sdk"
)

// doctorSDKMigrationResult records legacy MichaelKinsy/PiG Go extension SDK references found or rewritten.
type doctorSDKMigrationResult struct {
	ScannedRoots []string
	FoundFiles   []string
	FixedFiles   []string
}

// runDoctor inspects user and project extension directories for legacy SDK module imports
// (github.com/MichaelKinsy/PiG/extensions/sdk -> github.com/Pi-in-Go/PiG/extensions/sdk).
// With --fix it rewrites matching go.mod and *.go files in place.
func runDoctor(args []string, stdout, stderr io.Writer) int {
	fix := false
	var extraRoots []string
	for _, arg := range args {
		switch {
		case arg == "--fix":
			fix = true
		case arg == "--help" || arg == "-h":
			_, _ = fmt.Fprintln(stdout, "Usage: pig doctor [--fix] [DIR...]")
			_, _ = fmt.Fprintln(stdout, "Check local Go extensions for legacy github.com/MichaelKinsy/PiG/extensions/sdk imports and rewrite them with --fix.")
			return 0
		case strings.HasPrefix(arg, "-"):
			_, _ = fmt.Fprintf(stderr, "pig doctor: unknown flag %q\n", arg)
			return 2
		default:
			extraRoots = append(extraRoots, arg)
		}
	}

	roots := extraRoots
	if len(roots) == 0 {
		roots = defaultDoctorExtensionRoots()
	}

	res, err := scanAndMigrateLegacySDK(roots, fix)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pig doctor: %v\n", err)
		return 1
	}

	if len(res.FoundFiles) == 0 {
		_, _ = fmt.Fprintln(stdout, "pig doctor: no legacy github.com/MichaelKinsy/PiG/extensions/sdk imports found")
		return 0
	}

	if fix {
		_, _ = fmt.Fprintf(stdout, "pig doctor: migrated %d file(s) from %s to %s:\n", len(res.FixedFiles), legacySDKModulePath, currentSDKModulePath)
		for _, f := range res.FixedFiles {
			_, _ = fmt.Fprintf(stdout, "  fixed: %s\n", f)
		}
		return 0
	}

	_, _ = fmt.Fprintf(stdout, "pig doctor: found %d file(s) importing legacy %s (run 'pig doctor --fix' to migrate):\n", len(res.FoundFiles), legacySDKModulePath)
	for _, f := range res.FoundFiles {
		_, _ = fmt.Fprintf(stdout, "  legacy: %s\n", f)
	}
	return 1
}

func defaultDoctorExtensionRoots() []string {
	var roots []string
	if agentDir := agentDirForModel(); agentDir != "" {
		roots = append(roots, filepath.Join(agentDir, "extensions"))
	}
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		roots = append(roots, filepath.Join(cwd, ".pig", "extensions"))
	}
	return roots
}

func scanAndMigrateLegacySDK(roots []string, fix bool) (doctorSDKMigrationResult, error) {
	var res doctorSDKMigrationResult
	seen := make(map[string]struct{})
	for _, root := range roots {
		info, err := os.Stat(root) //perf:ok cold explicit pig doctor CLI scan
		if err != nil || !info.IsDir() {
			continue
		}
		res.ScannedRoots = append(res.ScannedRoots, root)
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "node_modules" || name == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			base := d.Name()
			if base != "go.mod" && !strings.HasSuffix(base, ".go") {
				return nil
			}
			if _, ok := seen[path]; ok {
				return nil
			}
			seen[path] = struct{}{}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			text := string(data)
			if !strings.Contains(text, legacySDKModulePath) {
				return nil
			}
			res.FoundFiles = append(res.FoundFiles, path)
			if fix {
				updated := strings.ReplaceAll(text, legacySDKModulePath, currentSDKModulePath)
				mode := fs.FileMode(0o644)
				if fi, statErr := d.Info(); statErr == nil {
					mode = fi.Mode().Perm()
				}
				if err := os.WriteFile(path, []byte(updated), mode); err != nil {
					return err
				}
				res.FixedFiles = append(res.FixedFiles, path)
			}
			return nil
		})
		if err != nil {
			return res, err
		}
	}
	slices.Sort(res.FoundFiles)
	slices.Sort(res.FixedFiles)
	return res, nil
}
