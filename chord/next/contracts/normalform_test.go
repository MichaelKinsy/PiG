package contracts_test

import (
	"testing"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

func TestNormalFormMatchesFingerprint(t *testing.T) {
	c, err := contracts.Remote("n", contracts.RemoteDeclaration{
		Version:     1,
		Params:      props(contracts.Prop("id", contracts.Str())),
		HostAddress: serverAddress,
		State:       rstate(contracts.StateEntry("a", contracts.Str()), contracts.StateEntry("b", contracts.Int())),
		Ticks:       []contracts.TickEntry{contracts.Tick("seeB", contracts.TickDeclaration{Gives: []string{"b"}})},
	})
	wantNoError(t, err)
	data := dataOf(t, c)
	current := data.Versions[len(data.Versions)-1]
	normal := contracts.NormalForm(data.Kind, data.Params, current.Members, current.Ticks)
	fp := must(contracts.FingerprintOf(normal))
	if fp != c.Fingerprint {
		t.Fatalf("FingerprintOf(NormalForm) = %s, want %s", fp, c.Fingerprint)
	}
}
