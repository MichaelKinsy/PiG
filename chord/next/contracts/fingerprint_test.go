package contracts_test

import (
	"testing"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

// pi: packages/chord/src/contracts/fingerprint.ts
func TestFingerprintStability(t *testing.T) {
	c1 := remote(t, "fp", 1, props(contracts.Prop("id", contracts.Str())),
		rstate(contracts.StateEntry("a", contracts.Str()), contracts.StateEntry("b", contracts.Int())),
	)
	c2 := remote(t, "fp", 1, props(contracts.Prop("id", contracts.Str())),
		rstate(contracts.StateEntry("b", contracts.Int()), contracts.StateEntry("a", contracts.Str())),
	)
	if c1.Fingerprint != c2.Fingerprint {
		t.Fatalf("member order changed fingerprint: %s vs %s", c1.Fingerprint, c2.Fingerprint)
	}
	c3, err := contracts.Remote("fp", contracts.RemoteDeclaration{
		Version:     1,
		Params:      props(contracts.Prop("id", contracts.Str())),
		HostAddress: serverAddress,
		State:       rstate(contracts.StateEntry("a", contracts.Str()), contracts.StateEntry("b", contracts.Int())),
		Ticks:       []contracts.TickEntry{contracts.Tick("readA", contracts.TickDeclaration{Gives: []string{"a"}})},
	})
	wantNoError(t, err)
	if c1.Fingerprint == c3.Fingerprint {
		t.Fatal("ticks should change fingerprint")
	}
}
