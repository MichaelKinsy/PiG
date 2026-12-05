package plugins

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/build"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

// Ports ERNDL-1294 (D172/D191/D207/D210):
// - Plugins.ChangedBase and Plugins.Apply return RestartNeeded with changed/removed/new base files after sweeping
// - Plugins.Apply sweeps tracked files so silent saves count even without fsnotify events
// - Installed roots are listed once and never re-discovered or watched
func TestPluginsERNDL1294ChangedBaseSweepAndInstalledRoot(t *testing.T) {
	baseDir := t.TempDir()
	baseFile := filepath.Join(baseDir, "server.ts")
	if err := os.WriteFile(baseFile, []byte("export const v = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sourceRoot := t.TempDir()
	installedRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(installedRoot, "builtin.server.ts"), []byte("export default () => {};\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := CreatePlugins(PluginsOptions{
		Build: build.BuildFacet,
		Roots: []model.PluginRoot{
			{Path: installedRoot, Required: true, Installed: true},
			{Path: sourceRoot},
		},
		Kinds: []KindEntry{{Name: "server", Definition: KindDefinition{Platform: model.PlatformNode}}},
		Base:  []string{baseDir},
	}, chordctx.Background())
	defer p.Close()

	ctx := chordctx.Background()
	// Initial apply discovers installed root once and reports no changed base files.
	first, err := p.Apply(nil, ctx)
	if err != nil {
		t.Fatalf("initial Apply: %v", err)
	}
	if len(first.RestartNeeded) != 0 {
		t.Fatalf("initial RestartNeeded = %v, want empty", first.RestartNeeded)
	}
	if got := p.Discovery().Plugins; len(got) != 1 || got[0].Name != "builtin" {
		t.Fatalf("initial discovery = %+v, want [builtin]", got)
	}

	// Mutate installed root on disk: because Installed=true, subsequent Build/Apply keeps its cached listing (D210).
	if err := os.WriteFile(filepath.Join(installedRoot, "extra.server.ts"), []byte("export default () => {};\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Edit baseFile and add a new source file in baseDir: Apply's sweep + ChangedBase must report both.
	if err := os.WriteFile(baseFile, []byte("export const v = 2;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	addedBase := filepath.Join(baseDir, "added.ts")
	if err := os.WriteFile(addedBase, []byte("export const extra = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := p.ChangedBase(ctx)
	if err != nil {
		t.Fatalf("ChangedBase: %v", err)
	}
	realBase, _ := model.Realpath(baseFile)
	realAdded, _ := model.Realpath(addedBase)
	want := []string{realAdded, realBase}
	slices.SortFunc(want, model.CompareUTF16)
	if !slices.Equal(changed, want) {
		t.Fatalf("ChangedBase = %v, want %v", changed, want)
	}

	second, err := p.Apply(nil, ctx)
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if !slices.Equal(second.RestartNeeded, want) {
		t.Fatalf("Apply.RestartNeeded = %v, want %v", second.RestartNeeded, want)
	}
	if got := p.Discovery().Plugins; len(got) != 1 || got[0].Name != "builtin" {
		t.Fatalf("installed root should not be re-discovered: got %+v", got)
	}
}
