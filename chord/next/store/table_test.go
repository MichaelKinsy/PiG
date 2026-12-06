package store

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/sqlite"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

// Ports packages/chord/test/store/table.test.ts: `defineTable` (slice 6a §5): what a declaration materializes,
// the checks it makes, and its fingerprint.
//
// Also the helpers of the query lane's tests (table, expression, evaluate, query, history, evolve and migration
// tests): qDefine, qEvolve, qEqual, qFails, qJSON.
//
// Designed out: nothing (every case is ported, the `keys` case as a run-time check; the type-level `@ts-expect-error` and `expectTypeOf` lines of the
// other files are noted there).

// qDefine is DefineTable, failing the test on its error.
func qDefine(t testing.TB, name string, options TableOptions) *TableDefinition {
	t.Helper()
	definition, err := DefineTable(name, options)
	if err != nil {
		t.Fatalf("DefineTable(%s): %v", name, err)
	}
	return definition
}

// qEvolve is EvolveTable, failing the test on its error.
func qEvolve(t testing.TB, previous *TableDefinition, edit func(e *TableEditor) TableTailEditor) *TableDefinition {
	t.Helper()
	definition, err := EvolveTable(previous, edit)
	if err != nil {
		t.Fatalf("EvolveTable(%s): %v", previous.Name, err)
	}
	return definition
}

// qEqual fails the test unless got and want are deeply equal.
func qEqual(t testing.TB, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %#v\nwant %#v", got, want)
	}
}

// qFails fails the test unless err is non-nil and its message contains want.
func qFails(t testing.TB, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error containing %q, got none", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err.Error(), want)
	}
}

// qJSON is JSON.stringify(value).
func qJSON(t testing.TB, value any) string {
	t.Helper()
	text, err := jsstring.MarshalJSON(value)
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}
	return string(text)
}

func tableColumns() []ColumnProp {
	return []ColumnProp{
		Col("id", Str()),
		Col("path", Str()),
		Col("at", Int()),
		Col("note", Opt(Str())),
		Col("meta", Json(contracts.Obj(), JsonColumnOptions{Version: 1})),
	}
}

func TestDefineTable(t *testing.T) {
	t.Run("materializes columns, key, indexes and the record", func(t *testing.T) {
		edits := qDefine(t, "edits", TableOptions{
			Version: 2, Columns: tableColumns(), Key: []string{"id"},
			Indexes: IndexRecords{{Name: "by_path", Columns: []string{"path", "at"}}},
		})
		qEqual(t, edits.Name, "edits")
		qEqual(t, edits.Version, 2)
		qEqual(t, edits.Key, []string{"id"})
		qEqual(t, edits.Indexes, IndexRecords{{Name: "by_path", Columns: []string{"path", "at"}}})
		qEqual(t, edits.Record.Names(), []string{"id", "path", "at", "note", "meta"})
		qEqual(t, edits.Rows.Physical, []string{"id", "path", "at", "note", "meta", "meta$v", "$v"})
	})

	t.Run("checks the table name, the version, key, index names and index columns", func(t *testing.T) {
		define := func(name string, version int, key []string, indexes IndexRecords) (*TableDefinition, error) {
			return DefineTable(name, TableOptions{Version: version, Columns: tableColumns(), Key: key, Indexes: indexes})
		}
		id := []string{"id"}
		_, err := define("Edits", 1, id, nil)
		qFails(t, err, "expected lowercase")
		_, err = define("a:b", 1, id, nil)
		qFails(t, err, "expected lowercase")
		scoped, err := define("@pi/file-history.edits", 1, id, nil)
		if err != nil {
			t.Fatalf("DefineTable: %v", err)
		}
		qEqual(t, scoped.Name, "@pi/file-history.edits")
		_, err = define("edits", 0, id, nil)
		qFails(t, err, "positive integer")
		_, err = define("edits", 1, []string{}, nil)
		qFails(t, err, "no column")
		_, err = define("edits", 1, []string{"note"}, nil)
		qFails(t, err, "non-opt str() or int()")
		_, err = define("edits", 1, []string{"meta"}, nil)
		qFails(t, err, "non-opt str() or int()")
		_, err = define("edits", 1, []string{"id", "id"}, nil)
		qFails(t, err, "occurs twice")
		_, err = define("edits", 1, []string{"nope"}, nil)
		qFails(t, err, `no column "nope"`)
		_, err = define("edits", 1, id, IndexRecords{{Name: "ByPath", Columns: []string{"path"}}})
		qFails(t, err, "[a-z0-9_]+")
		_, err = define("edits", 1, id, IndexRecords{{Name: "by", Columns: []string{"note"}}})
		qFails(t, err, "non-opt")
	})

	t.Run("takes non-opt bool() columns in indexes, never in the key (ERNDL-1317)", func(t *testing.T) {
		flagged := append(append([]ColumnProp{}, tableColumns()...), Col("shown", Bool()), Col("maybe", Opt(Bool())))
		edits := qDefine(t, "edits", TableOptions{
			Version: 1,
			Columns: flagged,
			Key:     []string{"id"},
			Indexes: IndexRecords{{Name: "by", Columns: []string{"shown", "at"}}},
		})
		qEqual(t, edits.Indexes, IndexRecords{{Name: "by", Columns: []string{"shown", "at"}}})
		_, err := DefineTable("edits", TableOptions{
			Version: 1, Columns: flagged, Key: []string{"id"},
			Indexes: IndexRecords{{Name: "by", Columns: []string{"maybe"}}},
		})
		qFails(t, err, `column "maybe" is not a non-opt str(), int() or bool() column`)
		_, err = DefineTable("edits", TableOptions{Version: 1, Columns: flagged, Key: []string{"shown"}})
		qFails(t, err, `column "shown" is not a non-opt str() or int() column`)
	})

	t.Run("fingerprints columns, key and indexes, not their declaration order", func(t *testing.T) {
		columns := tableColumns()
		indexes := IndexRecords{{Name: "x", Columns: []string{"path"}}, {Name: "y", Columns: []string{"at"}}}
		a := qDefine(t, "edits", TableOptions{Version: 1, Columns: columns, Key: []string{"id"}, Indexes: indexes})
		reordered := []ColumnProp{columns[4], columns[3], columns[2], columns[1], columns[0]}
		b := qDefine(t, "edits", TableOptions{
			Version: 1, Columns: reordered, Key: []string{"id"},
			Indexes: IndexRecords{indexes[1], indexes[0]},
		})
		qEqual(t, b.Fingerprint, a.Fingerprint)
		bare := qDefine(t, "edits", TableOptions{Version: 1, Columns: columns, Key: []string{"id"}})
		if bare.Fingerprint == a.Fingerprint {
			t.Fatalf("dropping the indexes keeps the fingerprint")
		}
		longKey := qDefine(t, "edits", TableOptions{Version: 1, Columns: columns, Key: []string{"id", "at"}, Indexes: indexes})
		if longKey.Fingerprint == a.Fingerprint {
			t.Fatalf("another key keeps the fingerprint")
		}
		otherMeta := append([]ColumnProp{}, columns...)
		otherMeta[4] = Col("meta", Json(contracts.Obj(contracts.Prop("a", contracts.Int())), JsonColumnOptions{Version: 1}))
		changed := qDefine(t, "edits", TableOptions{Version: 1, Columns: otherMeta, Key: []string{"id"}, Indexes: indexes})
		if changed.Fingerprint == a.Fingerprint {
			t.Fatalf("another json schema keeps the fingerprint")
		}
	})
}

// Ports packages/chord/test/store/table.test.ts "keys › type an int() key column as a number and a str() one as a string
// (tutorial, 2026-11-03)". Pi checks it with the types (KeyOf); a Go key is a Row, so the codec checks it when the key is
// used: an int() column takes a number, a str() one a string, and each refuses the other.
func TestKeysTypeAnIntKeyColumnAsANumberAndAStrOneAsAString(t *testing.T) {
	byNumber := qDefine(t, "by_number", TableOptions{
		Version: 1, Columns: []ColumnProp{Col("id", Int()), Col("text", Str())}, Key: []string{"id"},
	})
	key, err := byNumber.Rows.Key(Row{"id": 7}, "get")
	if err != nil {
		t.Fatalf("Key({id: 7}) on an int() key: %v", err)
	}
	qEqual(t, key.ID, "[7]")
	_, err = byNumber.Rows.Key(Row{"id": "7"}, "get")
	qFails(t, err, `key column "id"`)

	mixed := qDefine(t, "mixed", TableOptions{
		Version: 1, Columns: tableColumns(), Key: []string{"id", "at"},
	})
	key, err = mixed.Rows.Key(Row{"id": "a", "at": 1}, "get")
	if err != nil {
		t.Fatalf("Key({id: a, at: 1}) on a str() and an int() key: %v", err)
	}
	qEqual(t, key.ID, `["a",1]`)
	_, err = mixed.Rows.Key(Row{"id": 1, "at": 1}, "get")
	qFails(t, err, `key column "id"`)
	_, err = mixed.Rows.Key(Row{"id": "a", "at": "1"}, "get")
	qFails(t, err, `key column "at"`)
}

// A TableDefinition keeps what NewTableDefinition was given: its columns by name (ByName, Column), its Indexes and, for a table
// built with one, the Evolution it came about by; a base has no Evolution.
func TestTableDefinitionKeepsItsColumnsIndexesAndEvolutionAfterNewTableDefinition(t *testing.T) {
	var _ *TableDefinition // the type whose fields these are
	indexes := IndexRecords{{Name: "by_path", Columns: []string{"path", "at"}}}
	base, err := NewTableDefinition("edits", TableOptions{Version: 1, Columns: tableColumns(), Key: []string{"id"}, Indexes: indexes}, nil)
	if err != nil {
		t.Fatalf("NewTableDefinition: %v", err)
	}
	qEqual(t, base.Indexes, indexes)
	if base.Evolution != nil {
		t.Fatalf("a base has Evolution %+v, want none", base.Evolution)
	}
	if len(base.ByName) != 5 || base.ByName["path"].Name != "path" {
		t.Fatalf("ByName = %v, want the five columns by name", base.ByName)
	}
	at, err := base.Column("at", "test")
	if err != nil || at.Name != "at" {
		t.Fatalf("Column(at) = %+v, %v", at, err)
	}
	_, err = base.Column("nope", "test")
	qFails(t, err, `no column "nope"`)
	next, err := NewTableDefinition("edits", TableOptions{Version: 2, Columns: tableColumns(), Key: []string{"id"}, Indexes: indexes}, &Evolution{Previous: base})
	if err != nil {
		t.Fatalf("NewTableDefinition(evolution): %v", err)
	}
	if next.Evolution == nil || next.Evolution.Previous != base {
		t.Fatalf("Evolution = %+v, want the version before it", next.Evolution)
	}
}

func TestHostColumnTables(t *testing.T) {
	session := hostColKind(t, "session")
	user := hostColKind(t, "user")

	t.Run("get the index `host` unless the key starts with them; a key with them takes addresses", func(t *testing.T) {
		pins := qDefine(t, "pins", TableOptions{Version: 1, Columns: []ColumnProp{Col("id", Str()), Col("session", Host(session))}, Key: []string{"id"}})
		if pins.HostColumn == nil || pins.HostColumn.Name != "session" {
			t.Fatalf("HostColumn = %+v, want session", pins.HostColumn)
		}
		qEqual(t, pins.Indexes, IndexRecords{{Name: "host", Columns: []string{"session"}}})
		labels := qDefine(t, "labels", TableOptions{
			Version: 1, Columns: []ColumnProp{Col("session", Host(session)), Col("label", Str())}, Key: []string{"session", "label"},
		})
		qEqual(t, labels.Indexes, IndexRecords{})
		key, err := labels.Rows.Key(Row{"session": hostColAddress(session, "S1"), "label": "a"}, "get")
		must(t, err)
		qEqual(t, key.Params, []sqlite.SqliteValue{"session|S1", "a"})
	})

	t.Run("keep their index across evolveTable, follow a rename and lose it with a drop", func(t *testing.T) {
		pins := qDefine(t, "pins", TableOptions{
			Version: 1, Columns: []ColumnProp{Col("id", Str()), Col("session", Host(session)), Col("note", Opt(Str()))}, Key: []string{"id"},
		})
		renamed := qEvolve(t, pins, func(e *TableEditor) TableTailEditor { return e.Rename("session", "owner") })
		qEqual(t, renamed.Indexes, IndexRecords{{Name: "host", Columns: []string{"owner"}}})
		dropped := qEvolve(t, renamed, func(e *TableEditor) TableTailEditor { return e.Drop("owner") })
		qEqual(t, dropped.Indexes, IndexRecords{})
		if dropped.HostColumn != nil {
			t.Fatalf("HostColumn = %+v after the drop", dropped.HostColumn)
		}
	})

	t.Run("are one per table; the index name `host` is theirs; the kind is in the fingerprint", func(t *testing.T) {
		_, err := DefineTable("t", TableOptions{Version: 1, Columns: []ColumnProp{Col("id", Str()), Col("a", Host(session)), Col("b", Host(user))}, Key: []string{"id"}})
		qFails(t, err, "more than one host(...) column")
		own := `index "host" is the host(...) column's own`
		_, err = DefineTable("t", TableOptions{
			Version: 1, Columns: []ColumnProp{Col("id", Str()), Col("a", Host(session))}, Key: []string{"id"},
			Indexes: IndexRecords{{Name: "host", Columns: []string{"id"}}},
		})
		qFails(t, err, own)
		_, err = DefineTable("t", TableOptions{
			Version: 1, Columns: []ColumnProp{Col("id", Str())}, Key: []string{"id"},
			Indexes: IndexRecords{{Name: "host", Columns: []string{"id"}}},
		})
		qFails(t, err, own)
		a := qDefine(t, "t", TableOptions{Version: 1, Columns: []ColumnProp{Col("id", Str()), Col("a", Host(session))}, Key: []string{"id"}})
		b := qDefine(t, "t", TableOptions{Version: 1, Columns: []ColumnProp{Col("id", Str()), Col("a", Host(user))}, Key: []string{"id"}})
		if a.Fingerprint == b.Fingerprint {
			t.Fatalf("the kind is not in the fingerprint")
		}
	})
}
