package plugins

import (
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/build"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

func TestPluginRuntimeRunsERNDL1296(t *testing.T) {
	root := t.TempDir()
	rt := NewPluginRuntime()

	// Unloaded host is refused.
	if _, err := rt.Runs(nil); err == nil || !strings.Contains(err.Error(), "plugins.runs: the host was not loaded by this runtime") {
		t.Fatalf("Runs(nil) = %v, want not-loaded error", err)
	}

	pcItemPlugin(t, root, "a", "a1")
	pcItemPlugin(t, root, "b", "b1")
	disc, err := model.DiscoverPlugins([]model.PluginRoot{{Path: root}}, model.DiscoveryOptions{Kinds: []string{"worker"}}, background)
	if err != nil {
		t.Fatalf("DiscoverPlugins: %v", err)
	}
	byName := map[string]model.Plugin{}
	for _, p := range disc.Plugins {
		byName[p.Name] = p
	}
	buildOne := func(p model.Plugin) PluginScript {
		built, err := build.BuildFacet(p, "worker", model.BuildOptions{
			Platform:     model.PlatformNode,
			HostPackages: pcHostPackages,
		}, background)
		if err != nil {
			t.Fatalf("BuildFacet(%s): %v", p.Name, err)
		}
		if built.Kind != model.BuiltFacetScript {
			t.Fatalf("BuildFacet(%s) failed: %v", p.Name, built.Errors)
		}
		return PluginScript{Plugin: p, Built: built}
	}
	scriptA := buildOne(byName["@test/a"])
	scriptB := buildOne(byName["@test/b"])
	failedC := PluginScript{
		Plugin: model.Plugin{Name: "@test/c", Dir: filepath.Join(root, "c"), Root: root, Layout: model.LayoutDirectory},
		Built:  model.BuiltFacet{Kind: model.BuiltFacetFailed, Plugin: "@test/c", Facet: "worker", Errors: []string{"syntax error"}},
	}

	h, report, err := rt.Load(RuntimeLoad{
		Kind:    "worker",
		Scripts: []PluginScript{scriptA, failedC},
		Peer:    serverPrincipal,
	}, background)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer func() { _ = h.Close(background) }()
	if len(report.Failed) != 1 {
		t.Fatalf("load failed = %+v, want 1", report.Failed)
	}

	got, err := rt.Runs(h)
	if err != nil {
		t.Fatalf("Runs after load: %v", err)
	}
	want := map[string]string{"@test/a": scriptA.Built.Digest}
	if !maps.Equal(got, want) {
		t.Fatalf("Runs after load = %v, want %v", got, want)
	}
	// Mutating the returned map does not affect runtime state.
	got["@test/a"] = "mutated"
	got2, err := rt.Runs(h)
	if err != nil || !maps.Equal(got2, want) {
		t.Fatalf("Runs second call = %v (%v), want %v", got2, err, want)
	}

	// Reload replacing @test/a with a failed build keeps @test/a's loaded digest, adds @test/b.
	failedA := PluginScript{
		Plugin: scriptA.Plugin,
		Built:  model.BuiltFacet{Kind: model.BuiltFacetFailed, Plugin: "@test/a", Facet: "worker", Errors: []string{"broken"}},
	}
	if _, err := rt.Reload(h, []PluginScript{failedA, scriptB}, background); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	got3, err := rt.Runs(h)
	if err != nil {
		t.Fatalf("Runs after reload: %v", err)
	}
	want3 := map[string]string{"@test/a": scriptA.Built.Digest, "@test/b": scriptB.Built.Digest}
	if !maps.Equal(got3, want3) {
		t.Fatalf("Runs after reload = %v, want %v", got3, want3)
	}

	// Another runtime rejects h.
	other := NewPluginRuntime()
	if _, err := other.Runs(h); err == nil || !strings.Contains(err.Error(), "plugins.runs: the host was not loaded by this runtime") {
		t.Fatalf("other.Runs(h) = %v, want not-loaded error", err)
	}
}
