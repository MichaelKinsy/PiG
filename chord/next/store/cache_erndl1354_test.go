package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
)

// Ports packages/chord/test/store/{interner,cache-index,cache-ordered,cache-overlay,cache-step,cache-check,cache}.test.ts (ERNDL-1354).
func TestCachedTablesStoreEndToEndERNDL1354(t *testing.T) {
	ctx := background
	cs := memoryStore(t)

	// Interner: deduplicates, releases on zero holds, never reuses numeric ids.
	in := NewInterner()
	a1 := in.Acquire("alpha")
	a2 := in.Acquire("alpha")
	if a1 != a2 || in.Size() != 1 {
		t.Fatalf("interner size=%d", in.Size())
	}
	id1, ok := in.ID("alpha")
	if !ok {
		t.Fatal("missing id for alpha")
	}
	in.Release("alpha")
	if in.Size() != 1 {
		t.Fatalf("released early: size=%d", in.Size())
	}
	in.Release("alpha")
	if in.Size() != 0 {
		t.Fatalf("not released at 0: size=%d", in.Size())
	}
	in.Acquire("alpha")
	id2, ok := in.ID("alpha")
	if !ok || id2 <= id1 {
		t.Fatalf("reused interner id: %d vs %d", id2, id1)
	}
	in.Release("alpha")

	// Define table with indexes mirroring byEq, byPrefix (with eq), and ordered index.
	def, err := DefineTable("items", TableOptions{
		Version: 1,
		Columns: []ColumnProp{
			Col("id", Str()),
			Col("space", Str()),
			Col("path", Str()),
			Col("updated", Int()),
			Col("archived", Bool()),
			Col("payload", Opt(Str())),
		},
		Key: []string{"id"},
		Indexes: IndexRecords{
			{Name: "by_space_path", Columns: []string{"space", "path"}},
			{Name: "by_space_updated", Columns: []string{"space", "updated"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlName := TableSqlName("owner", "items")
	if err := PrepareTables([]DeclaredTable{{Definition: def, Table: sqlName}}, cs, openFence, "owner", ctx); err != nil {
		t.Fatal(err)
	}

	// Build cache and load initial empty table.
	cache, err := NewTableCache(def, sqlName, CacheSpec{
		Columns: []string{"id", "space", "path", "updated", "archived"},
		Indexes: map[string]contracts.IndexForm{
			"bySpace":  contracts.ByEqWhere(contracts.IndexWhere{"archived": false}, "space"),
			"byPrefix": contracts.ByPrefix("path", contracts.PrefixOptions{Eq: []string{"space"}}),
		},
		Ordered: map[string]contracts.OrderedForm{
			"recent": {By: contracts.ByEq("space"), Order: []string{"updated"}, Direction: "desc"},
		},
	}, NewInterner(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Load(cs, func(err error) { t.Errorf("unexpected listener error: %v", err) }, ctx); err != nil {
		t.Fatal(err)
	}
	if sz, err := cache.Size(); err != nil || sz != 0 {
		t.Fatalf("initial size = %d, %v", sz, err)
	}

	handle := NewTableHandle(def, sqlName, cs, testCacheTableOwner{label: "owner"})

	var feeds [][]CacheChange
	unsub, err := cache.Subscribe(func(changes []CacheChange) {
		feeds = append(feeds, changes)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	commitTable := func(fn func(tc *TableChanges, staged *[]StagedWrite) error) error {
		var staged []StagedWrite
		tc := NewTableChanges(handle, &staged)
		if err := fn(tc, &staged); err != nil {
			return err
		}
		refresh := NewCacheRefresh([]*TableChanges{tc}, ctx)
		staged = append(staged, refresh.Write)
		_, err := cs.Commit(staged, CommitFence{
			Admit: func() bool { return true },
			Adopt: func(int64, []int64, int) error { return refresh.Adopt() },
		}, ctx)
		if err != nil {
			refresh.Discarded()
		}
		return err
	}

	// Insert three rows.
	if err := commitTable(func(tc *TableChanges, _ *[]StagedWrite) error {
		if err := tc.Put(map[string]any{"id": "a", "space": "s1", "path": "pi/team/a", "updated": int64(10), "archived": false}); err != nil {
			return err
		}
		if err := tc.Put(map[string]any{"id": "b", "space": "s1", "path": "pi/team/sub/b", "updated": int64(30), "archived": false}); err != nil {
			return err
		}
		return tc.Put(map[string]any{"id": "c", "space": "s1", "path": "pi/other/c", "updated": int64(20), "archived": true})
	}); err != nil {
		t.Fatal(err)
	}

	// Verify point get, byEq with where, byPrefix with eq, and ordered desc.
	rowA, err := cache.Get(map[string]any{"id": "a"})
	if err != nil || rowA == nil || rowA["updated"] != int64(10) {
		t.Fatalf("Get(a) = %+v, %v", rowA, err)
	}
	bySpace, err := cache.Index("bySpace")
	if err != nil {
		t.Fatal(err)
	}
	active, err := bySpace.Get("s1")
	if err != nil || len(active) != 2 {
		t.Fatalf("bySpace(s1) len = %d, %v (want 2 non-archived)", len(active), err)
	}
	byPrefix, err := cache.Index("byPrefix")
	if err != nil {
		t.Fatal(err)
	}
	teamRows, err := byPrefix.Get("pi/team/", "s1")
	if err != nil || len(teamRows) != 2 {
		t.Fatalf("byPrefix(pi/team/, s1) len = %d, %v", len(teamRows), err)
	}
	subRows, err := byPrefix.Get("pi/team/sub/", "s1")
	if err != nil || len(subRows) != 1 {
		t.Fatalf("byPrefix(pi/team/sub/, s1) len = %d, %v", len(subRows), err)
	}
	recent, err := cache.Ordered("recent")
	if err != nil {
		t.Fatal(err)
	}
	rowsDesc, err := recent.Rows("s1")
	if err != nil {
		t.Fatal(err)
	}
	gotOrder := []string{rowsDesc[0]["id"].(string), rowsDesc[1]["id"].(string), rowsDesc[2]["id"].(string)}
	if !slices.Equal(gotOrder, []string{"b", "c", "a"}) {
		t.Fatalf("ordered recent = %v, want [b c a]", gotOrder)
	}
	if len(feeds) != 1 || len(feeds[0]) != 3 {
		t.Fatalf("feeds = %+v", feeds)
	}

	// Bulk updateWhere re-files rows in ordered & byEq indexes.
	if err := commitTable(func(tc *TableChanges, _ *[]StagedWrite) error {
		return tc.UpdateWhere(
			func(r ColumnRefs) Condition { return Eq(r["id"], "a") },
			map[string]any{"updated": int64(50)},
		)
	}); err != nil {
		t.Fatal(err)
	}
	rowsDesc, err = recent.Rows("s1")
	if err != nil {
		t.Fatal(err)
	}
	gotOrder = []string{rowsDesc[0]["id"].(string), rowsDesc[1]["id"].(string), rowsDesc[2]["id"].(string)}
	if !slices.Equal(gotOrder, []string{"a", "b", "c"}) {
		t.Fatalf("ordered after bulk update = %v, want [a b c]", gotOrder)
	}

	// StageCheck refuses a commit before writes run; cache remains unchanged.
	refusedErr := errors.New("denied by step check")
	err = commitTable(func(tc *TableChanges, staged *[]StagedWrite) error {
		*staged = append(*staged, StageCheck(func(read CheckRead) error {
			view, err := read.Cache(cache)
			if err != nil {
				return err
			}
			sz, err := view.Size()
			if err != nil {
				return err
			}
			if sz != 3 {
				t.Errorf("check view size = %d, want 3", sz)
			}
			return refusedErr
		}, nil))
		return tc.Delete(map[string]any{"id": "a"})
	})
	if !errors.Is(err, refusedErr) {
		t.Fatalf("step check err = %v, want %v", err, refusedErr)
	}
	if rowStill, err := cache.Get(map[string]any{"id": "a"}); err != nil || rowStill == nil {
		t.Fatalf("row a lost after refused check: %v, %v", rowStill, err)
	}
}

type testCacheTableOwner struct{ label string }

func (o testCacheTableOwner) Label() string         { return o.label }
func (o testCacheTableOwner) Scope() any            { return o.label }
func (o testCacheTableOwner) AssertLive() error     { return nil }
func (o testCacheTableOwner) Fail(*data.ChordError) {}

func TestTableCacheMappedRecordsAndInternERNDL1380(t *testing.T) {
	ctx := background
	cs := memoryStore(t)

	tbl, err := DefineTable("items1380", TableOptions{
		Version: 1,
		Columns: []ColumnProp{
			Col("ws", Str()),
			Col("id", Str()),
			Col("status", Str()),
			Col("note", Opt(Str())),
		},
		Key: []string{"ws", "id"},
		Indexes: IndexRecords{
			{Name: "by_ws", Columns: []string{"ws"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := &NamedClaimant{Label: "erndl1380"}
	ownerTables, err := NewStoreOwnerTables(cs, "erndl1380", cl)
	if err != nil {
		t.Fatal(err)
	}
	ot, err := ownerTables.Declare(tbl)
	if err != nil {
		t.Fatal(err)
	}
	if err := ownerTables.Prepare(ctx); err != nil {
		t.Fatal(err)
	}

	// Mapped cache with extra interned column "status" and custom derived field "tag".
	interner := NewInterner()
	cache, err := NewTableCache(tbl, ot.Sql.Table, CacheSpec{
		Intern: []string{"status"},
		Map: func(row CachedRow) CachedRow {
			tag := row["status"].(string) + ":" + row["id"].(string)
			out := CachedRow{
				"ws":     row["ws"],
				"id":     row["id"],
				"status": row["status"],
				"tag":    tag,
			}
			if note, ok := row["note"]; ok {
				out["note"] = note
			}
			return out
		},
		Indexes: map[string]contracts.IndexForm{
			"by_ws": contracts.ByEq("ws"),
		},
	}, interner, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.RowSchema(); ok {
		t.Fatal("mapped cache without Schema should report hasSchema=false")
	}
	if err := cache.Load(cs, func(err error) { t.Errorf("unexpected listener error: %v", err) }, ctx); err != nil {
		t.Fatal(err)
	}
	defer cache.End(cs, &data.ChordError{Code: "released", Reason: "ended", Message: "ended"})

	handle := NewTableHandle(tbl, ot.Sql.Table, cs, testCacheTableOwner{label: "erndl1380"})
	var staged []StagedWrite
	tc := NewTableChanges(handle, &staged)
	if err := tc.Put(map[string]any{"ws": "w1", "id": "a", "status": "open"}); err != nil {
		t.Fatal(err)
	}
	if err := tc.Put(map[string]any{"ws": "w1", "id": "b", "status": "open", "note": "hi"}); err != nil {
		t.Fatal(err)
	}
	refresh := NewCacheRefresh([]*TableChanges{tc}, ctx)
	staged = append(staged, refresh.Write)
	if _, err := cs.Commit(staged, CommitFence{
		Admit: func() bool { return true },
		Adopt: func(int64, []int64, int) error { return refresh.Adopt() },
	}, ctx); err != nil {
		refresh.Discarded()
		t.Fatal(err)
	}

	gotA, err := cache.Get(map[string]any{"ws": "w1", "id": "a"})
	if err != nil || gotA == nil {
		t.Fatalf("Get(w1,a) = %v, %v", gotA, err)
	}
	if gotA["tag"] != "open:a" {
		t.Fatalf("mapped tag = %v, want open:a", gotA["tag"])
	}
	gotB, err := cache.Get(map[string]any{"ws": "w1", "id": "b"})
	if err != nil || gotB == nil {
		t.Fatalf("Get(w1,b) = %v, %v", gotB, err)
	}
	if gotB["tag"] != "open:b" || gotB["note"] != "hi" {
		t.Fatalf("mapped b = %v", gotB)
	}
	if _, held := interner.ID("open"); !held {
		t.Fatal("expected interned column status value 'open' to be held in interner")
	}
}

func TestTableCacheWhereFilterERNDL1390(t *testing.T) {
	ctx := background
	cs := memoryStore(t)

	tbl, err := DefineTable("items1390", TableOptions{
		Version: 1,
		Columns: []ColumnProp{
			Col("id", Str()),
			Col("active", Bool()),
			Col("label", Str()),
		},
		Key: []string{"id"},
		Indexes: IndexRecords{
			{Name: "by_active_id", Columns: []string{"active", "id"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := &NamedClaimant{Label: "erndl1390"}
	ownerTables, err := NewStoreOwnerTables(cs, "erndl1390", cl)
	if err != nil {
		t.Fatal(err)
	}
	ot, err := ownerTables.Declare(tbl)
	if err != nil {
		t.Fatal(err)
	}
	if err := ownerTables.Prepare(ctx); err != nil {
		t.Fatal(err)
	}

	// Pre-populate one active and one archived row before cache Load.
	handle := NewTableHandle(tbl, ot.Sql.Table, cs, testCacheTableOwner{label: "erndl1390"})
	commitRows := func(fn func(tc *TableChanges) error) {
		t.Helper()
		var staged []StagedWrite
		tc := NewTableChanges(handle, &staged)
		if err := fn(tc); err != nil {
			t.Fatal(err)
		}
		refresh := NewCacheRefresh([]*TableChanges{tc}, ctx)
		staged = append(staged, refresh.Write)
		if _, err := cs.Commit(staged, CommitFence{
			Admit: func() bool { return true },
			Adopt: func(int64, []int64, int) error { return refresh.Adopt() },
		}, ctx); err != nil {
			refresh.Discarded()
			t.Fatal(err)
		}
	}
	commitRows(func(tc *TableChanges) error {
		if err := tc.Put(map[string]any{"id": "a", "active": true, "label": "one"}); err != nil {
			return err
		}
		return tc.Put(map[string]any{"id": "b", "active": false, "label": "two"})
	})

	// Cache keeps only active=true rows, without even caching the "active" column.
	interner := NewInterner()
	cache, err := NewTableCache(tbl, ot.Sql.Table, CacheSpec{
		Columns: []string{"id", "label"},
		Where:   contracts.IndexWhere{"active": true},
	}, interner, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Load(cs, func(err error) { t.Errorf("unexpected error: %v", err) }, ctx); err != nil {
		t.Fatal(err)
	}
	defer cache.End(cs, &data.ChordError{Code: "released", Reason: "ended", Message: "ended"})

	if sz, err := cache.Size(); err != nil || sz != 1 {
		t.Fatalf("loaded size = %d, %v (want 1 active row)", sz, err)
	}
	if row, err := cache.Get(map[string]any{"id": "b"}); err != nil || row != nil {
		t.Fatalf("archived row b should not be in cache: %v, %v", row, err)
	}

	// Row leaving where (active: true -> false) is removed from cache; row entering (false -> true) is inserted.
	commitRows(func(tc *TableChanges) error {
		if err := tc.Put(map[string]any{"id": "a", "active": false, "label": "one"}); err != nil {
			return err
		}
		return tc.Put(map[string]any{"id": "b", "active": true, "label": "two"})
	})
	if row, err := cache.Get(map[string]any{"id": "a"}); err != nil || row != nil {
		t.Fatalf("row a leaving where should be removed: %v, %v", row, err)
	}
	if row, err := cache.Get(map[string]any{"id": "b"}); err != nil || row == nil || row["label"] != "two" {
		t.Fatalf("row b entering where should be cached: %v, %v", row, err)
	}
}

func TestTableCacheRowsAndOverlayRowsERNDL1395(t *testing.T) {
	ctx := background
	cs := memoryStore(t)

	tbl, err := DefineTable("items1395", TableOptions{
		Version: 1,
		Columns: []ColumnProp{
			Col("id", Str()),
			Col("v", Int()),
		},
		Key: []string{"id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := &NamedClaimant{Label: "erndl1395"}
	ownerTables, err := NewStoreOwnerTables(cs, "erndl1395", cl)
	if err != nil {
		t.Fatal(err)
	}
	ot, err := ownerTables.Declare(tbl)
	if err != nil {
		t.Fatal(err)
	}
	if err := ownerTables.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	interner := NewInterner()
	cache, err := NewTableCache(tbl, ot.Sql.Table, CacheSpec{}, interner, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Load(cs, func(err error) { t.Errorf("unexpected error: %v", err) }, ctx); err != nil {
		t.Fatal(err)
	}

	handle := NewTableHandle(tbl, ot.Sql.Table, cs, testCacheTableOwner{label: "erndl1395"})
	var staged []StagedWrite
	tc := NewTableChanges(handle, &staged)
	for _, r := range []map[string]any{
		{"id": "a", "v": int64(1)},
		{"id": "b", "v": int64(2)},
		{"id": "c", "v": int64(3)},
	} {
		if err := tc.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	refresh := NewCacheRefresh([]*TableChanges{tc}, ctx)
	staged = append(staged, refresh.Write)
	if _, err := cs.Commit(staged, CommitFence{
		Admit: func() bool { return true },
		Adopt: func(int64, []int64, int) error { return refresh.Adopt() },
	}, ctx); err != nil {
		refresh.Discarded()
		t.Fatal(err)
	}

	// Owner handle Rows() yields all adopted rows.
	seq, err := cache.Rows()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for row := range seq {
		got[row["id"].(string)] = row["v"].(int64)
	}
	if len(got) != 3 || got["a"] != 1 || got["b"] != 2 || got["c"] != 3 {
		t.Fatalf("cache.Rows() = %v", got)
	}

	// CacheView.Rows() through an overlay sees updates, deletions, and inserts.
	ov := NewCacheOverlay(nil)
	ov.Record(CacheChange{Key: "a", Before: cache.Adopted("a"), After: nil}, nil)
	ov.Record(CacheChange{Key: "b", Before: cache.Adopted("b"), After: CachedRow{"id": "b", "v": int64(20)}}, nil)
	ov.Record(CacheChange{Key: "d", Before: nil, After: CachedRow{"id": "d", "v": int64(4)}}, nil)
	scope := &CheckScope{Open: true}
	view := NewCacheView(cache, ov, scope)
	vseq, err := view.Rows()
	if err != nil {
		t.Fatal(err)
	}
	vgot := map[string]int64{}
	for row := range vseq {
		vgot[row["id"].(string)] = row["v"].(int64)
	}
	if len(vgot) != 3 || vgot["b"] != 20 || vgot["c"] != 3 || vgot["d"] != 4 {
		t.Fatalf("view.Rows() = %v, want {b:20 c:3 d:4}", vgot)
	}

	// Closed scope rejects view.Rows(); ended cache rejects cache.Rows().
	scope.Open = false
	if _, err := view.Rows(); err == nil {
		t.Fatal("expected error from closed view.Rows()")
	}
	cache.End(cs, &data.ChordError{Code: "released", Reason: "ended", Message: "ended"})
	if _, err := cache.Rows(); err == nil {
		t.Fatal("expected error from ended cache.Rows()")
	}
}
