package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/ownerfile"
)

// writeOwnerOnlyFile writes content to path with owner-only permissions —
// mode 0600 on POSIX, a protected DACL on Windows (D68) — the way the
// installer writes the transport-CA sidecar these tests read. Plain
// os.WriteFile cannot be owner-only on Windows: mode bits do not exist
// there, so the file would inherit the directory's DACL and
// readUpdateTransportCA would refuse it.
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

func signedManifestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	t.Setenv("PIG_UPDATE_ALLOW_LOOPBACK_HTTP", "1")
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	trustPath := filepath.Join(t.TempDir(), "update-trust.pem")
	if err := os.WriteFile(trustPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: encoded}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIG_UPDATE_TRUST_ROOT", trustPath)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		response := recorder.Result()
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Errorf("read manifest response: %v", err)
			return
		}
		for key, values := range response.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.Header().Set(codingagent.UpdateSignatureHeader, base64.StdEncoding.EncodeToString(ed25519.Sign(privateKey, body)))
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(body)
	}))
}

// upToDateManifest serves a manifest whose version is not newer than the
// running test binary's selfUpdateVersion().
func upToDateManifest(t *testing.T) *httptest.Server {
	t.Helper()
	ver := selfUpdateVersion()
	body := `{"version":"` + ver + `","packageName":"@pi-in-go/pig","binaries":{"` + codingagent.PlatformKey() + `":{"url":"u","sha256":"s"}}}`
	return signedManifestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
}

// newerManifest serves a manifest with a newer version and a real downloadable
// payload whose checksum verifies.
func newerManifest(t *testing.T, payload []byte) (*httptest.Server, *httptest.Server) {
	t.Helper()
	sum := sha256.Sum256(payload)
	binSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}))
	manifest := `{"version":"9.9.9","packageName":"@pi-in-go/pig","binaries":{"` + codingagent.PlatformKey() + `":{"url":"` + binSrv.URL + `","sha256":"` + hex.EncodeToString(sum[:]) + `"}}}`
	manSrv := signedManifestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(manifest))
	}))
	return manSrv, binSrv
}

func seedRunningStandaloneReceipt(t *testing.T, source string) {
	t.Helper()
	t.Setenv("PIG_HOME", t.TempDir())
	t.Setenv("PIG_UPDATE_URL", source)
	originalVersion := codingagent.InstalledPigVersion
	t.Cleanup(func() { codingagent.InstalledPigVersion = originalVersion })
	codingagent.InstalledPigVersion = PigVersion
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if err := codingagent.WriteStandaloneReceipt(exe, PigVersion, source); err != nil {
		t.Fatalf("write standalone receipt: %v", err)
	}
}

// standaloneUpdateFixtureEnv makes a copy of this test binary the program a
// Windows standalone-update test spawns: "update" runs `pig update` against
// its own image as cmd/pig dispatches it, and "cleanup" runs the startup
// cleanup that removes a previous update's renamed-aside image.
const standaloneUpdateFixtureEnv = "PIG_TEST_STANDALONE_SELF_UPDATE"

// runStandaloneUpdateFixture runs the mode the spawned fixture was named for.
// It reports false for any other mode.
func runStandaloneUpdateFixture(mode string) (int, bool) {
	switch mode {
	case "update":
		// cmd/pig publishes the release identity before dispatch (main.go).
		codingagent.InstalledPigVersion = PigVersion
		return runSelfUpdate(false), true
	case "cleanup":
		codingagent.CleanupWindowsStandaloneUpdateBackups()
		return 0, true
	}
	return 0, false
}
