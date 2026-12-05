package model

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Ports packages/chord/test/node/plugins/discover.test.ts (ERNDL-1292/1305):
// overlapping plugins across roots (inner inside outer, outer around inner) are reported as problems so every path has one owner.
func TestDiscoverPluginsRejectsOverlappingRootsERNDL1305(t *testing.T) {
	base := t.TempDir()
	outerRoot := filepath.Join(base, "outer-root")
	outerDir := filepath.Join(outerRoot, "outer")
	innerRoot := filepath.Join(outerDir, "sub")
	innerDir := filepath.Join(innerRoot, "inner")

	for _, dir := range []string{outerDir, innerDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outerDir, "package.json"), []byte(`{"name":"@test/outer"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outerDir, "server.ts"), []byte(`export default {}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(innerDir, "package.json"), []byte(`{"name":"@test/inner"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(innerDir, "server.ts"), []byte(`export default {}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Outer first, inner second: outer wins, inner is reported as overlapping.
	disc, err := DiscoverPlugins([]PluginRoot{{Path: outerRoot}, {Path: innerRoot}}, DiscoveryOptions{Kinds: []string{"server"}}, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(disc.Plugins) != 1 || disc.Plugins[0].Name != "@test/outer" {
		t.Fatalf("plugins = %+v, want only @test/outer", disc.Plugins)
	}
	if len(disc.Problems) != 1 || !strings.Contains(disc.Problems[0].Error, "overlaps plugin") {
		t.Fatalf("problems = %+v, want overlap problem", disc.Problems)
	}

	// Inner first, outer second: inner wins, outer is reported as overlapping.
	disc2, err := DiscoverPlugins([]PluginRoot{{Path: innerRoot}, {Path: outerRoot}}, DiscoveryOptions{Kinds: []string{"server"}}, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(disc2.Plugins) != 1 || disc2.Plugins[0].Name != "@test/inner" {
		t.Fatalf("plugins = %+v, want only @test/inner", disc2.Plugins)
	}
	if len(disc2.Problems) != 1 || !strings.Contains(disc2.Problems[0].Error, "overlaps plugin") {
		t.Fatalf("problems = %+v, want overlap problem", disc2.Problems)
	}
}
