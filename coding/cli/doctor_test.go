package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctorDetectsAndMigratesLegacySDKImports(t *testing.T) {
	extDir := filepath.Join(t.TempDir(), "my-ext")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goModPath := filepath.Join(extDir, "go.mod")
	mainGoPath := filepath.Join(extDir, "main.go")
	untouchedPath := filepath.Join(extDir, "README.md")

	goModOrig := "module example.com/my-ext\n\ngo 1.26\n\nrequire github.com/MichaelKinsy/PiG/extensions/sdk v0.9.0\n"
	mainGoOrig := "package main\n\nimport (\n\tsdk \"github.com/MichaelKinsy/PiG/extensions/sdk\"\n\t\"github.com/MichaelKinsy/PiG/extensions/sdk/kit\"\n)\n\nvar _ = sdk.API(nil)\nvar _ = kit.Box{}\n"
	readmeOrig := "See github.com/MichaelKinsy/PiG/extensions/sdk\n"

	for path, body := range map[string]string{
		goModPath:     goModOrig,
		mainGoPath:    mainGoOrig,
		untouchedPath: readmeOrig,
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Check mode: reports legacy files and exits 1 without modifying them.
	var out, errBuf bytes.Buffer
	if code := runDoctor([]string{extDir}, &out, &errBuf); code != 1 {
		t.Fatalf("runDoctor check exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "go.mod") || !strings.Contains(out.String(), "main.go") {
		t.Fatalf("check output missing legacy files: %q", out.String())
	}
	if got, _ := os.ReadFile(goModPath); string(got) != goModOrig {
		t.Fatalf("check mode modified go.mod: %q", got)
	}

	// Fix mode: rewrites go.mod and main.go, leaves non-Go files untouched, and exits 0.
	out.Reset()
	errBuf.Reset()
	if code := runDoctor([]string{"--fix", extDir}, &out, &errBuf); code != 0 {
		t.Fatalf("runDoctor --fix exit = %d, want 0 (stdout=%q stderr=%q)", code, out.String(), errBuf.String())
	}
	gotMod, err := os.ReadFile(goModPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gotMod), legacySDKModulePath) || !strings.Contains(string(gotMod), currentSDKModulePath) {
		t.Fatalf("migrated go.mod = %q", gotMod)
	}
	gotMain, err := os.ReadFile(mainGoPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gotMain), legacySDKModulePath) || strings.Count(string(gotMain), currentSDKModulePath) != 2 {
		t.Fatalf("migrated main.go = %q", gotMain)
	}
	if gotReadme, _ := os.ReadFile(untouchedPath); string(gotReadme) != readmeOrig {
		t.Fatalf("README.md should not be modified: %q", gotReadme)
	}

	// Subsequent check mode is clean and exits 0.
	out.Reset()
	errBuf.Reset()
	if code := runDoctor([]string{extDir}, &out, &errBuf); code != 0 {
		t.Fatalf("post-fix runDoctor exit = %d, want 0 (stdout=%q stderr=%q)", code, out.String(), errBuf.String())
	}
}
