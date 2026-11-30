// SPDX-License-Identifier: MIT
package ciimages

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNightlyReleaseWorkflowSafety enforces the supply-chain and Go-module
// invariants of .github/workflows/nightly-release.yml (#565):
//   - top-level token permissions stay contents: read
//   - contents: write appears only in the publish job
//   - publishes a rolling non-semver `nightly` pre-release (--prerelease,
//     --latest=false), never a vX.Y.Z tag or extensions/sdk/v* module tag
//   - combines verified SHA256SUMS via automation/release/combine-checksums.py
func TestNightlyReleaseWorkflowSafety(t *testing.T) {
	root := repoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "nightly-release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(data)

	// REUSE-IgnoreStart
	if !strings.HasPrefix(workflow, "# SPDX-License-Identifier: MIT\n") {
		t.Fatal("nightly-release.yml lost its SPDX header")
	}
	// REUSE-IgnoreEnd
	if !regexp.MustCompile(`(?m)^permissions:\n  contents: read\n`).MatchString(workflow) {
		t.Fatal("nightly-release.yml top-level permissions must stay contents: read")
	}
	if got := strings.Count(workflow, "contents: write"); got != 1 {
		t.Fatalf(`"contents: write" appears %d times, want 1 (publish job only)`, got)
	}
	for _, want := range []string{
		"automation/release/combine-checksums.py release",
		"gh release create nightly release/*",
		"--prerelease",
		"--latest=false",
		"needs: [plan, binary, smoke]",
	} {
		if !strings.Contains(workflow, want) {
			t.Errorf("nightly-release.yml missing %q", want)
		}
	}
	for _, forbid := range []string{
		"extensions/sdk/v",
		"gh release create \"v",
		"npm publish",
	} {
		if strings.Contains(workflow, forbid) {
			t.Errorf("nightly-release.yml must not contain %q", forbid)
		}
	}
}
