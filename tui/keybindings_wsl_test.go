package tui

import (
	"os"
	"testing"
)

// Pi e4ed3d610b (#12634): UseWindowsKeybindings detects WSL via WSL_DISTRO_NAME, WSL_INTEROP, WSLENV, or /proc/version.
func TestUseWindowsKeybindingsDetectsWSLWithoutEnvVars(t *testing.T) {
	orig := wslProcVersionRead
	t.Cleanup(func() { wslProcVersionRead = orig })

	wslProcVersionRead = func(string) ([]byte, error) {
		return []byte("Linux version 6.6.87.2-microsoft-standard-WSL2"), nil
	}
	if !UseWindowsKeybindings("linux", func(string) string { return "" }) {
		t.Fatal("linux with WSL2 /proc/version should use Windows keybindings")
	}
	if UseWindowsKeybindings("darwin", func(string) string { return "Ubuntu" }) {
		t.Fatal("darwin should never use Windows keybindings")
	}

	wslProcVersionRead = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	if UseWindowsKeybindings("linux", func(string) string { return "" }) {
		t.Fatal("plain linux without WSL env or /proc/version should not use Windows keybindings")
	}
	if !UseWindowsKeybindings("linux", func(k string) string {
		if k == "WSLENV" {
			return "WT_SESSION/u"
		}
		return ""
	}) {
		t.Fatal("linux with WSLENV should use Windows keybindings")
	}
}
