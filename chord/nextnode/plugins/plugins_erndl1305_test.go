package plugins

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

// Ports packages/chord/test/node/plugins/watcher.test.ts and plugins.test.ts (ERNDL-1292/1305, D122):
// - changes arriving during a build (file or replaced directory) dirty the plugin once built() reports its files
// - failed builds hold a retry mark while keeping the last successful build's usedBy record
// - markReaders marks plugins that copied a file from a removed plugin directory
// - retry() marks plugins without overwriting a newer dirty mark
func TestWatcherBuildTrackingAndMarkReadersERNDL1305(t *testing.T) {
	f := watched(t)
	root := f.root
	sharedFile := filepath.Join(root, "shared", "api.ts")
	dirA := filepath.Join(root, "a")
	dirShared := filepath.Join(root, "shared")

	t.Run("change during build dirties plugin once built registers the file", func(t *testing.T) {
		var since int
		f.run(func() {
			since = f.watcher.building()
			// File changes before built() declares that @test/a read sharedFile.
			f.watcher.mark(sharedFile)
		})
		f.run(func() {
			if slices.Contains(f.watcher.marks().Dirty, "@test/a") {
				t.Fatal("@test/a marked dirty before built() declared sharedFile")
			}
			facet := model.BuiltFacet{
				Kind:   model.BuiltFacetScript,
				Plugin: "@test/a",
				Facet:  "worker",
				Inputs: []model.BuildInput{{File: filepath.Join(dirA, "worker.ts")}},
				Copied: []string{sharedFile},
			}
			f.watcher.built(&facet, since)
		})
		var dirty []string
		f.run(func() { dirty = f.watcher.marks().Dirty })
		if !slices.Contains(dirty, "@test/a") {
			t.Fatalf("dirty = %v, want @test/a", dirty)
		}
	})

	t.Run("failed build keeps prior usedBy record and sets retry mark", func(t *testing.T) {
		f.forget()
		f.run(func() {
			since := f.watcher.building()
			failed := model.BuiltFacet{
				Kind:   model.BuiltFacetFailed,
				Plugin: "@test/a",
				Facet:  "worker",
				Errors: []string{"syntax error"},
			}
			f.watcher.built(&failed, since)
		})
		var dirty []string
		f.run(func() { dirty = f.watcher.marks().Dirty })
		if !slices.Contains(dirty, "@test/a") {
			t.Fatalf("dirty after failed build = %v, want @test/a", dirty)
		}
		// Clearing dirty and editing sharedFile must still dirty @test/a via kept usedBy.
		f.forget()
		f.run(func() {
			f.watcher.mark(sharedFile)
			dirty = f.watcher.marks().Dirty
		})
		if !slices.Contains(dirty, "@test/a") {
			t.Fatalf("dirty after editing previously-used file = %v, want @test/a", dirty)
		}
	})

	t.Run("markReaders dirties plugins that copied a file from a removed plugin dir", func(t *testing.T) {
		f.forget()
		before := []model.Plugin{
			{Name: "@test/a", Dir: dirA, Layout: model.LayoutDirectory},
			{Name: "@test/shared", Dir: dirShared, Layout: model.LayoutDirectory},
		}
		now := []model.Plugin{
			{Name: "@test/a", Dir: dirA, Layout: model.LayoutDirectory},
		}
		var readers []string
		var dirty []string
		f.run(func() {
			readers = f.watcher.markReaders(before, now)
			dirty = f.watcher.marks().Dirty
		})
		if !slices.Equal(readers, []string{"@test/a"}) {
			t.Fatalf("readers = %v, want [@test/a]", readers)
		}
		if !slices.Contains(dirty, "@test/a") {
			t.Fatalf("dirty = %v, want @test/a", dirty)
		}
	})

	t.Run("markBeneath dirties plugins using files beneath replaced directory", func(t *testing.T) {
		f.forget()
		var dirty []string
		f.run(func() {
			f.watcher.markBeneath(dirShared)
			dirty = f.watcher.marks().Dirty
		})
		if !slices.Contains(dirty, "@test/a") {
			t.Fatalf("dirty after markBeneath = %v, want @test/a", dirty)
		}
	})

	t.Run("retry gives dirty mark without overwriting newer generation", func(t *testing.T) {
		f.forget()
		var gen1, gen2 int
		f.run(func() {
			f.watcher.retry([]string{"@test/a"})
			gen1 = f.watcher.dirty["@test/a"]
			f.watcher.retry([]string{"@test/a"})
			gen2 = f.watcher.dirty["@test/a"]
		})
		if gen1 == 0 || gen2 != gen1 {
			t.Fatalf("retry generations = (%d, %d), want nonzero and unchanged", gen1, gen2)
		}
	})
}

// Verifies Plugins.Apply leaves out superseded facets and keeps the plugin dirty (ERNDL-1292/1305, D122).
func TestPluginsApplySkipsSupersededFacetERNDL1305(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	pluginDir := filepath.Join(root, "alpha")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{"name":"@test/alpha"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "server.ts"), []byte(`export default {}`), 0o644); err != nil {
		t.Fatal(err)
	}
	buildCount := 0
	p := CreatePlugins(PluginsOptions{
		Roots: []model.PluginRoot{{Path: root}},
		Kinds: []KindEntry{{Name: "server", Definition: KindDefinition{Platform: "node"}}},
		Build: func(plugin model.Plugin, kind string, _ model.BuildOptions, _ context.Context) (model.BuiltFacet, error) {
			buildCount++
			return model.BuiltFacet{
				Kind:   model.BuiltFacetScript,
				Plugin: plugin.Name,
				Facet:  kind,
				Source: "v" + string(rune('0'+buildCount)),
				Digest: "d" + string(rune('0'+buildCount)),
			}, nil
		},
	}, ctx)
	defer p.Close()

	// Build initial scripts so server set exists.
	if _, err := p.Scripts("server", ctx); err != nil {
		t.Fatal(err)
	}
	// Mark alpha dirty.
	p.section(func() { p.watcher.retry([]string{"@test/alpha"}) })

	var shippedCount int
	step := RolloutStep{
		Name:  "server",
		Kinds: []string{"server"},
		Reload: func(built *Built, _ map[string][]PluginScript, _ context.Context) (StepResult, error) {
			shippedCount = len(built.Facets)
			return StepResult{Hosts: []RolloutHost{{Kind: RolloutReloaded, Host: "server"}}}, nil
		},
	}

	// Simulate a newer build superseding the apply's build between Build() and Rollout().
	p.applyBuild = func(names []string, c context.Context) (*Built, error) {
		b, err := p.Build(names, c)
		if err != nil {
			return nil, err
		}
		// Trigger a newer build of the same facet so b's facet is superseded.
		if _, err := p.Build([]string{"@test/alpha"}, c); err != nil {
			return nil, err
		}
		return b, nil
	}

	res, err := p.Apply([]RolloutStep{step}, ctx)
	if err != nil || res.Stopped != nil {
		t.Fatalf("Apply err=%v stopped=%+v", err, res.Stopped)
	}
	if shippedCount != 0 {
		t.Fatalf("shipped superseded facets = %d, want 0", shippedCount)
	}
	if !slices.Contains(p.Marks().Dirty, "@test/alpha") {
		t.Fatalf("dirty = %v, want @test/alpha kept dirty after superseded facet", p.Marks().Dirty)
	}
}
