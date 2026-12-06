package documents

// Ports packages/chord/test/documents/definition.test.ts

import (
	"context"
	"math"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/internal/nexttest"
)

func mustDefine(t *testing.T, name string, options DocumentOptions) *DocumentDefinition {
	t.Helper()
	definition, err := DefineDocument(name, options)
	if err != nil {
		t.Fatalf("DefineDocument(%q): %v", name, err)
	}
	return definition
}

// Designed out: expectTypeOf(Notes).toEqualTypeOf<DocumentDefinition<{ list: string[] }, false>> (the value type and
// the keyedness as type parameters). The Go mechanism: every document value is *JsonObject (DocumentOf<S>), the
// definition is the one *DocumentDefinition type, and keyedness is the runtime Keyed field asserted below.
var _ *JsonObject = (*delta.JsonObject)(nil)

func TestDefineStateTypesTheValueAndWhetherItIsKeyed(t *testing.T) {
	notes := mustDefine(t, "notes", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("list", contracts.Arr(contracts.Str()))),
		Version: 1,
		Initial: func() *JsonObject { return obj("list", []any{}) },
	})
	drafts := mustDefine(t, "drafts", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 1,
		Initial: func() *JsonObject { return obj("n", 0.0) },
		Keyed:   true,
	})
	if got := []bool{notes.Keyed, drafts.Keyed}; !reflect.DeepEqual(got, []bool{false, true}) {
		t.Fatalf("keyed = %v", got)
	}
}

// TestDefineStateKeysByADeclaredHostKindKeyedWithTheKindAsItsHostAnUndeclaredKindIsRefused runs `it("keys by a declared
// host kind: keyed, with the kind as its host; an undeclared kind is refused")` of
// packages/chord/test/documents/definition.test.ts. The expectTypeOf(Meta).toEqualTypeOf<DocumentDefinition<{ n: number },
// typeof Session>> line is designed out as above.
func TestDefineStateKeysByADeclaredHostKindKeyedWithTheKindAsItsHostAnUndeclaredKindIsRefused(t *testing.T) {
	session, err := contracts.NewHostKind("session", contracts.Prop("id", contracts.Str()))
	if err != nil {
		t.Fatal(err)
	}
	meta := mustDefine(t, "meta", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 1,
		Initial: func() *JsonObject { return obj("n", 0.0) },
		Keyed:   session,
	})
	if !meta.Keyed || meta.Host != session {
		t.Fatalf("keyed, host = %v, %v; want true, the session kind", meta.Keyed, meta.Host)
	}
	options := DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 1,
		Initial: func() *JsonObject { return obj("n", 0.0) },
	}
	options.Keyed = true
	if plain := mustDefine(t, "plain", options); plain.Host != nil {
		t.Fatalf("a string-keyed definition has host %v", plain.Host)
	}
	options.Keyed = &contracts.HostKind{Kind: "session"}
	if _, err := DefineDocument("meta", options); err == nil || err.Error() != "session: not a declared host kind" {
		t.Fatalf("an undeclared kind: error = %v", err)
	}
}

func TestDefineStateTakesARestrictedNameOnly(t *testing.T) {
	options := DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 1,
		Initial: func() *JsonObject { return obj("n", 0.0) },
	}
	for _, name := range []string{"@app/notes.v_1~x-y", "n"} {
		if got := mustDefine(t, name, options).Name; got != name {
			t.Errorf("name = %q, want %q", got, name)
		}
	}
	// name and JSON.stringify(name); "a\uD800" is the lone surrogate as the WTF-8 bytes of U+D800.
	for _, c := range []struct{ name, quoted string }{
		{"", `""`},
		{"Notes", `"Notes"`},
		{"app:notes", `"app:notes"`},
		{"app notes", `"app notes"`},
		{"a\x00b", `"a\u0000b"`},
		{"a\xed\xa0\x80", `"a\ud800"`},
		{"é", `"é"`},
	} {
		_, err := DefineDocument(c.name, options)
		want := "A document name " + c.quoted + ": expected lowercase [a-z0-9@/._~-]"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("DefineDocument(%q) = %v, want an error containing %q", c.name, err, want)
		}
	}
	// "Plugin code, not type-checked": defineState(42 as never, options) throws "A document name 42". A Go name is a
	// string, so a non-string name is designed out (the compiler refuses it).
}

func TestInitialIsCheckedAgainstTheSchemaOnceTheFirstTimeItIsUsed(t *testing.T) {
	meter := nexttest.Metered(t)
	calls := 0
	doc := mustDefine(t, "doc", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 1,
		Initial: func() *JsonObject { calls++; return obj("n", 0.0) },
	})
	for range 2 {
		value, err := doc.Initial(meter.Context)
		if err != nil {
			t.Fatal(err)
		}
		if got := nexttest.JSONText(t, value); got != `{"n":0}` {
			t.Fatalf("initial = %s", got)
		}
	}
	if calls != 2 {
		t.Errorf("initial called %d times, want 2", calls)
	}
	want := map[string]float64{"chord.data.compilations": 1, "chord.data.validations": 1}
	if got := meter.Counts(); !reflect.DeepEqual(got, want) {
		t.Errorf("counts = %v, want %v", got, want)
	}
}

func TestInitialRefusesAValueThatDoesNotMatchEveryTimeUntilOneDoes(t *testing.T) {
	value := obj("n", "x")
	doc := mustDefine(t, "doc", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 1,
		Initial: func() *JsonObject { return value },
	})
	for range 2 {
		if _, err := doc.Initial(background); err == nil || !strings.Contains(err.Error(), "doc: initial() does not match the schema") {
			t.Fatalf("err = %v", err)
		}
	}
	value = obj("n", 1.0)
	got, err := doc.Initial(background)
	if err != nil {
		t.Fatal(err)
	}
	if text := nexttest.JSONText(t, got); text != `{"n":1}` {
		t.Errorf("initial = %s", text)
	}
}

func TestFingerprintsAreComputedOnceFromTheSchemasStructure(t *testing.T) {
	make := func(schema contracts.Schema) string {
		return mustDefine(t, "doc", DocumentOptions{
			Schema: schema, Version: 1, Initial: func() *JsonObject { return obj("n", 0.0) },
		}).Fingerprint
	}
	plain := make(contracts.Obj(contracts.Prop("n", contracts.Int())))
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(plain) {
		t.Fatalf("fingerprint %q is not 16 hex digits", plain)
	}
	described := contracts.Int()
	described.Node.(*delta.JsonObject).Set("description", "a count")
	if got := make(contracts.Obj(contracts.Prop("n", described))); got != plain {
		t.Errorf("a description changed the fingerprint: %s != %s", got, plain)
	}
	if got := make(contracts.Obj(contracts.Prop("n", contracts.Str()))); got == plain {
		t.Errorf("a structural change was not seen: %s", got)
	}
}

func TestMigrateMapsAnOlderValueAndChecksTheResultEachTimeItProducesOne(t *testing.T) {
	meter := nexttest.Metered(t)
	doc := mustDefine(t, "doc", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 2,
		Initial: func() *JsonObject { return obj("n", 0.0) },
		Migrate: func(old *JsonObject, from int) (*JsonObject, error) {
			// (old.count as number) * from: a string count is NaN, as JavaScript multiplies it.
			count, ok := old.Value("count").(float64)
			if !ok {
				return obj("n", math.NaN()), nil
			}
			return obj("n", count*float64(from)), nil
		},
	})
	got, err := doc.Migrate(obj("count", 3.0), 1, meter.Context)
	if err != nil {
		t.Fatal(err)
	}
	if text := nexttest.JSONText(t, got); text != `{"n":3}` {
		t.Errorf("migrated = %s", text)
	}
	_, err = doc.Migrate(obj("count", "x"), 1, meter.Context)
	if err == nil || !strings.Contains(err.Error(), "doc: migrate() from version 1 does not match the schema") {
		t.Errorf("err = %v", err)
	}
	if got := meter.Counts()["chord.data.validations"]; got != 2 {
		t.Errorf("validations = %v, want 2", got)
	}
}

func TestMigrateRefusesAnOlderValueWithoutAMigrate(t *testing.T) {
	doc := mustDefine(t, "doc", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 2,
		Initial: func() *JsonObject { return obj("n", 0.0) },
	})
	_, err := doc.Migrate(obj("n", 1.0), 1, background)
	if err == nil || !strings.Contains(err.Error(), "doc: no migrate from version 1 to 2") {
		t.Errorf("err = %v", err)
	}
}

// A definition is a package-level value shared by every host of a process (the Go hosts run on their own goroutines, Pi's on
// one thread): Initial's first check must be safe to race.
func TestStateDefinitionInitialIsSafeToShareBetweenHosts(t *testing.T) {
	definition, err := DefineDocument("race.doc", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 1,
		Initial: func() *JsonObject { return delta.JsonObjectOf("n", float64(0)) },
	})
	if err != nil {
		t.Fatalf("DefineDocument: %v", err)
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for range 50 {
				if _, err := definition.Initial(background); err != nil {
					t.Errorf("Initial: %v", err)
					return
				}
			}
		})
	}
	group.Wait()
}

// A DocumentDefinition keeps every option it was declared with: Keyed, Persist, and the Initial, Migrate and CheckpointWhen
// functions it was given are the ones its methods call (Pi's `defineState` returns them on the definition).
func TestStateDefinitionKeepsItsKeyedPersistInitialMigrateAndCheckpointWhenOptions(t *testing.T) {
	var _ *DocumentDefinition // the type whose options these are
	checkpointed := 0
	definition := mustDefine(t, "kept", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("n", contracts.Int())),
		Version: 2,
		Initial: func() *JsonObject { return obj("n", 7.0) },
		Migrate: func(old *JsonObject, from int) (*JsonObject, error) {
			return obj("n", old.Value("n").(float64)+float64(from)), nil
		},
		Keyed:   true,
		Persist: true,
		CheckpointWhen: func(_ *JsonObject, _ []delta.Op, info CheckpointInfo) bool {
			checkpointed = info.DeltasSinceBase
			return info.DeltasSinceBase >= 3
		},
	})
	if !definition.Keyed || !definition.Persist {
		t.Fatalf("Keyed %v, Persist %v, want both as declared", definition.Keyed, definition.Persist)
	}
	initial, err := definition.Initial(context.Background())
	if err != nil || initial.Value("n") != 7.0 {
		t.Fatalf("Initial() = %v, %v, want n 7", initial, err)
	}
	migrated, err := definition.Migrate(obj("n", 10.0), 1, context.Background())
	if err != nil || migrated.Value("n") != 11.0 {
		t.Fatalf("Migrate(n 10, from 1) = %v, %v, want n 11", migrated, err)
	}
	if !definition.CheckpointWhen(obj("n", 0.0), nil, CheckpointInfo{DeltasSinceBase: 3}) || checkpointed != 3 || definition.CheckpointWhen(obj("n", 0.0), nil, CheckpointInfo{DeltasSinceBase: 1}) {
		t.Fatalf("CheckpointWhen did not call the declared function (last info %d)", checkpointed)
	}
	plain := mustDefine(t, "plain", DocumentOptions{Schema: contracts.Obj(contracts.Prop("n", contracts.Int())), Version: 1, Initial: func() *JsonObject { return obj("n", 0.0) }})
	if plain.Keyed || plain.Persist || plain.CheckpointWhen(obj("n", 0.0), nil, CheckpointInfo{DeltasSinceBase: 100}) {
		t.Fatalf("a definition declared with none is keyed %v, persisted %v, or checkpoints", plain.Keyed, plain.Persist)
	}
}
