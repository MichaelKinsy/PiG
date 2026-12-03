//go:build windows

package codingagent

import (
	"os"
	"path/filepath"
	"testing"
)

// TestResolveSelfUpdateTier_WindowsReceiptedStandaloneSelectsStandalone proves
// a writable, receipted standalone pig.exe resolves to the standalone tier on
// Windows: the running image is replaced by renaming it aside
// (replaceRunningExecutable). A writable exe without a receipt stays
// unsupported, as everywhere.
func TestResolveSelfUpdateTier_WindowsReceiptedStandaloneSelectsStandalone(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "pig.exe")
	if err := os.WriteFile(exe, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeStandaloneTestReceipt(t, exe)
	prov, err := resolveSelfUpdateTierForExe(exe, fakeCmdRunner{outputs: map[string]string{}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if prov.Tier != tierStandalone {
		t.Fatalf("tier = %s, want standalone for a receipted writable pig.exe", prov.Tier)
	}

	if err := os.Remove(standaloneReceiptPath()); err != nil {
		t.Fatal(err)
	}
	prov, err = resolveSelfUpdateTierForExe(exe, fakeCmdRunner{outputs: map[string]string{}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if prov.Tier != tierUnsupported {
		t.Fatalf("tier = %s, want unsupported without a receipt", prov.Tier)
	}
}
