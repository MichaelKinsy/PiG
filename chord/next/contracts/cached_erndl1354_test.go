package contracts_test

import (
	"testing"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

// Ports packages/chord/test/contracts/cached.test.ts (ERNDL-1354):
// cachedFacts validation, Cached local member declaration, fingerprint sensitivity, and evolve carry-over.
func TestCachedFactsAndMemberERNDL1354(t *testing.T) {
	row := contracts.Obj(
		contracts.Prop("id", contracts.Str()),
		contracts.Prop("space", contracts.Str()),
		contracts.Prop("path", contracts.Str()),
		contracts.Prop("updated", contracts.Int()),
		contracts.Prop("archived", contracts.Bool()),
		contracts.Prop("note", contracts.Opt(contracts.Str())),
	)

	facts, err := contracts.NewCachedFacts(map[string]contracts.FactDeclaration{
		"links": {
			Row: row,
			Key: []string{"id"},
			Indexes: map[string]contracts.IndexForm{
				"bySpace":  contracts.ByEqWhere(contracts.IndexWhere{"archived": false}, "space"),
				"byPrefix": contracts.ByPrefix("path", contracts.PrefixOptions{Eq: []string{"space"}}),
			},
			Ordered: map[string]contracts.OrderedForm{
				"recent": {By: contracts.ByEq("space"), Order: []string{"updated"}, Direction: "desc"},
			},
		},
	})
	wantNoError(t, err)

	member, err := contracts.Cached(facts)
	wantNoError(t, err)

	c1, err := contracts.Local("test.cached.owner", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("facts", member),
		},
	})
	wantNoError(t, err)

	// Adding an index or changing direction changes the contract fingerprint.
	factsAsc, err := contracts.NewCachedFacts(map[string]contracts.FactDeclaration{
		"links": {
			Row: row,
			Key: []string{"id"},
			Indexes: map[string]contracts.IndexForm{
				"bySpace":  contracts.ByEqWhere(contracts.IndexWhere{"archived": false}, "space"),
				"byPrefix": contracts.ByPrefix("path", contracts.PrefixOptions{Eq: []string{"space"}}),
			},
			Ordered: map[string]contracts.OrderedForm{
				"recent": {By: contracts.ByEq("space"), Order: []string{"updated"}, Direction: "asc"},
			},
		},
	})
	wantNoError(t, err)
	memberAsc, err := contracts.Cached(factsAsc)
	wantNoError(t, err)
	cAsc, err := contracts.Local("test.cached.owner", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{contracts.Mem("facts", memberAsc)},
	})
	wantNoError(t, err)
	if c1.Fingerprint == cAsc.Fingerprint {
		t.Fatalf("changing ordered direction did not change fingerprint (%s)", c1.Fingerprint)
	}

	// Evolve carries cached members over unchanged.
	c2, err := contracts.Evolve(c1, func(e *contracts.LocalEditor) *contracts.LocalEditor {
		return e.AddState("extra", contracts.Str())
	})
	wantNoError(t, err)
	ver2, err := contracts.CurrentVersion(c2)
	wantNoError(t, err)
	if !ver2.Members.Cached.Has("facts") {
		t.Fatal("evolve dropped cached member")
	}

	// Validation errors.
	if _, err := contracts.NewCachedFacts(nil); err == nil {
		t.Fatal("expected error for empty cachedFacts")
	}
	if _, err := contracts.NewCachedFacts(map[string]contracts.FactDeclaration{
		"bad": {Row: row, Key: []string{"note"}},
	}); err == nil {
		t.Fatal("expected error for optional key column")
	}
	if _, err := contracts.NewCachedFacts(map[string]contracts.FactDeclaration{
		"bad": {
			Row:     row,
			Key:     []string{"id"},
			Indexes: map[string]contracts.IndexForm{"p": contracts.ByPrefix("updated", contracts.PrefixOptions{})},
		},
	}); err == nil {
		t.Fatal("expected error for non-string byPrefix column")
	}
}
