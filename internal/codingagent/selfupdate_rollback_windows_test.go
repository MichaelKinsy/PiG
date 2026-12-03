//go:build windows

package codingagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A canceled update context must not end the rollback: the restore of the
// previous executable retries a transient lock to its budget even after the
// context is canceled, so a canceled update leaves the old image at exePath
// instead of an empty path with the old image aside.
func TestCanceledUpdateRestoresTheExecutableAfterATransientLock(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "pig.exe")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "payload")
	if err := os.WriteFile(tmp, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := replaceRunningExecutable(ctx, exe, tmp, func() error {
		// The commit has failed and the new executable is in place: hold it
		// without delete sharing so the restore's first attempt fails with a
		// transient sharing violation, and cancel the update before the
		// restore starts. The hold ends after the restore's early attempts
		// have failed, so only a restore that keeps retrying succeeds.
		handle := openWithoutDeleteSharing(t, exe)
		cancel()
		time.AfterFunc(300*time.Millisecond, func() { _ = windows.CloseHandle(handle) })
		return errors.New("receipt write failed")
	})
	if err == nil || !strings.Contains(err.Error(), "previous executable restored") {
		t.Fatalf("canceled update: error = %v, want the previous executable restored", err)
	}
	got, readErr := os.ReadFile(exe)
	if readErr != nil || string(got) != "old" {
		t.Fatalf("executable = %q (%v), want the previous image restored", got, readErr)
	}
}

// A restore that cannot succeed must not leave the previous executable where
// the next Windows start's cleanup deletes it: the backup moves out of the
// exe.old-<pid> pattern the cleanup matches, and the error names where it is.
func TestFailedRestoreKeepsThePreviousExecutableOutOfTheStartupCleanup(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "pig.exe")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "payload")
	if err := os.WriteFile(tmp, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := replaceRunningExecutable(ctx, exe, tmp, func() error {
		// The new executable's path becomes a directory: the restore's rename
		// onto it cannot succeed, while the preserve-aside move's destination
		// is a fresh name beside it.
		if removeErr := os.Remove(exe); removeErr != nil {
			return removeErr
		}
		if mkdirErr := os.Mkdir(exe, 0o755); mkdirErr != nil {
			return mkdirErr
		}
		cancel()
		return errors.New("receipt write failed")
	})
	if err == nil || !strings.Contains(err.Error(), "previous executable preserved at ") || !strings.Contains(err.Error(), ".update-failed-") {
		t.Fatalf("failed restore: error = %v, want the preserve-aside location", err)
	}
	preserved, globErr := filepath.Glob(filepath.Join(dir, "pig.exe.update-failed-*"))
	if globErr != nil || len(preserved) != 1 {
		t.Fatalf("preserved images = %v (%v), want exactly one", preserved, globErr)
	}
	got, readErr := os.ReadFile(preserved[0])
	if readErr != nil || string(got) != "old" {
		t.Fatalf("preserved image = %q (%v), want the previous image", got, readErr)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, "pig.exe.old-*")); len(leftovers) != 0 {
		t.Fatalf("the startup cleanup would delete %v; the preserved image must leave that pattern", leftovers)
	}
}

// openWithoutDeleteSharing opens path for reading with no sharing at all, so a
// rename onto it fails with a transient sharing violation until the handle
// closes. os.OpenFile on Windows shares delete, which a rename needs.
func openWithoutDeleteSharing(t *testing.T, path string) windows.Handle {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return handle
}
