package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/sqlite/node"
)

// TestListTextERNDL1406 verifies that a lone surrogate in an inArray list is normalized to U+FFFD
// in ListJson/ListValue and matches stored text in UpdateWhere and DeleteWhere (Pi ERNDL-1406).
func TestListTextERNDL1406(t *testing.T) {
	marks := qDefine(t, "marks", TableOptions{
		Version: 1,
		Columns: []ColumnProp{Col("k", Str()), Col("marked", Int())},
		Key:     []string{"k"},
	})
	tsql := NewTableSql("m", marks.Named(), marks.Rows.Physical, marks.Key)
	db, err := node.OpenNodeSqliteDatabase(":memory:", node.NodeSqliteDatabaseOptions{})
	if err != nil {
		t.Fatalf("OpenNodeSqliteDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Exec(`CREATE TABLE "m" ("k" TEXT NOT NULL PRIMARY KEY, "marked" INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, k := range []string{"plain", "\ufffd", "\U0001F607"} {
		if err := db.Run(`INSERT INTO "m" VALUES (?, 0)`, k); err != nil {
			t.Fatalf("insert %q: %v", k, err)
		}
	}
	// WTF-8 encoded lone surrogates U+DFFF (\xed\xbf\xbf) and U+D800 (\xed\xa0\x80).
	loneLow := "\xed\xbf\xbf"
	loneHigh := "\xed\xa0\x80"
	listed := WhereNode{Op: WhereInArray, Column: "k", Values: []Scalar{loneLow, loneHigh, "\U0001F607"}}
	update := tsql.UpdateWhere(listed, SetNode{{Column: "marked", Node: ExprNode{Op: ExprLiteral, Value: int64(1)}}}, nil)
	wantJSON := "[\"\ufffd\",\"\ufffd\",\"\U0001F607\"]"
	if len(update.Params) != 2 || update.Params[0] != int64(1) || update.Params[1] != wantJSON {
		t.Fatalf("update.Params = %#v, want [1, %q]", update.Params, wantJSON)
	}
	if err := db.Run(update.SQL, update.Params...); err != nil {
		t.Fatalf("updateWhere: %v", err)
	}
	rows, err := db.All(`SELECT "k" FROM "m" WHERE "marked" = 1 ORDER BY "k"`)
	if err != nil {
		t.Fatalf("select marked: %v", err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r["k"].(string))
	}
	if !slices.Equal(got, []string{"\ufffd", "\U0001F607"}) {
		t.Fatalf("marked keys = %#v, want [\\ufffd, \\U0001F607]", got)
	}
	removal := tsql.DeleteWhere(listed)
	if err := db.Run(removal.SQL, removal.Params...); err != nil {
		t.Fatalf("deleteWhere: %v", err)
	}
	rows, err = db.All(`SELECT "k" FROM "m"`)
	if err != nil {
		t.Fatalf("select remaining: %v", err)
	}
	if len(rows) != 1 || rows[0]["k"] != "plain" {
		t.Fatalf("remaining = %#v, want [plain]", rows)
	}
}

// TestReadPlanSeekBoundsERNDL1406 verifies fixed-key elision, bounds-before-condition ordering,
// UNION ALL + MATERIALIZED CTE arms for listed leads, multi-list binding, and wide orders (Pi ERNDL-1406).
func TestReadPlanSeekBoundsERNDL1406(t *testing.T) {
	items := qDefine(t, "items", TableOptions{
		Version: 1,
		Columns: []ColumnProp{Col("ws", Str()), Col("at", Int()), Col("id", Str())},
		Key:     []string{"ws", "at", "id"},
	})
	db, err := node.OpenNodeSqliteDatabase(":memory:", node.NodeSqliteDatabaseOptions{})
	if err != nil {
		t.Fatalf("OpenNodeSqliteDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Exec(`CREATE TABLE "items" ("ws" TEXT NOT NULL, "at" INTEGER NOT NULL, "id" TEXT NOT NULL, PRIMARY KEY ("ws", "at", "id")) STRICT`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	type row struct {
		ws string
		at int64
		id string
	}
	var all []row
	for _, ws := range []string{"a", "b", "c", "\ufffd"} {
		for at := int64(1); at <= 5; at++ {
			id := fmt.Sprintf("%s-%d", ws, at)
			all = append(all, row{ws, at, id})
			if err := db.Run(`INSERT INTO "items" VALUES (?, ?, ?)`, ws, at, id); err != nil {
				t.Fatalf("insert: %v", err)
			}
		}
	}

	t.Run("elides fixed eq column from bound and places bound before condition", func(t *testing.T) {
		q := NewQuery(items).Where(func(c, _ ColumnRefs) Condition {
			return And(Eq(c["ws"], "a"), Gt(c["at"], int64(1)))
		})
		if err := q.Err(); err != nil {
			t.Fatalf("query: %v", err)
		}
		plan, err := NewReadPlan(q, "items", Projection{}, ReadRows, rpBindings{})
		if err != nil {
			t.Fatalf("NewReadPlan: %v", err)
		}
		stmt := plan.Select(Range{After: Position{"a", int64(2), "a-2"}, Limit: 10})
		wantWhere := `WHERE (t."at", t."id") > (?, ?) AND (t."ws" = ? AND t."at" > ?)`
		if !strings.Contains(stmt.SQL, wantWhere) {
			t.Fatalf("SQL = %s\nwant substring: %s", stmt.SQL, wantWhere)
		}
		rows, err := db.All(stmt.SQL, stmt.Params...)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if len(rows) != 3 || rows[0]["at"] != int64(3) || rows[2]["at"] != int64(5) {
			t.Fatalf("rows = %#v, want at 3..5", rows)
		}
		empty := plan.Select(Range{After: Position{"a"}, Limit: 10})
		if !strings.Contains(empty.SQL, "WHERE 0 AND ") {
			t.Fatalf("empty SQL = %s, want WHERE 0 AND", empty.SQL)
		}
		rows, err = db.All(empty.SQL, empty.Params...)
		if err != nil {
			t.Fatalf("empty query: %v", err)
		}
		if len(rows) != 0 {
			t.Fatalf("empty rows = %d, want 0", len(rows))
		}
	})

	t.Run("reads listed lead in arms with MATERIALIZED CTEs for every range shape", func(t *testing.T) {
		listedWS := []any{"a", "c", "\xed\xbf\xbf"}
		listedAt := []any{int64(1), int64(2), int64(4), int64(5)}
		q := NewQuery(items).Where(func(c, _ ColumnRefs) Condition {
			return And(InArray(c["ws"], listedWS), InArray(c["at"], listedAt))
		})
		if err := q.Err(); err != nil {
			t.Fatalf("query: %v", err)
		}
		plan, err := NewReadPlan(q, "items", Projection{}, ReadRows, rpBindings{})
		if err != nil {
			t.Fatalf("NewReadPlan: %v", err)
		}
		if plan.lead != 0 || plan.lists != 2 {
			t.Fatalf("lead=%d lists=%d, want lead=0 lists=2", plan.lead, plan.lists)
		}

		var expected []row
		for _, r := range all {
			if (r.ws == "a" || r.ws == "c" || r.ws == "\ufffd") && (r.at == 1 || r.at == 2 || r.at == 4 || r.at == 5) {
				expected = append(expected, r)
			}
		}
		cmpPos := func(r row, p Position) int {
			if len(p) > 0 {
				ws := p[0].(string)
				if ws == "\xed\xbf\xbf" {
					ws = "\ufffd"
				}
				if r.ws != ws {
					return strings.Compare(r.ws, ws)
				}
			}
			if len(p) > 1 {
				at := p[1].(int64)
				if r.at != at {
					if r.at < at {
						return -1
					}
					return 1
				}
			}
			if len(p) > 2 {
				return strings.Compare(r.id, p[2].(string))
			}
			return 0
		}

		ranges := []struct {
			name    string
			rng     Range
			wantCTE bool
		}{
			{"after within a", Range{After: Position{"a", int64(2), "a-2"}, Limit: 20}, true},
			{"same key a", Range{After: Position{"a", int64(1), "a-1"}, Through: Position{"a", int64(4), "a-4"}, Limit: 20}, true},
			{"after a through c", Range{After: Position{"a", int64(2), "a-2"}, Through: Position{"c", int64(4), "c-4"}, Limit: 20}, true},
			{"after lone surrogate through end", Range{After: Position{"\xed\xbf\xbf", int64(1), "\ufffd-1"}, Limit: 20}, true},
			{"after key not in list (b)", Range{After: Position{"b", int64(2), "b-2"}, Limit: 20}, true},
			{"through only", Range{Through: Position{"c", int64(2), "c-2"}, Limit: 20}, true},
		}
		for _, tc := range ranges {
			t.Run(tc.name, func(t *testing.T) {
				stmt := plan.Select(tc.rng)
				if tc.wantCTE && (!strings.HasPrefix(stmt.SQL, "WITH l0(value) AS MATERIALIZED") || !strings.Contains(stmt.SQL, "l1(value) AS MATERIALIZED")) {
					t.Fatalf("SQL missing materialized CTEs:\n%s", stmt.SQL)
				}
				rows, err := db.All(stmt.SQL, stmt.Params...)
				if err != nil {
					t.Fatalf("query failed: %v\nSQL: %s\nParams: %#v", err, stmt.SQL, stmt.Params)
				}
				var want []string
				for _, r := range expected {
					if tc.rng.After != nil && cmpPos(r, tc.rng.After) <= 0 {
						continue
					}
					if tc.rng.Through != nil && cmpPos(r, tc.rng.Through) > 0 {
						continue
					}
					want = append(want, r.id)
				}
				var got []string
				for _, r := range rows {
					got = append(got, r["id"].(string))
				}
				if !slices.Equal(got, want) {
					t.Fatalf("got %v, want %v\nSQL: %s\nParams: %#v", got, want, stmt.SQL, stmt.Params)
				}
			})
		}
	})

	t.Run("pages an order of 32 columns keeping positions from 30 on whole", func(t *testing.T) {
		cols := make([]ColumnProp, 32)
		key := make([]string, 32)
		for i := range 32 {
			name := fmt.Sprintf("c%02d", i)
			cols[i] = Col(name, Int())
			key[i] = name
		}
		wide := qDefine(t, "wide", TableOptions{Version: 1, Columns: cols, Key: key})
		q := NewQuery(wide).Where(func(c, _ ColumnRefs) Condition {
			return And(Eq(c["c00"], int64(1)), Eq(c["c30"], int64(7)))
		})
		if err := q.Err(); err != nil {
			t.Fatalf("query: %v", err)
		}
		plan, err := NewReadPlan(q, "wide", Projection{}, ReadRows, rpBindings{})
		if err != nil {
			t.Fatalf("NewReadPlan: %v", err)
		}
		pos := make(Position, 32)
		for i := range 32 {
			pos[i] = int64(i)
		}
		pos[0] = int64(1)
		pos[30] = int64(7)
		stmt := plan.Select(Range{After: pos, Limit: 5})
		if strings.Contains(stmt.SQL, `t."c00",`) {
			t.Fatalf("c00 should be elided from row value: %s", stmt.SQL)
		}
		if !strings.Contains(stmt.SQL, `t."c30"`) || !strings.Contains(stmt.SQL, `t."c31"`) {
			t.Fatalf("c30 and c31 should remain in row value: %s", stmt.SQL)
		}
		// 31 kept bound params + 2 condition params + 1 limit = 34.
		if len(stmt.Params) != 34 {
			t.Fatalf("len(Params) = %d, want 34", len(stmt.Params))
		}
	})
}
