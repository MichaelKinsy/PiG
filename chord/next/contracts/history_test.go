package contracts_test

import (
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

// pi: packages/chord/src/contracts/history.ts
func TestTicksAndMessageData(t *testing.T) {
	label := contracts.MessageData{Namespace: "app", Key: "export", Params: []any{}}
	if !contracts.IsMessageData(label) {
		t.Fatal("valid MessageData refused")
	}
	if contracts.IsMessageData(contracts.MessageData{Namespace: "app", Key: "x", Params: nil}) {
		t.Fatal("nil Params should be refused")
	}

	c, err := contracts.Remote("notes", contracts.RemoteDeclaration{
		Version:     1,
		Params:      contracts.Params{contracts.Prop("id", contracts.Str())},
		HostAddress: serverAddress,
		Admission:   new(contracts.Obj(contracts.Prop("role", contracts.Str()))),
		State: []contracts.RemoteStateEntry{
			contracts.StateEntry("title", contracts.Str()),
			contracts.StateEntry("draft", contracts.Str()),
		},
		Methods: []contracts.RemoteMethodEntry{
			contracts.Meth("add", contracts.NewMethod(contracts.Str())),
		},
		Events: []contracts.RemoteEventEntry{
			contracts.EventEntry("ping", contracts.Str()),
		},
		Ticks: []contracts.TickEntry{
			contracts.Tick("edit", contracts.TickDeclaration{Gives: []string{"draft", "add", "ping"}}),
			contracts.Tick("export", contracts.TickDeclaration{Label: &label}),
		},
	})
	if err != nil {
		t.Fatalf("Remote failed: %v", err)
	}
	v, err := contracts.CurrentVersion(c)
	if err != nil {
		t.Fatalf("CurrentVersion: %v", err)
	}
	wantGrants := []string{"add", "draft", "edit", "export", "ping"}
	if !slices.Equal(v.Grants, wantGrants) {
		t.Fatalf("Grants = %v, want %v", v.Grants, wantGrants)
	}
	idx := contracts.GrantIndexes(c, 1, map[string]bool{"draft": true, "export": true})
	if !slices.Equal(idx, []int{1, 3}) {
		t.Fatalf("GrantIndexes = %v, want [1 3]", idx)
	}
	gm := contracts.GrantedMembers(v, map[string]bool{"draft": true})
	if !gm.State.Has("title") || !gm.State.Has("draft") || gm.Methods.Has("add") || gm.Events.Has("ping") {
		t.Fatalf("GrantedMembers filtered wrongly: state=%v methods=%v events=%v", gm.State.Keys(), gm.Methods.Keys(), gm.Events.Keys())
	}

	// Label changes must not change fingerprint
	otherLabel := contracts.MessageData{Namespace: "other", Key: "different", Params: []any{"x"}}
	c2, err := contracts.Remote("notes", contracts.RemoteDeclaration{
		Version:     1,
		Params:      contracts.Params{contracts.Prop("id", contracts.Str())},
		HostAddress: serverAddress,
		Admission:   new(contracts.Obj(contracts.Prop("role", contracts.Str()))),
		State: []contracts.RemoteStateEntry{
			contracts.StateEntry("title", contracts.Str()),
			contracts.StateEntry("draft", contracts.Str()),
		},
		Methods: []contracts.RemoteMethodEntry{
			contracts.Meth("add", contracts.NewMethod(contracts.Str())),
		},
		Events: []contracts.RemoteEventEntry{
			contracts.EventEntry("ping", contracts.Str()),
		},
		Ticks: []contracts.TickEntry{
			contracts.Tick("edit", contracts.TickDeclaration{Gives: []string{"draft", "add", "ping"}}),
			contracts.Tick("export", contracts.TickDeclaration{Label: &otherLabel}),
		},
	})
	if err != nil {
		t.Fatalf("Remote 2 failed: %v", err)
	}
	if c.Fingerprint != c2.Fingerprint {
		t.Fatalf("tick label changed fingerprint: %s vs %s", c.Fingerprint, c2.Fingerprint)
	}

	// Admission schema with "granted" field is refused
	_, err = contracts.Remote("bad", contracts.RemoteDeclaration{
		Version:     1,
		Params:      contracts.Params{},
		HostAddress: serverAddress,
		Admission:   new(contracts.Obj(contracts.Prop("granted", contracts.Str()))),
	})
	wantError(t, err, `"granted" is Chord's`)
	_ = delta.JsonObjectOf
}
