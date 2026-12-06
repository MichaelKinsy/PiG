package contracts_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

func TestFollowedMembersERNDL1242(t *testing.T) {
	row := contracts.Obj(contracts.Prop("id", contracts.Int()))
	server, err := contracts.NewHostKind("server")
	if err != nil {
		t.Fatalf("NewHostKind: %v", err)
	}

	t.Run("listOf and whileFollowed mark followed state members in local and remote contracts", func(t *testing.T) {
		loc, err := contracts.Local("app.feed", contracts.LocalDeclaration{
			Version: 1,
			Params:  contracts.Params{},
			Members: []contracts.LocalEntry{
				contracts.Mem("title", contracts.Str()),
				contracts.Mem("items", contracts.ListOf(row)),
				contracts.Mem("summary", contracts.WhileFollowed(contracts.Str())),
			},
		})
		if err != nil {
			t.Fatalf("Local: %v", err)
		}
		ver, err := contracts.CurrentVersion(loc)
		if err != nil {
			t.Fatalf("CurrentVersion: %v", err)
		}
		if ver.Followed["title"] || !ver.Followed["items"] || !ver.Followed["summary"] {
			t.Fatalf("local Followed = %v, want items+summary only", ver.Followed)
		}
		if got := contracts.SortedState(ver); !slices.Equal(got, []string{"items", "summary", "title"}) {
			t.Fatalf("SortedState = %v, want [items summary title]", got)
		}

		rem, err := contracts.Remote("app.board", contracts.RemoteDeclaration{
			Version:     1,
			Params:      contracts.Params{},
			HostAddress: func(*delta.JsonObject) (contracts.Address, error) { return server.Address(nil), nil },
			State: []contracts.RemoteStateEntry{
				contracts.StateEntry("title", contracts.Str()),
				contracts.StateEntry("items", contracts.ListOf(row)),
				contracts.StateEntry("secret", contracts.WhileFollowed(contracts.Str())),
			},
			Ticks: []contracts.TickEntry{
				contracts.Tick("readSecret", contracts.TickDeclaration{Gives: []string{"secret"}}),
			},
		})
		if err != nil {
			t.Fatalf("Remote: %v", err)
		}
		rver, err := contracts.CurrentVersion(rem)
		if err != nil {
			t.Fatalf("CurrentVersion remote: %v", err)
		}
		if rver.Followed["title"] || !rver.Followed["items"] || !rver.Followed["secret"] {
			t.Fatalf("remote Followed = %v, want items+secret", rver.Followed)
		}
		if !rver.Grantable["secret"] || rver.Grantable["items"] {
			t.Fatalf("remote Grantable = %v, want secret only", rver.Grantable)
		}
	})

	t.Run("fingerprint distinguishes followed from plain and evolves cleanly", func(t *testing.T) {
		plain, err := contracts.Local("app.feed", contracts.LocalDeclaration{
			Version: 1,
			Params:  contracts.Params{},
			Members: []contracts.LocalEntry{
				contracts.Mem("items", contracts.Obj(contracts.Prop("rows", contracts.Arr(row)), contracts.Prop("moreAfter", contracts.Bool()))),
			},
		})
		if err != nil {
			t.Fatalf("plain: %v", err)
		}
		followed, err := contracts.Local("app.feed", contracts.LocalDeclaration{
			Version: 1,
			Params:  contracts.Params{},
			Members: []contracts.LocalEntry{
				contracts.Mem("items", contracts.ListOf(row)),
			},
		})
		if err != nil {
			t.Fatalf("followed: %v", err)
		}
		if plain.Fingerprint == followed.Fingerprint {
			t.Fatalf("plain and followed have identical fingerprint %s", plain.Fingerprint)
		}

		v2, err := contracts.Evolve(plain, func(e *contracts.LocalEditor) *contracts.LocalEditor {
			return e.State("items", contracts.ListOf(row))
		})
		if err != nil {
			t.Fatalf("EvolveLocal plain->followed: %v", err)
		}
		if v2.Version != 2 {
			t.Fatalf("v2.Version = %d, want 2", v2.Version)
		}
		ver1, err := contracts.VersionAt(v2, 1)
		if err != nil {
			t.Fatalf("VersionAt(1): %v", err)
		}
		ver2, err := contracts.VersionAt(v2, 2)
		if err != nil {
			t.Fatalf("VersionAt(2): %v", err)
		}
		if ver1.Followed["items"] || !ver2.Followed["items"] {
			t.Fatalf("v1.Followed=%v v2.Followed=%v", ver1.Followed, ver2.Followed)
		}
		v3, err := contracts.Evolve(v2, func(e *contracts.LocalEditor) *contracts.LocalEditor {
			return e.State("items", contracts.Obj(contracts.Prop("rows", contracts.Arr(row)), contracts.Prop("moreAfter", contracts.Bool())))
		})
		if err != nil {
			t.Fatalf("EvolveLocal followed->plain: %v", err)
		}
		ver3, err := contracts.VersionAt(v3, 3)
		if err != nil {
			t.Fatalf("VersionAt(3): %v", err)
		}
		if ver3.Followed["items"] {
			t.Fatalf("v3.Followed = %v, want plain", ver3.Followed)
		}
	})

	t.Run("refuses Followed wrapped inside SnapshotSchema", func(t *testing.T) {
		_, err := contracts.SnapshotSchema(contracts.Schema{Node: contracts.WhileFollowed(contracts.Str())}, "test")
		if err == nil || !strings.Contains(err.Error(), "listOf and whileFollowed mark a state member") {
			t.Fatalf("SnapshotSchema(Followed) = %v, want state-member refusal", err)
		}
	})
}
