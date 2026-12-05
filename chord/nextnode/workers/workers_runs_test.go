package workers

import (
	"testing"

	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

// Ports packages/chord/test/node/workers/runs.test.ts (ERNDL-1309).
func TestWorkerRunComparisonsERNDL1309(t *testing.T) {
	okA := plugins.PluginScript{
		Plugin: model.Plugin{Name: "@test/a"},
		Built:  model.BuiltFacet{Kind: model.BuiltFacetScript, Plugin: "@test/a", Facet: "worker", Digest: "d1", Source: "1"},
	}
	okA2 := plugins.PluginScript{
		Plugin: model.Plugin{Name: "@test/a"},
		Built:  model.BuiltFacet{Kind: model.BuiltFacetScript, Plugin: "@test/a", Facet: "worker", Digest: "d2", Source: "2"},
	}
	failB := plugins.PluginScript{
		Plugin: model.Plugin{Name: "@test/b"},
		Built:  model.BuiltFacet{Kind: model.BuiltFacetFailed, Plugin: "@test/b", Facet: "worker", Errors: []string{"boom"}},
	}
	failB2 := plugins.PluginScript{
		Plugin: model.Plugin{Name: "@test/b"},
		Built:  model.BuiltFacet{Kind: model.BuiltFacetFailed, Plugin: "@test/b", Facet: "worker", Errors: []string{"other"}},
	}

	start := StartSetOf([]plugins.PluginScript{okA, failB})
	if !SameStart(start, []plugins.PluginScript{okA, failB}) {
		t.Fatal("SameStart = false for identical start set")
	}
	if SameStart(start, []plugins.PluginScript{okA2, failB}) {
		t.Fatal("SameStart = true when script digest changed")
	}
	if SameStart(start, []plugins.PluginScript{okA, failB2}) {
		t.Fatal("SameStart = true when failed build changed")
	}
	if SameStart(start, []plugins.PluginScript{okA}) {
		t.Fatal("SameStart = true when plugin count changed")
	}

	if !RunsAll(Runs{"@test/a": "d1"}, []plugins.PluginScript{okA}) {
		t.Fatal("RunsAll = false for matching script set")
	}
	if RunsAll(Runs{"@test/a": "d1"}, []plugins.PluginScript{okA, failB}) {
		t.Fatal("RunsAll = true when set includes a failed build")
	}
	if RunsAll(Runs{"@test/a": "d1"}, []plugins.PluginScript{okA2}) {
		t.Fatal("RunsAll = true for mismatched digest")
	}
}
