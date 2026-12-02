// SPDX-License-Identifier: MIT

package piglet

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/fspublish"
)

const sourceCacheHashBufferSize = 32 * 1024

// HashSourceTree computes a deterministic content hash over the directory (or
// single file) at root. Build and VCS output directories (.git, node_modules,
// target, dist, build, __pycache__, .venv, venv) are excluded. Symlinks other
// than .md documentation links are rejected so a cached or locked tree cannot
// smuggle out-of-tree targets.
func HashSourceTree(root string) (string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		hash := sha256.New()
		_, _ = hash.Write([]byte(filepath.Base(root)))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(info.Mode().Perm().String()))
		_, _ = hash.Write([]byte{0})
		if err := copyFileIntoHash(hash, root, make([]byte, sourceCacheHashBufferSize)); err != nil {
			return "", err
		}
		return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
	}
	hash := sha256.New()
	buffer := make([]byte, sourceCacheHashBufferSize)
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			if strings.EqualFold(filepath.Ext(entry.Name()), ".md") {
				return nil
			}
			return fmt.Errorf("symlink %s is not supported in locked Piglet sources", path)
		}
		if entry.IsDir() {
			if path != root && isExcludedSourceCacheDir(entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		_, _ = hash.Write([]byte(filepath.ToSlash(relative)))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(info.Mode().Perm().String()))
		_, _ = hash.Write([]byte{0})
		if err := copyFileIntoHash(hash, path, buffer); err != nil {
			return err
		}
		_, _ = hash.Write([]byte{0})
		return nil
	})
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func isExcludedSourceCacheDir(name string) bool {
	switch name {
	case ".git", "node_modules", "target", "dist", "build", "__pycache__", ".venv", "venv":
		return true
	default:
		return false
	}
}

func copyFileIntoHash(dst io.Writer, path string, buffer []byte) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	_, err = io.CopyBuffer(dst, file, buffer)
	return err
}

// SourceCache is a content-addressed directory cache for remote Piglet sources
// (parents and packages). Entries live at <root>/sha256/<hex>/ and are verified
// by re-hashing their contents on every Lookup.
type SourceCache struct {
	root string
}

// DefaultSourceCache returns the user's content-addressed Piglet source cache
// under ~/.pig/cache/piglet-sources.
func DefaultSourceCache() *SourceCache {
	return NewSourceCache(codingagent.PigletSourceCacheDir())
}

// NewSourceCache opens a content-addressed source cache at root.
func NewSourceCache(root string) *SourceCache {
	return &SourceCache{root: root}
}

// Root returns the filesystem root of the cache.
func (c *SourceCache) Root() string {
	if c == nil {
		return ""
	}
	return c.root
}

func (c *SourceCache) entryDir(digest string) (string, error) {
	if !validSHA256Digest(digest) {
		return "", fmt.Errorf("invalid source cache digest %q", digest)
	}
	hexPart := strings.TrimPrefix(digest, "sha256:")
	return filepath.Join(c.root, "sha256", hexPart), nil
}

// Lookup returns the cached directory for digest if and only if it exists and
// its current contents re-hash to digest. A missing entry returns ("", false, nil).
// A present entry whose contents do not match digest returns an error naming
// the tampering or corruption so callers never silently trust modified bytes.
func (c *SourceCache) Lookup(digest string) (string, bool, error) {
	if c == nil || c.root == "" {
		return "", false, nil
	}
	dir, err := c.entryDir(digest)
	if err != nil {
		return "", false, err
	}
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("stat cached source %s: %w", digest, err)
	}
	if !info.IsDir() {
		return "", false, fmt.Errorf("cached source %s is not a directory", digest)
	}
	actual, err := HashSourceTree(dir)
	if err != nil {
		return "", false, fmt.Errorf("verify cached source %s: %w", digest, err)
	}
	if actual != digest {
		return "", false, fmt.Errorf("cached source %s failed verification: got %s (cache entry may be corrupt or tampered; remove %s and re-fetch)", digest, actual, dir)
	}
	return dir, true, nil
}

// Store copies the verified directory at srcDir into the cache under its
// content digest (or returns the existing verified entry). If expectedDigest is
// non-empty, Store refuses to populate the cache unless srcDir hashes to it.
func (c *SourceCache) Store(srcDir, expectedDigest string) (string, string, error) {
	if c == nil || c.root == "" {
		return "", "", fmt.Errorf("source cache root is empty")
	}
	actual, err := HashSourceTree(srcDir)
	if err != nil {
		return "", "", fmt.Errorf("hash source %s: %w", srcDir, err)
	}
	if expectedDigest != "" && actual != expectedDigest {
		return "", "", fmt.Errorf("source %s digest mismatch: expected %s, got %s", srcDir, expectedDigest, actual)
	}
	if cached, ok, err := c.Lookup(actual); err == nil && ok {
		return cached, actual, nil
	} else if err != nil {
		return "", "", err
	}
	target, err := c.entryDir(actual)
	if err != nil {
		return "", "", err
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", "", fmt.Errorf("create source cache directory: %w", err)
	}
	stage, err := os.MkdirTemp(parent, ".stage-*")
	if err != nil {
		return "", "", fmt.Errorf("create source cache staging directory: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := copyTreeForCache(srcDir, stage); err != nil {
		return "", "", fmt.Errorf("stage cached source: %w", err)
	}
	stagedDigest, err := HashSourceTree(stage)
	if err != nil {
		return "", "", fmt.Errorf("verify staged source: %w", err)
	}
	if stagedDigest != actual {
		return "", "", fmt.Errorf("staged source changed during copy: expected %s, got %s", actual, stagedDigest)
	}
	if err := os.Rename(stage, target); err != nil {
		// Another process may have published the identical content-addressed entry concurrently.
		if cached, ok, lookupErr := c.Lookup(actual); lookupErr == nil && ok {
			return cached, actual, nil
		}
		return "", "", fmt.Errorf("publish cached source %s: %w", actual, err)
	}
	cleanup = false
	return target, actual, nil
}

func copyTreeForCache(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == srcRoot {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			if strings.EqualFold(filepath.Ext(entry.Name()), ".md") {
				return nil
			}
			return fmt.Errorf("symlink %s is not supported in locked Piglet sources", path)
		}
		if entry.IsDir() {
			if isExcludedSourceCacheDir(entry.Name()) {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(srcRoot, path)
			if err != nil {
				return err
			}
			return os.MkdirAll(filepath.Join(dstRoot, rel), 0o755)
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return fspublish.LinkOrCopy(path, dst)
	})
}

// VerifyTree checks that dir hashes to expectedDigest.
func VerifyTree(dir, expectedDigest string) error {
	if !validSHA256Digest(expectedDigest) {
		return fmt.Errorf("invalid expected digest %q", expectedDigest)
	}
	actual, err := HashSourceTree(dir)
	if err != nil {
		return err
	}
	if actual != expectedDigest {
		return fmt.Errorf("digest mismatch for %s: expected %s, got %s", dir, expectedDigest, actual)
	}
	return nil
}

// ListCachedDigests returns the sorted sha256:<hex> digests currently in the cache.
func (c *SourceCache) ListCachedDigests() ([]string, error) {
	if c == nil || c.root == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(filepath.Join(c.root, "sha256"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		digest := "sha256:" + entry.Name()
		if validSHA256Digest(digest) {
			out = append(out, digest)
		}
	}
	slices.Sort(out)
	return out, nil
}
