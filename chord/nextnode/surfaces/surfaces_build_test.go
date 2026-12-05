package surfaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/host"
	next "github.com/MichaelKinsy/PiG/chord/next/surfaces"
	"github.com/MichaelKinsy/PiG/chord/nextnode/http"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/build"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

// Ports packages/chord/test/node/surfaces/surface-build.test.ts (Pi 284e63d9): a surface's build (surface-build.ts; owner decision
// "A" on startup cost): one build shared by every waiter, the scripts object's empty set before it, a rollout step's wait bounded by
// its context while the build goes on, and a failed build answering 503 and failing its step.

// buildFixture is a loaded server with the web surface's build of an entry (its scripts object served).
type buildFixture struct {
	t        *testing.T
	server   host.Host
	plugins  *plugins.Plugins
	building *surfaceBuild
}

func newBuildFixture(t *testing.T, entry string) *buildFixture {
	t.Helper()
	root := filepath.Join(t.TempDir(), "plugins")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	kind, err := contracts.NewHostKind("server")
	if err != nil {
		t.Fatal(err)
	}
	address := kind.Address(nil)
	server, err := host.CreateHost(host.HostOptions{Address: &address, Principal: delta.JsonObjectOf("kind", "server"), OnError: func(host.HostError) {}})
	if err != nil {
		t.Fatal(err)
	}
	created := plugins.CreatePlugins(plugins.PluginsOptions{
		Build: build.BuildFacet, Roots: []model.PluginRoot{{Path: root}}, Kinds: []plugins.KindEntry{{Name: "web", Definition: plugins.KindDefinition{Platform: model.PlatformBrowser}}},
	}, chordctx.Background())
	building := newSurfaceBuild(PlatformBrowser, WebPrefix, surfaceBuildOptions{kind: "web", entry: entry, plugins: created}, chordctx.Background())
	report, err := server.Load([]host.HostFacet{{Name: "chord.web", Facet: ScriptsFacet(Web, building.source.Attach)}}, chordctx.Background())
	if err != nil || len(report.Failed) != 0 {
		t.Fatalf("load = %+v, %v", report.Failed, err)
	}
	t.Cleanup(func() {
		_ = server.Close(chordctx.Background())
		created.Close()
	})
	return &buildFixture{t: t, server: server, plugins: created, building: building}
}

// entryIn writes main.ts with text in a new directory: its path.
func entryIn(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.ts")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOneSharedBuildBuildsOnceForEveryWaiterTheScriptsObjectShowsAnEmptySetBeforeTheFirstSetAfter(t *testing.T) {
	f := newBuildFixture(t, entryIn(t, "globalThis.started = true;\n"))
	scripts, err := f.server.Get(chordctx.Background(), next.WebScripts, delta.NewJsonObject(0), host.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer scripts.Release()
	currentState := func() next.ScriptsState {
		value, err := scripts.Member("scripts").Value()
		if err != nil {
			t.Fatal(err)
		}
		return next.ScriptsStateOf(value)
	}
	current := func() next.ScriptSet {
		st := currentState()
		if st.Kind != next.ScriptsStateBuilt {
			t.Fatalf("scripts state = %+v, want built", st)
		}
		return st.Set
	}
	if st := currentState(); st.Kind != next.ScriptsStateBuilding {
		t.Fatalf("state before the build = %+v, want building", st)
	}
	if f.building.built() != nil {
		t.Fatal("built before anything built it")
	}
	var wg sync.WaitGroup
	var first, second SurfaceBuilt
	wg.Go(func() { first = f.building.build() })
	wg.Go(func() { second = f.building.build() })
	wg.Wait()
	if first.Kind != SurfaceBuiltKindBuilt {
		t.Fatalf("kind = %q, want built", first.Kind)
	}
	if first.Error != nil || second.Base != first.Base || len(second.Inputs) != len(first.Inputs) {
		t.Fatalf("builds = %+v, %+v, want one", first, second)
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(first.Base) {
		t.Fatalf("base = %q, want 16 hex characters", first.Base)
	}
	if got := f.building.built(); got == nil || got.Base != first.Base {
		t.Fatalf("built = %+v, want the build's outcome", got)
	}
	deadline := time.Now().Add(10 * time.Second)
	for current().Base != first.Base {
		if time.Now().After(deadline) {
			t.Fatalf("the scripts object shows %q, want the base %q", current().Base, first.Base)
		}
		time.Sleep(10 * time.Millisecond)
	}
	response, err := f.building.file(WebPrefix+"base."+first.Base+".js", context.Background())
	if err != nil || response.Kind == http.KindError {
		t.Fatalf("file = %+v, %v", response, err)
	}
}

func TestAFailedBuildAnswers503ForTheSurfacesFilesAndFailsItsStepsHost(t *testing.T) {
	f := newBuildFixture(t, entryIn(t, "export const broken = ;\n"))
	response, err := f.building.file(WebPrefix+"base.0.js", context.Background())
	if err != nil || response.Kind != http.KindError || response.Status != 503 {
		t.Fatalf("file = %+v, %v, want 503", response, err)
	}
	if outcome := f.building.build(); outcome.Kind != SurfaceBuiltKindFailed || outcome.Error == nil || !strings.Contains(outcome.Error.Error(), `Unexpected ";"`) {
		t.Fatalf("build = %+v, want esbuild's error", outcome)
	}
	built, err := f.plugins.Build(nil, chordctx.Background())
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.building.step("web").Reload(built, map[string][]plugins.PluginScript{}, chordctx.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Hosts) != 1 || result.Hosts[0].Kind != plugins.RolloutFailed || result.Hosts[0].Host != "web" || result.Hosts[0].Error == nil || !strings.Contains(result.Hosts[0].Error.Error(), `Unexpected ";"`) {
		t.Fatalf("hosts = %+v, want the web host failed with esbuild's error", result.Hosts)
	}
}

// A failed build is the surface's outcome for good: every later request and build answers it (503, the same error); nothing
// rebuilds (Pi's #ready stores the failed outcome).
func TestAFailedBuildStaysFailedEveryLaterRequestAnswers503AndNothingRebuilds(t *testing.T) {
	entry := entryIn(t, "export const broken = ;\n")
	f := newBuildFixture(t, entry)
	first := f.building.build()
	if first.Error == nil {
		t.Fatal("the build of a broken entry succeeded")
	}
	if err := os.WriteFile(entry, []byte("globalThis.fixed = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		response, err := f.building.file(WebPrefix+"base.0.js", context.Background())
		if err != nil || response.Kind != http.KindError || response.Status != 503 {
			t.Fatalf("file = %+v, %v, want 503", response, err)
		}
		if parts, err := f.building.parts(context.Background()); parts != nil || err != nil {
			t.Fatalf("parts = %+v, %v, want none", parts, err)
		}
		if again := f.building.build(); again.Error == nil || again.Error.Error() != first.Error.Error() {
			t.Fatalf("build = %+v, want the first failure %v", again, first.Error)
		}
		if got := f.building.built(); got == nil || got.Error == nil {
			t.Fatalf("built = %+v, want the failed outcome", got)
		}
	}
}

// Forced Go difference (Pi's `#close` leaves the build's Promise unawaited): a surface that closed before its build started never
// starts one; every waiter gets the failed outcome (503) at once, with no goroutine.
func TestASurfaceClosedBeforeItsBuildStartedNeverStartsOneItsWaitersAnswer503(t *testing.T) {
	f := newBuildFixture(t, entryIn(t, "globalThis.started = true;\n"))
	f.building.close()
	if err := f.building.wait(context.Background()); err != nil {
		t.Fatalf("wait = %v, want nil: no build was started", err)
	}
	outcome := f.building.build()
	if outcome.Kind != SurfaceBuiltKindFailed || !errors.Is(outcome.Error, errClosed) {
		t.Fatalf("build = %+v, want the closed surface's failure", outcome)
	}
	response, err := f.building.file(WebPrefix+"base.0.js", context.Background())
	if err != nil || response.Kind != http.KindError || response.Status != 503 {
		t.Fatalf("file = %+v, %v, want 503", response, err)
	}
	f.building.close()
	if err := f.building.wait(context.Background()); err != nil {
		t.Fatalf("wait after the failed outcome = %v, want nil", err)
	}
}
