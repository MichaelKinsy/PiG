package surfaces

import (
	"context"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/host"
	next "github.com/MichaelKinsy/PiG/chord/next/surfaces"
)

// A facet for a surface that is neither the web nor the terminal fails its load naming the surface.
func TestScriptsFacetRefusesAnUnknownSurface(t *testing.T) {
	kind, err := contracts.NewHostKind("server")
	if err != nil {
		t.Fatal(err)
	}
	address := kind.Address(nil)
	server, err := host.CreateHost(host.HostOptions{Address: &address, Principal: delta.JsonObjectOf("kind", "server"), OnError: func(host.HostError) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close(context.Background()) }()
	src := NewScriptsSource(next.ScriptsState{Kind: next.ScriptsStateBuilding})
	facet := ScriptsFacet("desktop", src.Attach)
	report, err := server.Load([]host.HostFacet{{Name: "chord.desktop", Facet: facet}}, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failed) != 1 || !strings.Contains(report.Failed[0].Error.Error(), `unknown surface "desktop"`) {
		t.Fatalf("failed = %+v", report.Failed)
	}
}
