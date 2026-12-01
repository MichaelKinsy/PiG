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
