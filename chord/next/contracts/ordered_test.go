package contracts

import (
	"slices"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
)

// Ports packages/chord/test/contracts/ordered.test.ts (ERNDL-1317, D232 3).

func orderedTestRowSchema() Schema {
	return Obj(
		Prop("id", Str()),
		Prop("name", Str()),
		Prop("hidden", Bool()),
		Prop("rank", Int()),
		Prop("weight", Num()),
		Prop("kind", OneOf("a", "b")),
	)
}

func orderedTestRow(id, name string, hidden bool) *delta.JsonObject {
	return delta.JsonObjectOf("id", id, "name", name, "hidden", hidden, "rank", 0, "weight", 0, "kind", "a")
}

func TestOrderedDeclaration(t *testing.T) {
	Row := orderedTestRowSchema()

	t.Run("appends the key fields not in the order, so the order is total, ascending by default", func(t *testing.T) {
		m, err := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"hidden", "name"}})
		if err != nil {
			t.Fatalf("Ordered: %v", err)
		}
		if !slices.Equal(m.Data.Key, []string{"id"}) || !slices.Equal(m.Data.Order, []string{"hidden", "name", "id"}) || m.Data.Direction != "asc" {
			t.Fatalf("data = %+v", m.Data)
		}
		m2, err := Ordered(Row, OrderedOptions{Key: []string{"id"}})
		if err != nil {
			t.Fatalf("Ordered: %v", err)
		}
		if !slices.Equal(m2.Data.Order, []string{"id"}) {
			t.Fatalf("order = %v, want [id]", m2.Data.Order)
		}
		m3, err := Ordered(Row, OrderedOptions{Key: []string{"kind", "id"}, Order: []string{"id"}, Direction: "desc"})
		if err != nil {
			t.Fatalf("Ordered: %v", err)
		}
		if !slices.Equal(m3.Data.Order, []string{"id", "kind"}) || m3.Data.Direction != "desc" {
			t.Fatalf("data = %+v", m3.Data)
		}
	})

	t.Run("refuses a row that is no obj(...), no key, unknown, optional, non-scalar and repeated fields, and a direction", func(t *testing.T) {
		mixedOneOf := Schema{Node: delta.JsonObjectOf("anyOf", []any{
			delta.JsonObjectOf("type", "string", "const", "a"),
			delta.JsonObjectOf("type", "number", "const", float64(1)),
		})}
		Nested := Obj(
			Prop("id", Str()),
			Prop("tags", Obj(Prop("a", Str()))),
			Prop("note", Opt(Str())),
			Prop("mixed", mixedOneOf),
		)
		refused := func(err error, want string, exact bool) {
			t.Helper()
			if err == nil {
				t.Fatalf("expected error %q, got nil", want)
			}
			if exact {
				if err.Error() != want {
					t.Fatalf("error = %q, want %q", err.Error(), want)
				}
			} else if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), want)
			}
		}
		_, err := Ordered(Str(), OrderedOptions{Key: []string{}})
		refused(err, "ordered(row): the row is an obj(...)", true)
		_, err = Ordered(Row, OrderedOptions{Key: []string{}})
		refused(err, "ordered(row, { key }): at least one key field", true)
		_, err = Ordered(Row, OrderedOptions{Key: []string{"nope"}})
		refused(err, `"nope" is no required str()`, false)
		_, err = Ordered(Nested, OrderedOptions{Key: []string{"note"}})
		refused(err, `"note" is no required`, false)
		_, err = Ordered(Nested, OrderedOptions{Key: []string{"tags"}})
		refused(err, `"tags" is no required`, false)
		_, err = Ordered(Nested, OrderedOptions{Key: []string{"mixed"}})
		refused(err, `"mixed" is no required`, false)
		_, err = Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"name", "name"}})
		refused(err, `ordered(row, { order }): "name" is named twice`, true)
		_, err = Ordered(Row, OrderedOptions{Key: []string{"id"}, Direction: "up"})
		refused(err, `ordered(row, { direction }): "asc" or "desc", not "up"`, true)
		_, err = Ordered(Row, OrderedOptions{Key: nil})
		refused(err, "ordered(row, { key }): a list of field names", true)
	})
}

func TestOrderedComparing(t *testing.T) {
	Row := orderedTestRowSchema()
	Rows, err := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"hidden", "name"}})
	if err != nil {
		t.Fatalf("Ordered: %v", err)
	}

	t.Run("compares by the effective order: strings by code unit, false before true, numbers by value", func(t *testing.T) {
		if Rows.Compare(orderedTestRow("1", "a", false), orderedTestRow("2", "b", false)) >= 0 {
			t.Fatalf("expected a < b")
		}
		if Rows.Compare(orderedTestRow("1", "b", true), orderedTestRow("2", "a", false)) <= 0 {
			t.Fatalf("expected hidden=true > hidden=false")
		}
		if Rows.Compare(orderedTestRow("2", "a", false), orderedTestRow("1", "a", false)) <= 0 {
			t.Fatalf("expected key tie-break 2 > 1")
		}
		if Rows.Compare(orderedTestRow("1", "a", false), orderedTestRow("1", "a", false)) != 0 {
			t.Fatalf("expected equal")
		}
		// Code units: "Z" (0x5a) before "a" (0x61); a surrogate pair (0xd83d...) before U+FFFD.
		if Rows.Compare(orderedTestRow("1", "Z", false), orderedTestRow("2", "a", false)) >= 0 {
			t.Fatalf("expected Z < a")
		}
		if Rows.Compare(orderedTestRow("1", "😀", false), orderedTestRow("2", "�", false)) >= 0 {
			t.Fatalf("expected surrogate pair < U+FFFD")
		}
		ByWeight, err := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"weight", "rank"}})
		if err != nil {
			t.Fatalf("Ordered: %v", err)
		}
		r1 := delta.JsonObjectOf("id", "1", "name", "a", "hidden", false, "rank", 0, "weight", 2, "kind", "a")
		r2 := delta.JsonObjectOf("id", "2", "name", "a", "hidden", false, "rank", 0, "weight", 10, "kind", "a")
		if ByWeight.Compare(r1, r2) >= 0 {
			t.Fatalf("expected 2 < 10")
		}
	})

	t.Run("turns the comparison around for a descending order", func(t *testing.T) {
		Down, err := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"name"}, Direction: "desc"})
		if err != nil {
			t.Fatalf("Ordered: %v", err)
		}
		if Down.Compare(orderedTestRow("1", "a", false), orderedTestRow("2", "b", false)) <= 0 {
			t.Fatalf("expected a > b in desc")
		}
		if CompareToEnd(Down.Data, orderedTestRow("1", "a", false), EndOf(Down.Data, orderedTestRow("2", "b", false))) <= 0 {
			t.Fatalf("expected CompareToEnd > 0 in desc")
		}
	})

	t.Run("makes an end of a row and compares rows with it", func(t *testing.T) {
		end := EndOf(Rows.Data, orderedTestRow("5", "m", false))
		if len(end) != 3 || end[0] != false || end[1] != "m" || end[2] != "5" {
			t.Fatalf("end = %#v", end)
		}
		if CompareToEnd(Rows.Data, orderedTestRow("4", "m", false), end) >= 0 {
			t.Fatalf("expected 4 < end")
		}
		if CompareToEnd(Rows.Data, orderedTestRow("5", "m", false), end) != 0 {
			t.Fatalf("expected 5 == end")
		}
		if CompareToEnd(Rows.Data, orderedTestRow("1", "a", true), end) <= 0 {
			t.Fatalf("expected hidden=true > end")
		}
	})

	t.Run("keys a row by its key field, or its fields' JSON for a key of several", func(t *testing.T) {
		if KeyOf(Rows.Data, orderedTestRow("7", "x", false)) != "7" {
			t.Fatalf("KeyOf single = %v", KeyOf(Rows.Data, orderedTestRow("7", "x", false)))
		}
		Pair, err := Ordered(Row, OrderedOptions{Key: []string{"kind", "id"}})
		if err != nil {
			t.Fatalf("Ordered: %v", err)
		}
		if got := KeyOf(Pair.Data, orderedTestRow("7", "x", false)); got != `["a","7"]` {
			t.Fatalf("KeyOf composite = %v", got)
		}
	})

	t.Run("tells orders apart field by field and by direction", func(t *testing.T) {
		a, _ := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"name"}})
		b, _ := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"name"}})
		c, _ := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"name"}, Direction: "desc"})
		d, _ := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"rank"}})
		if !SameOrder(a.Data, b.Data) {
			t.Fatalf("expected SameOrder true")
		}
		if SameOrder(a.Data, c.Data) {
			t.Fatalf("expected SameOrder false for direction")
		}
		if SameOrder(a.Data, d.Data) {
			t.Fatalf("expected SameOrder false for order field")
		}
	})
}

func TestOrderedInContracts(t *testing.T) {
	Row := orderedTestRowSchema()
	Rows, err := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"name"}})
	if err != nil {
		t.Fatalf("Ordered: %v", err)
	}
	Server, err := NewHostKind("server")
	if err != nil {
		t.Fatalf("NewHostKind: %v", err)
	}

	t.Run("is a member of a local contract, its own node in the fingerprint", func(t *testing.T) {
		Source, err := Local("app.source", LocalDeclaration{
			Version: 1,
			Params:  Params{},
			Members: []LocalEntry{
				{Name: "rows", Value: Rows},
				{Name: "touch", Value: NewMethod()},
			},
		})
		if err != nil {
			t.Fatalf("Local: %v", err)
		}
		members, err := CurrentMembers(Source)
		if err != nil {
			t.Fatalf("CurrentMembers: %v", err)
		}
		got, ok := members.Ordered.Get("rows")
		if !ok || got != Rows.Data {
			t.Fatalf("ordered.get(rows) = %v, %v", got, ok)
		}
		if members.State.Len() != 0 {
			t.Fatalf("state len = %d, want 0", members.State.Len())
		}
		cd, _ := ContractDataOf(Source)
		if cd.Kinds["rows"] != NameKindOrdered {
			t.Fatalf("kind = %q, want ordered", cd.Kinds["rows"])
		}
		Without, err := Local("app.source", LocalDeclaration{
			Version: 1,
			Params:  Params{},
			Members: []LocalEntry{{Name: "touch", Value: NewMethod()}},
		})
		if err != nil {
			t.Fatalf("Local Without: %v", err)
		}
		if Source.Fingerprint == Without.Fingerprint {
			t.Fatalf("fingerprint should differ without ordered member")
		}
		RevRows, _ := Ordered(Row, OrderedOptions{Key: []string{"id"}, Order: []string{"name"}, Direction: "desc"})
		Reversed, err := Local("app.source", LocalDeclaration{
			Version: 1,
			Params:  Params{},
			Members: []LocalEntry{
				{Name: "rows", Value: RevRows},
				{Name: "touch", Value: NewMethod()},
			},
		})
		if err != nil {
			t.Fatalf("Local Reversed: %v", err)
		}
		if Reversed.Fingerprint == Source.Fingerprint {
			t.Fatalf("fingerprint should differ for direction")
		}
		Again, err := Local("app.source", LocalDeclaration{
			Version: 1,
			Params:  Params{},
			Members: []LocalEntry{
				{Name: "rows", Value: Rows},
				{Name: "touch", Value: NewMethod()},
			},
		})
		if err != nil {
			t.Fatalf("Local Again: %v", err)
		}
		if Again.Fingerprint != Source.Fingerprint {
			t.Fatalf("fingerprint should match")
		}
	})

	t.Run("is refused in a remote contract (compile-time excluded from RemoteStateMember and Schema)", func(t *testing.T) {
		var _ LocalMember = Rows
		if _, ok := any(Rows).(RemoteStateMember); ok {
			t.Fatalf("*OrderedMember must not implement RemoteStateMember")
		}
		_, err := Remote("app.r", RemoteDeclaration{
			Version:     1,
			Params:      Params{},
			HostAddress: func(*delta.JsonObject) (Address, error) { return Server.Address(nil), nil },
		})
		if err != nil {
			t.Fatalf("Remote: %v", err)
		}
	})

	t.Run("keeps one kind across the history: evolve carries it over unchanged and refuses another kind for its name", func(t *testing.T) {
		V1, err := Local("app.source", LocalDeclaration{
			Version: 1,
			Params:  Params{},
			Members: []LocalEntry{
				{Name: "rows", Value: Rows},
				{Name: "touch", Value: NewMethod()},
			},
		})
		if err != nil {
			t.Fatalf("Local V1: %v", err)
		}
		V2, err := Evolve(V1, func(e *LocalEditor) *LocalEditor { return e.AddMethod("drop", Nul(), Nul()) })
		if err != nil {
			t.Fatalf("Evolve V2: %v", err)
		}
		m2, _ := CurrentMembers(V2)
		if got, ok := m2.Ordered.Get("rows"); !ok || got != Rows.Data {
			t.Fatalf("V2 ordered.get(rows) = %v, %v", got, ok)
		}
		_, err = Evolve(V1, func(e *LocalEditor) *LocalEditor { return e.AddState("rows", Str()) })
		if err == nil || !strings.Contains(err.Error(), "app.source v2.members.rows: already declared") {
			t.Fatalf("AddState err = %v", err)
		}
		V3, err := Evolve(V2, func(e *LocalEditor) *LocalEditor { return e.RemoveMethod("drop") })
		if err != nil {
			t.Fatalf("Evolve V3: %v", err)
		}
		_, err = Evolve(V3, func(e *LocalEditor) *LocalEditor { return e.AddMethod("rows", Nul(), Nul()) })
		if err == nil || !strings.Contains(err.Error(), "already declared") {
			t.Fatalf("AddMethod err = %v", err)
		}
	})
}
