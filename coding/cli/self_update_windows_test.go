//go:build windows && !pig_strip_self_update

package cli

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

// A receipted standalone pig.exe with a newer signed release updates in place:
// the running image is renamed aside as pig.exe.old-<pid>, the verified
// download takes its path, the receipt commits to the new release, and the
// rename-aside image that this process still runs from stays for the next
// start's cleanup. The update runs in a child process because the image being
// replaced must be the running executable, which a test cannot be.
func TestSelfUpdateOnWindowsReplacesReceiptedStandalone(t *testing.T) {
	dir := t.TempDir()
	pigExe := filepath.Join(dir, "pig.exe")
	copyTestBinary(t, pigExe)
	original, err := os.ReadFile(pigExe)
	if err != nil {
		t.Fatal(err)
	}
	// The payload is this test binary with a marker appended: the replaced
	// pig.exe must still run (the cleanup phase spawns it again), and the
	// marker distinguishes it from the pre-update image byte for byte.
	payload := append(append([]byte{}, original...), []byte("\nPIG-UPDATE-PAYLOAD-MARKER\n")...)

	manSrv, binSrv := newerManifest(t, payload)
	defer manSrv.Close()
	defer binSrv.Close()
	pigHome := t.TempDir()
	t.Setenv("PIG_HOME", pigHome)
	t.Setenv("PIG_UPDATE_URL", manSrv.URL)
	t.Setenv("PIG_INSTALL_TIER", "")
	t.Setenv("PIG_SELF_UPDATE_COMMAND", "")
	// cmd/pig writes the receipt for the path it installs at; here the parent
	// writes it for the path the child reports as its own executable.
	if err := codingagent.WriteStandaloneReceipt(pigExe, PigVersion, manSrv.URL); err != nil {
		t.Fatalf("write standalone receipt: %v", err)
	}

	out, code := runStandaloneUpdateChild(t, pigExe, "update")
	if code != 0 || !strings.Contains(out, "Updated to pig 9.9.9") {
		t.Fatalf("child update: code = %d; output=%q", code, out)
	}
	got, err := os.ReadFile(pigExe)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("replaced executable = %q (err=%v), want the downloaded payload", got, err)
	}
	olds, err := filepath.Glob(pigExe + ".old-*")
	if err != nil || len(olds) != 1 {
		t.Fatalf("renamed-aside images = %v (err=%v), want exactly one", olds, err)
	}
	aside, err := os.ReadFile(olds[0])
	if err != nil || !bytes.Equal(aside, original) {
		t.Fatalf("renamed-aside image = %q (err=%v), want the pre-update image", aside, err)
	}
	receipt, err := os.ReadFile(filepath.Join(pigHome, "install-receipt"))
	if err != nil || !strings.Contains(string(receipt), "pig-version=9.9.9") {
		t.Fatalf("receipt after commit = %q (err=%v), want the new release", receipt, err)
	}
	if _, err := os.Stat(pigExe + ".update.lock"); !os.IsNotExist(err) {
		t.Fatalf("lock sidecar after update: %v, want it released", err)
	}

	// The next start clears the renamed-aside image, as cmd/pig does on every
	// Windows start: the spawned pig.exe is the replaced payload, and it runs
	// because the payload carries this test binary.
	out, code = runStandaloneUpdateChild(t, pigExe, "cleanup")
	if code != 0 {
		t.Fatalf("child cleanup: code = %d; output=%q", code, out)
	}
	if olds, err = filepath.Glob(pigExe + ".old-*"); err != nil || len(olds) != 0 {
		t.Fatalf("renamed-aside images after cleanup = %v (err=%v), want none", olds, err)
	}
}

// runStandaloneUpdateChild runs the copied test binary at pigExe in the named
// fixture mode and reports its combined output and exit code.
func runStandaloneUpdateChild(t *testing.T, pigExe, mode string) (string, int) {
	t.Helper()
	child := exec.Command(pigExe)
	child.Env = append(os.Environ(), standaloneUpdateFixtureEnv+"="+mode)
	out, err := child.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("spawn %s %s: %v", pigExe, mode, err)
	}
	return string(out), exitErr.ExitCode()
}

// Upstream self-updates an npm install on Windows (package-manager-cli.ts)
// after quarantining the native images it loaded from the package directory
// (prepareWindowsNpmSelfUpdate), because Windows refuses to delete a running
// image. pig's running image there is pig.exe itself, in the platform package
// npm nests inside the launcher: without the quarantine npm cannot remove the
// launcher tree pig runs from. The quarantine sits in the global node_modules
// beside the launcher, outside that tree, as upstream's sits beside its
// installed package. The next start on Windows clears it.
func TestWindowsNpmSelfUpdateReplacesTheRunningInstallation(t *testing.T) {
	manifest := `{"version":"9.9.9","packageName":"@pi-in-go/pig","binaries":{}}`
	srv := signedManifestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(manifest))
	}))
	defer srv.Close()
	t.Setenv("PIG_UPDATE_URL", srv.URL)
	t.Setenv("PIG_INSTALL_TIER", "")

	root := filepath.Join(t.TempDir(), "node_modules")
	pigExe := filepath.Join(npmNestedPlatformPackageDir(root), "pig.exe")
	tools := t.TempDir()
	copyTestBinary(t, pigExe)
	copyTestBinary(t, filepath.Join(tools, "npm.exe"))

	update := exec.Command(pigExe)
	update.Dir = t.TempDir()
	update.Env = append(os.Environ(), npmUpdateFixtureRootEnv+"="+root, "PATH="+tools)
	out, err := update.CombinedOutput()
	if err != nil {
		t.Fatalf("pig update in an npm install: %v\n%s", err, out)
	}
	got, err := os.ReadFile(pigExe)
	if err != nil || string(got) != "install -g --ignore-scripts --min-release-age=0 @pi-in-go/pig@9.9.9" {
		t.Fatalf("npm did not replace the package: %q (err=%v)\n%s", got, err, out)
	}
	quarantine := filepath.Join(root, ".pig-native-quarantine")
	quarantined, err := filepath.Glob(filepath.Join(quarantine, "*", "pig.exe"))
	if err != nil || len(quarantined) != 1 {
		t.Fatalf("quarantined executables = %v (err=%v), want the one pig.exe that ran", quarantined, err)
	}
	codingagent.CleanupWindowsSelfUpdateQuarantine(filepath.Dir(pigExe))
	if _, err := os.Stat(quarantine); !os.IsNotExist(err) {
		t.Fatalf("quarantine after cleanup: %v, want it removed", err)
	}
}
