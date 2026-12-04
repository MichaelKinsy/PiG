package store

import (
	"context"
	"encoding/json"
	"strings"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/sqlite"
	"github.com/MichaelKinsy/PiG/telemetry"
)

// Ports packages/chord/src/store/cache-step.ts (ERNDL-1354, design §10 "Cached tables").

type stagedChangedKeys struct {
	table    string
	key      []string
	where    WhereNode
	assigned []string
}

func (s *stagedChangedKeys) StageOrder() WriteOrder { return OrderWrite }

func (s *stagedChangedKeys) Apply(step *Step) ([]StoreWrite, error) {
	cache := step.Cached(s.table)
	if cache == nil || (s.assigned != nil && !cache.Caches(s.assigned)) {
		return nil, nil
	}
	var kept []HeldTerm
	if s.assigned == nil || !cache.AssignsWhere(s.assigned) {
		kept = cache.HeldTerms
	}
	if err := selectChangedKeys(step, cache, s.where, kept, s.key); err != nil {
		return nil, err
	}
	return nil, nil
}

// StageChangedKeys stages a pre-write key selection for bulk updateWhere/deleteWhere against a cached table.
func StageChangedKeys(table string, key []string, where WhereNode, assigned []string) StagedWrite {
	return &stagedChangedKeys{table: table, key: key, where: where, assigned: assigned}
}

func selectChangedKeys(step *Step, cache *TableCache, where WhereNode, kept []HeldTerm, key []string) error {
	var params []sqlite.SqliteValue
	conds := append([]string{WhereSql(where, &params)}, HeldConditions(kept, &params)...)
	cond := strings.Join(conds, " AND ")
	rows, err := step.All("SELECT "+strings.Join(quoteAll(key), ", ")+" FROM "+Quote(cache.Table)+" WHERE "+cond, params...)
	if err != nil {
		return err
	}
	keys := step.ChangedKeys(cache)
	for _, row := range rows {
		vals := make([]sqlite.SqliteValue, len(key))
		for i, col := range key {
			vals[i] = row[col]
		}
		id, err := json.Marshal(vals) //portlint:allow jsonescape internal cache key serialization
		if err != nil {
			return err
		}
		keys[string(id)] = vals
	}
	return nil
}

// ChangedKeysOf records the keys of rows in table where column == value if table is cached.
func ChangedKeysOf(step *Step, table string, key []string, column, value string) error {
	cache := step.Cached(table)
	if cache == nil {
		return nil
	}
	return selectChangedKeys(step, cache, WhereNode{Op: WhereEq, Column: column, Value: value}, cache.HeldTerms, key)
}

type appliedCacheChanges struct {
	cache   *TableCache
	changes []CacheChange
}

// CacheRefresh is the caches' part of one commit: Write reads back changed keys in the step,
// Adopt applies them in memory and notifies subscribers after COMMIT, and Discarded releases interned values/overlays.
type CacheRefresh struct {
	tables      []*TableChanges
	ctx         context.Context
	applied     []*appliedCacheChanges
	transaction sqlite.SqliteExecutor
	Write       StagedWrite
}

type cacheRefreshWrite struct{ refresh *CacheRefresh }

func (w cacheRefreshWrite) StageOrder() WriteOrder { return OrderWrite }
func (w cacheRefreshWrite) Apply(step *Step) ([]StoreWrite, error) {
	return w.refresh.refresh(step)
}

// NewCacheRefresh constructs a CacheRefresh for tables (or nil for host-data commits that record keys on step).
func NewCacheRefresh(tables []*TableChanges, ctx context.Context) *CacheRefresh {
	r := &CacheRefresh{tables: tables, ctx: ctx}
	r.Write = cacheRefreshWrite{refresh: r}
	return r
}

func (r *CacheRefresh) refresh(step *Step) ([]StoreWrite, error) {
	r.release()
	for _, tc := range r.tables {
		cache := step.Cached(tc.Handle.Sql.Table)
		if cache != nil {
			tc.AddChangedKeys(cache, step.ChangedKeys(cache))
		}
	}
	changed := step.Changed()
	if len(changed) == 0 {
		return nil, nil
	}
	r.transaction = step.Executor
	for _, entry := range changed {
		app := &appliedCacheChanges{cache: entry.cache}
		r.applied = append(r.applied, app)
		if err := readBackCache(entry.cache, entry.keys, step, &app.changes, r.ctx); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// Adopt adopts every cache's changes, then tells subscribers so a subscriber reading another cache sees it adopted.
func (r *CacheRefresh) Adopt() error {
	var nonEmpty []*appliedCacheChanges
	for _, app := range r.applied {
		if len(app.changes) > 0 {
			nonEmpty = append(nonEmpty, app)
		}
	}
	r.applied = nil
	for _, app := range nonEmpty {
		app.cache.Adopt(app.changes, r.ctx)
	}
	for _, app := range nonEmpty {
		app.cache.Tell(app.changes)
	}
	if len(nonEmpty) > 0 {
		changed := make([]CacheChanges, len(nonEmpty))
		for i, app := range nonEmpty {
			changed[i] = CacheChanges{Cache: app.cache, Changes: app.changes}
		}
		TellOwners(changed)
	}
	return nil
}

// Committed is a no-op hook for Staged interface compatibility.
func (r *CacheRefresh) Committed() {}

// Discarded releases interned values and overlays on rollback/refusal.
func (r *CacheRefresh) Discarded() {
	r.release()
}

func (r *CacheRefresh) release() {
	for _, app := range r.applied {
		for _, ch := range app.changes {
			if ch.After != nil {
				app.cache.Release(ch.After)
			}
		}
		if r.transaction != nil {
			app.cache.DropOverlay(r.transaction)
		}
	}
	r.applied = nil
}

func readBackCache(cache *TableCache, keys map[string][]sqlite.SqliteValue, step *Step, changes *[]CacheChange, ctx context.Context) error {
	if len(keys) == 0 {
		return nil
	}
	orderedIDs := make([]string, 0, len(keys))
	orderedParams := make([][]sqlite.SqliteValue, 0, len(keys))
	for id, params := range keys {
		orderedIDs = append(orderedIDs, id)
		orderedParams = append(orderedParams, params)
	}
	var listBuf strings.Builder
	listBuf.WriteByte('[')
	for i, id := range orderedIDs {
		if i > 0 {
			listBuf.WriteByte(',')
		}
		listBuf.WriteString(id)
	}
	listBuf.WriteByte(']')
	rows, err := step.All(cache.ReadBack, listBuf.String())
	if err != nil {
		return err
	}
	storedByIndex := make([]sqlite.SqliteRow, len(orderedParams))
	for _, row := range rows {
		at, err := sqlite.RowInt(row, "~at")
		if err != nil {
			return err
		}
		if at >= 0 && int(at) < len(storedByIndex) {
			storedByIndex[at] = row
		}
	}
	group := cache.OverlayAt(step.Executor)
	for i, params := range orderedParams {
		found := storedByIndex[i]
		known, hasKnown := cache.KeyOfParams(params)
		var before CachedRow
		if hasKnown {
			if group != nil {
				if row, ok := group.Row(known); ok {
					before = row
				} else {
					before = cache.Adopted(known)
				}
			} else {
				before = cache.Adopted(known)
			}
		}
		var after CachedRow
		if found != nil && cache.Holds(found) {
			after, err = cache.RecordOf(found, ctx)
			if err != nil {
				return err
			}
		}
		if after == nil && before == nil {
			continue
		}
		if after != nil && before != nil && cache.Same(before, after) {
			continue
		}
		if after != nil {
			cache.Intern(after)
		}
		rowKey := cache.KeyOfChange(known, hasKnown, after)
		ch := CacheChange{Key: rowKey, Before: before, After: after}
		*changes = append(*changes, ch)
		cache.OverlayFor(step.Executor).Record(ch, cache.filings)
	}
	chordctx.Telemetry(ctx).Metrics().Counter("chord.cache.read_back", telemetry.InstrumentOptions{}).Add(float64(len(keys)), nil)
	return nil
}
