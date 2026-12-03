package codingagent

import (
	"os"
	"runtime"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/ownerfile"
)

// writeOwnerOnlyFile writes content to path with owner-only permissions —
// mode 0600 on POSIX, a protected DACL on Windows (D68) — the way the
// installers write the receipt and transport-CA sidecars these tests read.
// Plain os.WriteFile cannot be owner-only on Windows: mode bits do not exist
// there, so the file would inherit the temp directory's DACL.
func writeOwnerOnlyFile(t *testing.T, path string, content []byte) {
	t.Helper()
	file, err := ownerfile.CreateNew(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// requireExecutableMode asserts that path is an executable file: mode0755 on
// POSIX, and on Windows, which has no mode bits, that the file is writable —
// Chmod(0755) there clears the read-only attribute instead of setting bits, so
// a read-only file is the failure mode worth catching.
func requireExecutableMode(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if info.Mode().Perm()&0o200 == 0 {
			t.Fatalf("mode = %v, want a writable file", info.Mode().Perm())
		}
		return
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %o, want 755", info.Mode().Perm())
	}
}
