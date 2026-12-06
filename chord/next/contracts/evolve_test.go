package contracts_test

import (
	"testing"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

func TestEvolveRemoteAndTicks(t *testing.T) {
	v1, err := contracts.Remote("ev", contracts.RemoteDeclaration{
		Version:     1,
		Params:      props(),
		HostAddress: serverAddress,
		State:       rstate(contracts.StateEntry("a", contracts.Str())),
		Methods:     []contracts.RemoteMethodEntry{contracts.Meth("m", contracts.NewMethod(contracts.Str()))},
		Ticks:       []contracts.TickEntry{contracts.Tick("edit", contracts.TickDeclaration{Gives: []string{"m"}})},
	})
	wantNoError(t, err)
	v2, err := contracts.Evolve(v1, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
		return e.State("a", contracts.Int()).
			AddState("b", contracts.Bool()).
			AddTick("seeB", contracts.TickDeclaration{Gives: []string{"b"}}).
			RemoveMethod("m")
	})
	wantNoError(t, err)
	if v2.Version != 2 || v2.Fingerprint == v1.Fingerprint {
		t.Fatalf("v2 = %+v", v2)
	}
	// Re-adding removed given method as plain (no tick gives it) is refused
	_, err = contracts.Evolve(v2, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
		return e.AddMethod("m", contracts.Str(), contracts.Nul())
	})
	wantError(t, err, "whether a member is given never changes across a history")
}
