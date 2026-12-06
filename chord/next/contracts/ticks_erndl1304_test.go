package contracts_test

import (
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

// Ports packages/chord/test/contracts/ticks.test.ts and packages/chord/test/contracts/images.test.ts (ERNDL-1304, D149/D153).
func TestTicksERNDL1304(t *testing.T) {
	label := contracts.MessageData{Namespace: "app", Key: "write", Params: []any{}}
	notes, err := contracts.Remote("app.notes", contracts.RemoteDeclaration{
		Version:     1,
		Params:      contracts.Params{contracts.Prop("id", contracts.Str())},
		HostAddress: serverAddress,
		State: []contracts.RemoteStateEntry{
			contracts.StateEntry("title", contracts.Str()),
			contracts.StateEntry("draft", contracts.Str()),
		},
		Methods: []contracts.RemoteMethodEntry{
			contracts.Meth("add", contracts.NewMethod(contracts.Str())),
			contracts.Meth("del", contracts.NewMethod(contracts.Str())),
		},
		Ticks: []contracts.TickEntry{
			contracts.Tick("edit", contracts.TickDeclaration{Label: &label, Gives: []string{"draft", "add"}}),
			contracts.Tick("admin", contracts.TickDeclaration{Gives: []string{"del", "edit"}}),
			contracts.Tick("export", contracts.TickDeclaration{}),
		},
	})
	wantNoError(t, err)

	t.Run("closure and TicksOf", func(t *testing.T) {
		infos, err := contracts.TicksOf(notes)
		wantNoError(t, err)
		if len(infos) != 3 || infos[0].Name != "admin" || infos[1].Name != "edit" || infos[2].Name != "export" {
			t.Fatalf("TicksOf = %+v", infos)
		}
		if !slices.Equal(infos[0].Gives, []string{"del", "edit"}) {
			t.Fatalf("admin.Gives = %v", infos[0].Gives)
		}
		if infos[1].Label == nil || infos[1].Label.Key != "write" {
			t.Fatalf("edit.Label = %+v", infos[1].Label)
		}
		ver, err := contracts.CurrentVersion(notes)
		wantNoError(t, err)
		if !slices.Equal(ver.TickNames, []string{"admin", "edit", "export"}) {
			t.Fatalf("TickNames = %v", ver.TickNames)
		}
		if !slices.Equal(ver.Ticks[0].Closure, []string{"admin", "edit"}) {
			t.Fatalf("admin.Closure = %v, want [admin edit]", ver.Ticks[0].Closure)
		}
		if !slices.Equal(ver.Ticks[0].Members, []string{"add", "del", "draft"}) {
			t.Fatalf("admin.Members = %v, want [add del draft]", ver.Ticks[0].Members)
		}
		if ver.Grantable["title"] || !ver.Grantable["draft"] || !ver.Grantable["add"] || !ver.Grantable["del"] {
			t.Fatalf("Grantable = %v", ver.Grantable)
		}
	})

	t.Run("rejects unknown target, duplicate gives, and tick cycles", func(t *testing.T) {
		_, err := contracts.Remote("bad.unknown", contracts.RemoteDeclaration{
			Version: 1, Params: contracts.Params{}, HostAddress: serverAddress,
			Ticks: []contracts.TickEntry{contracts.Tick("a", contracts.TickDeclaration{Gives: []string{"nope"}})},
		})
		wantError(t, err, `"nope" is no member or tick`)

		_, err = contracts.Remote("bad.dup", contracts.RemoteDeclaration{
			Version: 1, Params: contracts.Params{}, HostAddress: serverAddress,
			State: rstate(contracts.StateEntry("x", contracts.Str())),
			Ticks: []contracts.TickEntry{contracts.Tick("a", contracts.TickDeclaration{Gives: []string{"x", "x"}})},
		})
		wantError(t, err, `"x" is named twice`)

		_, err = contracts.Remote("bad.cycle", contracts.RemoteDeclaration{
			Version: 1, Params: contracts.Params{}, HostAddress: serverAddress,
			Ticks: []contracts.TickEntry{
				contracts.Tick("a", contracts.TickDeclaration{Gives: []string{"b"}}),
				contracts.Tick("b", contracts.TickDeclaration{Gives: []string{"a"}}),
			},
		})
		wantError(t, err, "a cycle of ticks")
	})

	t.Run("evolve tick edits, TickMapping, GrantedAt, and GrantIndexes across rename/split/remove", func(t *testing.T) {
		// v2: rename edit -> write, remove export
		v2, err := contracts.Evolve(notes, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
			return e.RenameTick("edit", "write").RemoveTick("export")
		})
		wantNoError(t, err)
		// admin should now give ["del", "write"]
		infos2, err := contracts.TicksOf(v2)
		wantNoError(t, err)
		if !slices.Equal(infos2[0].Gives, []string{"del", "write"}) {
			t.Fatalf("v2 admin.Gives = %v, want [del write]", infos2[0].Gives)
		}

		// v3: split write -> draftTick (draft) + addTick (add), and touch no tick name in v4
		v3, err := contracts.Evolve(v2, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
			return e.SplitTick("write", []contracts.TickEntry{
				contracts.Tick("draftTick", contracts.TickDeclaration{Gives: []string{"draft"}}),
				contracts.Tick("addTick", contracts.TickDeclaration{Gives: []string{"add"}}),
			})
		})
		wantNoError(t, err)

		v4, err := contracts.Evolve(v3, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
			return e.State("title", contracts.Str())
		})
		wantNoError(t, err)

		// TickMapping from v1 to v4: edit -> [draftTick addTick], admin -> [admin], export -> []
		m1, ok, err := contracts.TickMapping(v4, 1)
		wantNoError(t, err)
		if !ok {
			t.Fatal("TickMapping(v4, 1) missing")
		}
		if !slices.Equal(m1["edit"], []string{"draftTick", "addTick"}) || !slices.Equal(m1["admin"], []string{"admin"}) || len(m1["export"]) != 0 {
			t.Fatalf("TickMapping(v4, 1) = %v", m1)
		}
		if _, ok, err := contracts.TickMapping(v4, 99); err != nil || ok {
			t.Fatalf("TickMapping(v4, 99) = %v, %v, want false", ok, err)
		}

		// GrantedAt(v4, 1, ...): granting only addTick (partial split) gives member "add" but NOT v1 tick "edit"
		partial := contracts.GrantedAt(v4, 1, map[string]bool{"addTick": true, "add": true})
		if partial["edit"] || !partial["add"] {
			t.Fatalf("partial split GrantedAt = %v, want add only (no edit)", partial)
		}
		// Granting both split targets gives v1 tick "edit" plus members "add" and "draft"
		full := contracts.GrantedAt(v4, 1, map[string]bool{"addTick": true, "draftTick": true, "add": true, "draft": true})
		if !full["edit"] || !full["add"] || !full["draft"] || full["export"] {
			t.Fatalf("full split GrantedAt = %v, want edit+add+draft", full)
		}

		// Cannot flip a plain member ("title") to given or a given member ("del") to plain via ChangeTick
		_, err = contracts.Evolve(v4, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
			return e.ChangeTick("admin", contracts.TickChange{Gives: []string{"title", "del", "addTick", "draftTick"}})
		})
		wantError(t, err, `whether a member is given never changes across a history`)
		_, err = contracts.Evolve(v4, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
			return e.ChangeTick("admin", contracts.TickChange{Gives: []string{"addTick", "draftTick"}})
		})
		wantError(t, err, `whether a member is given never changes across a history`)
	})
}

// Ports ERNDL-1358 (Pi e9c339709b, d85af22c5c): GrantedAt grants a removed given member through the
// older tick(s) granted at the caller's version that gave it, and drops an older tick when a member
// it gave moved to another tick that is not granted.
func TestGrantedAtRemovedAndMovedMembersERNDL1358(t *testing.T) {
	v1, err := contracts.Remote("notes.erndl1358", contracts.RemoteDeclaration{
		Version:     1,
		Params:      contracts.Params{},
		HostAddress: serverAddress,
		State: []contracts.RemoteStateEntry{
			contracts.StateEntry("notes", contracts.Arr(contracts.Str())),
			contracts.StateEntry("secret", contracts.Str()),
		},
		Methods: []contracts.RemoteMethodEntry{
			contracts.Meth("add", contracts.NewMethod(contracts.Str())),
			contracts.Meth("clear", contracts.NewMethod()),
			contracts.Meth("wipe", contracts.NewMethod()),
		},
		Ticks: []contracts.TickEntry{
			contracts.Tick("edit", contracts.TickDeclaration{Gives: []string{"add", "clear", "secret"}}),
			contracts.Tick("admin", contracts.TickDeclaration{Gives: []string{"wipe"}}),
		},
	})
	wantNoError(t, err)

	v2, err := contracts.Evolve(v1, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
		return e.RemoveMethod("clear").RemoveState("secret")
	})
	wantNoError(t, err)

	got := contracts.GrantedAt(v2, 1, map[string]bool{"edit": true, "add": true})
	if !got["edit"] || !got["add"] || !got["clear"] || !got["secret"] || got["admin"] || got["wipe"] {
		t.Fatalf("GrantedAt(v2, 1, edit+add) = %v, want edit+add+clear+secret", got)
	}
	gotAdmin := contracts.GrantedAt(v2, 1, map[string]bool{"admin": true, "wipe": true})
	if gotAdmin["edit"] || gotAdmin["clear"] || gotAdmin["secret"] || !gotAdmin["admin"] || !gotAdmin["wipe"] {
		t.Fatalf("GrantedAt(v2, 1, admin+wipe) = %v, want admin+wipe only", gotAdmin)
	}

	v3, err := contracts.Evolve(v2, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
		return e.AddMethod("ping", contracts.Str(), contracts.Str()).
			ChangeTick("edit", contracts.TickChange{Gives: []string{"ping"}}).
			ChangeTick("admin", contracts.TickChange{Gives: []string{"wipe", "add"}})
	})
	wantNoError(t, err)

	movedMissing := contracts.GrantedAt(v3, 1, map[string]bool{"edit": true, "ping": true})
	if movedMissing["edit"] || movedMissing["clear"] || movedMissing["secret"] {
		t.Fatalf("GrantedAt(v3, 1, edit+ping without add) = %v, want no v1 edit/clear/secret", movedMissing)
	}
	movedAll := contracts.GrantedAt(v3, 1, map[string]bool{"edit": true, "ping": true, "admin": true, "wipe": true, "add": true})
	if !movedAll["edit"] || !movedAll["add"] || !movedAll["clear"] || !movedAll["secret"] {
		t.Fatalf("GrantedAt(v3, 1, all) = %v, want edit+add+clear+secret", movedAll)
	}
}
