package store

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/sqlite"
	"github.com/MichaelKinsy/PiG/telemetry"
)

// Ports packages/chord/src/store/cache.ts (ERNDL-1354, design §10 "Cached tables").

const (
	cacheLoadPage  = 1000
	cacheSlotBytes = 8
)

// CacheSpec declares what columns, interned text columns, optional row mapper/schema, indexes, and ordered indexes a TableCache maintains.
type CacheSpec struct {
	Columns []string
	// Where filters which rows the cache keeps (ERNDL-1390): non-opt str/int/bool columns (not host).
	Where contracts.IndexWhere
	// Intern lists additional cached str() columns whose values are interned besides key and index columns (ERNDL-1380).
	Intern []string
	// Map converts each decoded cached row into the owner's compact record (ERNDL-1380).
	Map func(row CachedRow) CachedRow
	// Schema is the optional schema for mapped records (needed only when implementing a cached contract member).
	Schema  *contracts.Schema
	Indexes map[string]contracts.IndexForm
	Ordered map[string]contracts.OrderedForm
}

// CacheChange is one row change produced by a commit step.
type CacheChange struct {
	Key    RowKey
	Before CachedRow
	After  CachedRow
}

// CacheListener receives one adopted commit's changes to a TableCache (Pi d97099ce80, ERNDL-1354).
type CacheListener func(changes []CacheChange)

type cacheSubscription struct {
	listener CacheListener
}

// CacheForms holds the normalized index/ordered forms of a TableCache for member checking.
type CacheForms struct {
	Where   delta.JsonValue
	Indexes map[string]delta.JsonValue
	Ordered map[string]delta.JsonValue
}

// TableCache holds a table's cached rows, indexes, ordered indexes, group overlay, and subscribers.
type TableCache struct {
	Table    string
	Label    string
	Columns  []Column
	Key      []string
	Forms    CacheForms
	ReadBack string
	// HeldTerms is the cache's where as stored equality terms for index SQL reads and bulk write key selection (ERNDL-1390).
	HeldTerms []HeldTerm
	// Commits is this cache's owner's commit feed (self.SubscribeCommit, ERNDL-1389).
	Commits *CommitFeed

	definition   *TableDefinition
	sql          *TableSql
	names        map[string]bool
	reads        map[string]bool
	where        []cacheWhereTerm
	loadWhere    *WhereNode
	loadOrder    []string
	selected     []string
	codec        *RowCodec
	keyColumns   []Column
	interned     []string
	mapFn        func(row CachedRow) CachedRow
	mapSchema    contracts.Schema
	hasMapSchema bool
	routedCols   []Column
	interner     *Interner
	physical     []string

	mu            sync.RWMutex
	rows          map[RowKey]CachedRow
	indexes       map[string]*CacheIndex
	ordered       map[string]*OrderedIndex
	filings       []cacheFiling
	overlay       *CacheOverlay
	subscriptions []*cacheSubscription
	subSet        map[*cacheSubscription]struct{}
	report        func(error)
	ended         *data.ChordError
}

// NewTableCache validates spec against definition and constructs an unloaded TableCache.
func NewTableCache(definition *TableDefinition, table string, spec CacheSpec, interner *Interner, label string, commits ...*CommitFeed) (*TableCache, error) {
	if definition == nil {
		return nil, errors.New(label + ": expected table definition")
	}
	fullLabel := fmt.Sprintf(`%s: cache of "%s"`, label, definition.Name)
	cols, err := selectCachedColumns(definition, spec, fullLabel)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(cols))
	for _, c := range cols {
		names[c.Name] = true
	}
	whereTerms, err := parseCacheWhere(definition, spec.Where, fullLabel+": where")
	if err != nil {
		return nil, err
	}
	reads := make(map[string]bool, len(cols)+len(whereTerms))
	for name := range names {
		reads[name] = true
	}
	heldTerms := make([]HeldTerm, len(whereTerms))
	whereCols := make([]Column, len(whereTerms))
	for i, wt := range whereTerms {
		reads[wt.column.Name] = true
		heldTerms[i] = HeldTerm{Column: wt.column.Name, Value: wt.stored}
		whereCols[i] = wt.column
	}
	keyCols := make([]Column, len(definition.Key))
	for i, k := range definition.Key {
		keyCols[i] = definition.ByName[k]
	}
	named := make([]NamedType, len(definition.Columns))
	for i, col := range definition.Columns {
		named[i] = NamedType{Name: col.Name, Type: col.Type}
	}
	sqlObj := NewTableSql(table, named, definition.Rows.Physical, definition.Key)
	physical := make([]string, 0, len(cols))
	for _, c := range cols {
		physical = append(physical, c.Name)
	}
	for _, c := range cols {
		if c.Type == ColJson {
			physical = append(physical, VersionColumn(c.Name))
		}
	}
	selected := slices.Clone(physical)
	for _, wc := range whereCols {
		if !names[wc.Name] {
			selected = append(selected, wc.Name)
		}
	}
	var freeKey []string
	for _, k := range definition.Key {
		fixed := false
		for _, wc := range whereCols {
			if wc.Name == k {
				fixed = true
				break
			}
		}
		if !fixed {
			freeKey = append(freeKey, k)
		}
	}
	loadOrder := freeKey
	if len(loadOrder) == 0 {
		loadOrder = slices.Clone(definition.Key)
	}
	sel := "SELECT " + strings.Join(quoteAll(physical), ", ") + " FROM " + Quote(sqlObj.Table)
	var commitFeed *CommitFeed
	if len(commits) > 0 && commits[0] != nil {
		commitFeed = commits[0]
	} else {
		commitFeed = NewCommitFeed()
	}
	cache := &TableCache{
		Table:      table,
		Commits:    commitFeed,
		Label:      fullLabel,
		Columns:    cols,
		Key:        slices.Clone(definition.Key),
		ReadBack:   sqlObj.GetManyColumns(selected),
		HeldTerms:  heldTerms,
		definition: definition,
		sql:        sqlObj,
		names:      names,
		reads:      reads,
		where:      whereTerms,
		loadWhere:  buildCacheLoadWhere(whereTerms),
		loadOrder:  loadOrder,
		selected:   selected,
		codec:      NewRowCodec(cols, definition.Key, definition.Name),
		keyColumns: keyCols,
		interner:   interner,
		physical:   physical,
		rows:       map[RowKey]CachedRow{},
		subSet:     map[*cacheSubscription]struct{}{},
	}
	if len(whereCols) > 0 {
		if _, err := cache.findMirror(whereCols, freeKey, fullLabel+": where"); err != nil {
			return nil, err
		}
	}
	indexes, err := cache.compileIndexes(spec, sel)
	if err != nil {
		return nil, err
	}
	ordered, err := cache.compileOrdered(spec, sel)
	if err != nil {
		return nil, err
	}
	cache.indexes = indexes
	cache.ordered = ordered
	filings := make([]cacheFiling, 0, len(indexes)+len(ordered))
	for _, idx := range indexes {
		filings = append(filings, idx)
	}
	for _, ord := range ordered {
		filings = append(filings, ord)
	}
	cache.filings = filings

	indexForms := make(map[string]delta.JsonValue, len(spec.Indexes))
	for name, form := range spec.Indexes {
		indexForms[name] = contracts.FormNormal(form)
	}
	orderedForms := make(map[string]delta.JsonValue, len(spec.Ordered))
	for name, form := range spec.Ordered {
		orderedForms[name] = contracts.OrderedNormal(form)
	}
	cache.Forms = CacheForms{Where: contracts.WhereNormal(spec.Where), Indexes: indexForms, Ordered: orderedForms}

	internedSet := map[string]bool{}
	for _, k := range definition.Key {
		internedSet[k] = true
	}
	for _, form := range spec.Indexes {
		switch f := form.(type) {
		case *contracts.ByEqForm:
			for _, c := range f.Columns {
				internedSet[c] = true
			}
		case *contracts.ByPrefixForm:
			internedSet[f.Column] = true
			for _, c := range f.Eq {
				internedSet[c] = true
			}
		}
	}
	for _, form := range spec.Ordered {
		if form.By != nil {
			for _, c := range form.By.Columns {
				internedSet[c] = true
			}
		}
	}
	for _, name := range spec.Intern {
		if !names[name] {
			return nil, fmt.Errorf(`%s: intern: column "%s" is not cached`, fullLabel, name)
		}
		if definition.ByName[name].Type != ColStr {
			return nil, fmt.Errorf(`%s: intern: column "%s" is not a str() column`, fullLabel, name)
		}
		internedSet[name] = true
	}
	for name := range internedSet {
		if definition.ByName[name].Type == ColStr {
			cache.interned = append(cache.interned, name)
		}
	}
	slices.Sort(cache.interned)
	if spec.Map != nil {
		cache.mapFn = spec.Map
		if spec.Schema != nil {
			cache.mapSchema = *spec.Schema
			cache.hasMapSchema = true
		}
		routedSet := map[string]bool{}
		for _, k := range definition.Key {
			routedSet[k] = true
		}
		for _, name := range spec.Intern {
			routedSet[name] = true
		}
		for _, form := range spec.Indexes {
			switch f := form.(type) {
			case *contracts.ByEqForm:
				for _, c := range f.Columns {
					routedSet[c] = true
				}
				for c := range f.Where {
					routedSet[c] = true
				}
			case *contracts.ByPrefixForm:
				routedSet[f.Column] = true
				for _, c := range f.Eq {
					routedSet[c] = true
				}
				for c := range f.Where {
					routedSet[c] = true
				}
			}
		}
		for _, form := range spec.Ordered {
			if form.By != nil {
				for _, c := range form.By.Columns {
					routedSet[c] = true
				}
				for c := range form.By.Where {
					routedSet[c] = true
				}
			}
			for _, c := range form.Order {
				routedSet[c] = true
			}
		}
		routedNames := make([]string, 0, len(routedSet))
		for name := range routedSet {
			routedNames = append(routedNames, name)
		}
		slices.Sort(routedNames)
		cache.routedCols = make([]Column, len(routedNames))
		for i, name := range routedNames {
			cache.routedCols[i] = definition.ByName[name]
		}
	}
	return cache, nil
}

func (c *TableCache) assertLive() error {
	c.mu.RLock()
	ended := c.ended
	c.mu.RUnlock()
	if ended != nil {
		return ended
	}
	return nil
}

// Get returns the adopted row for key, or nil if absent.
func (c *TableCache) Get(key map[string]any) (CachedRow, error) {
	if err := c.assertLive(); err != nil {
		return nil, err
	}
	rk, ok := c.KeyOfKey(key)
	if !ok {
		return nil, nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.rows[rk], nil
}

// Index returns the named CacheIndex or invalid/args.
func (c *TableCache) Index(name string) (*CacheIndex, error) {
	idx := c.indexes[name]
	if idx == nil {
		return nil, data.Invalid(data.ReasonArgs, fmt.Sprintf(`%s: no index "%s"`, c.Label, name))
	}
	return idx, nil
}

// Ordered returns the named OrderedIndex or invalid/args.
func (c *TableCache) Ordered(name string) (*OrderedIndex, error) {
	ord := c.ordered[name]
	if ord == nil {
		return nil, data.Invalid(data.ReasonArgs, fmt.Sprintf(`%s: no ordered index "%s"`, c.Label, name))
	}
	return ord, nil
}

// Size returns the number of adopted rows.
func (c *TableCache) Size() (int, error) {
	if err := c.assertLive(); err != nil {
		return 0, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.rows), nil
}

// Rows returns an iterator over every adopted row (no copy; ERNDL-1395).
func (c *TableCache) Rows() (iter.Seq[CachedRow], error) {
	if err := c.assertLive(); err != nil {
		return nil, err
	}
	return c.AdoptedRows(), nil
}

// RowSchema constructs the contracts.Obj schema of the cached columns (without defaults).
func (c *TableCache) RowSchema() (contracts.Schema, bool) {
	if c.mapFn != nil {
		return c.mapSchema, c.hasMapSchema
	}
	props := make([]contracts.Property, len(c.Columns))
	for i, col := range c.Columns {
		var s contracts.Schema
		switch col.Type {
		case ColStr:
			s = contracts.Str()
		case ColInt:
			s = contracts.Int()
		case ColNum:
			s = contracts.Num()
		case ColBool:
			s = contracts.Bool()
		case ColJson:
			s = col.Json.Schema
		}
		if col.Optional {
			s = contracts.Opt(s)
		}
		props[i] = contracts.Prop(col.Name, s)
	}
	return contracts.Obj(props...), true
}

// Interned returns the number of distinct strings held in the owner's interner.
func (c *TableCache) Interned() int { return c.interner.Size() }

// Adopted returns the adopted row for rk without a liveness check.
func (c *TableCache) Adopted(rk RowKey) CachedRow {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.rows[rk]
}

// AdoptedRows yields every adopted row without a liveness check (ERNDL-1395).
func (c *TableCache) AdoptedRows() iter.Seq[CachedRow] {
	return func(yield func(CachedRow) bool) {
		c.mu.RLock()
		defer c.mu.RUnlock()
		for _, row := range c.rows {
			if !yield(row) {
				return
			}
		}
	}
}

// AdoptedKeys yields every adopted row key without a liveness check (ERNDL-1395).
func (c *TableCache) AdoptedKeys() iter.Seq[RowKey] {
	return func(yield func(RowKey) bool) {
		c.mu.RLock()
		defer c.mu.RUnlock()
		for key := range c.rows {
			if !yield(key) {
				return
			}
		}
	}
}

// HasAdopted reports whether rk exists in adopted rows.
func (c *TableCache) HasAdopted(rk RowKey) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.rows[rk]
	return ok
}

// AdoptedSize returns the adopted row count without a liveness check.
func (c *TableCache) AdoptedSize() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.rows)
}

// AssignsWhere reports whether any of columns is in the cache's where clause (ERNDL-1390).
func (c *TableCache) AssignsWhere(columns []string) bool {
	for _, wt := range c.where {
		if slices.Contains(columns, wt.column.Name) {
			return true
		}
	}
	return false
}

// Caches reports whether any of columns is cached or in the cache's where clause.
func (c *TableCache) Caches(columns []string) bool {
	for _, col := range columns {
		if c.reads[col] {
			return true
		}
	}
	return false
}

// Holds reports whether stored matches every equality in the cache's where clause (ERNDL-1390).
func (c *TableCache) Holds(stored sqlite.SqliteRow) bool {
	for _, wt := range c.where {
		if !sameStoredScalar(stored[wt.column.Name], wt.stored) {
			return false
		}
	}
	return true
}

func sameStoredScalar(a, b sqlite.SqliteValue) bool {
	return normalizeCacheScalar(a) == normalizeCacheScalar(b)
}

// KeyOfKey computes the RowKey of a key map.
func (c *TableCache) KeyOfKey(key map[string]any) (RowKey, bool) {
	if len(c.keyColumns) == 1 {
		v, ok := key[c.keyColumns[0].Name]
		if !ok {
			return nil, false
		}
		return normalizeCacheScalar(v), true
	}
	return c.compositeKey(func(i int) any { return key[c.keyColumns[i].Name] })
}

// KeyOfParams computes the RowKey of stored SQLite key parameters.
func (c *TableCache) KeyOfParams(params []sqlite.SqliteValue) (RowKey, bool) {
	if len(c.keyColumns) == 1 {
		if len(params) == 0 {
			return nil, false
		}
		return normalizeCacheScalar(params[0]), true
	}
	return c.compositeKey(func(i int) any { return params[i] })
}

// KeyOfRow computes the RowKey of an interned row.
func (c *TableCache) KeyOfRow(row CachedRow) RowKey {
	if len(c.keyColumns) == 1 {
		return normalizeCacheScalar(row[c.keyColumns[0].Name])
	}
	rk, _ := c.compositeKey(func(i int) any { return row[c.keyColumns[i].Name] })
	return rk
}

func (c *TableCache) compositeKey(value func(int) any) (RowKey, bool) {
	var b strings.Builder
	for i := range c.keyColumns {
		val := normalizeCacheScalar(value(i))
		var part string
		switch x := val.(type) {
		case string:
			id, held := c.interner.ID(x)
			if !held {
				return nil, false
			}
			part = strconv.FormatInt(id, 36)
		case int64:
			part = strconv.FormatInt(x, 10)
		case float64:
			part = strconv.FormatFloat(x, 'g', -1, 64)
		default:
			return nil, false
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(part)
	}
	return b.String(), true
}

// KeyOfChange returns the row key for a change to after (nil: deletion) whose stored key gave known (ERNDL-1382).
// For a single-column key it uses the row's own interned value; for a multi-column key it reuses known when all text
// parts were already held, else builds it from after.
func (c *TableCache) KeyOfChange(known RowKey, hasKnown bool, after CachedRow) RowKey {
	if after == nil {
		return known
	}
	if len(c.keyColumns) == 1 {
		return c.KeyOfRow(after)
	}
	if hasKnown {
		return known
	}
	return c.KeyOfRow(after)
}

// Decode decodes a stored SQLite row into a CachedRow.
func (c *TableCache) Decode(stored sqlite.SqliteRow, ctx context.Context) (CachedRow, error) {
	return c.codec.Decode(ctx, stored)
}

// RecordOf decodes a stored SQLite row and, when the cache has Map, maps it to the owner's record and verifies that
// every key, index, and intern column keeps its stored value under its column name (ERNDL-1380).
func (c *TableCache) RecordOf(stored sqlite.SqliteRow, ctx context.Context) (CachedRow, error) {
	row, err := c.codec.Decode(ctx, stored)
	if err != nil {
		return nil, err
	}
	if c.mapFn == nil {
		return row, nil
	}
	mapped := c.mapFn(row)
	for _, col := range c.routedCols {
		raw := stored[col.Name]
		var held any
		hasHeld := raw != nil
		if hasHeld {
			held, err = DecodeScalar(col, raw)
			if err != nil {
				return nil, err
			}
		}
		kept, hasKept := mapped[col.Name]
		if hasKept != hasHeld || (hasHeld && normalizeCacheScalar(kept) != normalizeCacheScalar(held)) {
			return nil, fmt.Errorf(`%s: map's record holds %v in "%s", the row %v: a key, index or intern field keeps the row's value under its name`, c.Label, kept, col.Name, held)
		}
	}
	return mapped, nil
}

// Intern interns all key and index text fields on row in place.
func (c *TableCache) Intern(row CachedRow) {
	for _, col := range c.interned {
		if s, ok := row[col].(string); ok {
			row[col] = c.interner.Acquire(s)
		}
	}
}

// Release releases interned holds for row.
func (c *TableCache) Release(row CachedRow) {
	for _, col := range c.interned {
		if s, ok := row[col].(string); ok {
			c.interner.Release(s)
		}
	}
}

// Same reports whether two cached rows hold equal values: in every cached column, or as JSON for a mapped record.
func (c *TableCache) Same(a, b CachedRow) bool {
	if c.mapFn != nil {
		return data.SameJson(map[string]any(a), map[string]any(b), "")
	}
	for _, col := range c.Columns {
		x, xok := a[col.Name]
		y, yok := b[col.Name]
		if xok != yok {
			return false
		}
		if !xok {
			continue
		}
		if col.Type == ColJson {
			if !data.SameJson(x, y, "") {
				return false
			}
		} else if normalizeCacheScalar(x) != normalizeCacheScalar(y) {
			return false
		}
	}
	return true
}

// OverlayFor returns or creates the overlay for transaction.
func (c *TableCache) OverlayFor(transaction sqlite.SqliteExecutor) *CacheOverlay {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.overlay == nil || c.overlay.Transaction != transaction {
		c.overlay = NewCacheOverlay(transaction)
	}
	return c.overlay
}

// OverlayAt returns the active overlay for transaction, or nil.
func (c *TableCache) OverlayAt(transaction sqlite.SqliteExecutor) *CacheOverlay {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.overlay != nil && c.overlay.Transaction == transaction {
		return c.overlay
	}
	return nil
}

// DropOverlay drops the overlay if it belongs to transaction.
func (c *TableCache) DropOverlay(transaction sqlite.SqliteExecutor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.overlay != nil && c.overlay.Transaction == transaction {
		c.overlay = nil
	}
}

// ViewAt implements Viewable for step checks.
func (c *TableCache) ViewAt(transaction sqlite.SqliteExecutor, scope *CheckScope) (any, error) {
	if err := c.assertLive(); err != nil {
		return nil, err
	}
	return NewCacheView(c, c.OverlayAt(transaction), scope), nil
}

// Adopt applies committed changes in memory, releases replaced rows' interned strings, drops the group overlay, and records metrics.
func (c *TableCache) Adopt(changes []CacheChange, ctx context.Context) {
	var shifts Shifts
	c.mu.Lock()
	for _, ch := range changes {
		if ch.Before != nil && ch.After != nil {
			for _, idx := range c.indexes {
				idx.Replace(ch.Key, ch.Before, ch.After)
			}
			for _, ord := range c.ordered {
				ord.Replace(ch.Before, ch.After, &shifts)
			}
			c.Release(ch.Before)
			c.rows[ch.Key] = ch.After
			continue
		}
		if ch.Before != nil {
			for _, idx := range c.indexes {
				idx.Unfile(ch.Key, ch.Before)
			}
			for _, ord := range c.ordered {
				ord.Unfile(ch.Before, &shifts)
			}
			c.Release(ch.Before)
			delete(c.rows, ch.Key)
			continue
		}
		c.rows[ch.Key] = ch.After
		for _, idx := range c.indexes {
			idx.File(ch.Key, ch.After)
		}
		for _, ord := range c.ordered {
			ord.File(ch.After, &shifts)
		}
	}
	c.overlay = nil
	hasOrdered := len(c.ordered) > 0
	c.mu.Unlock()
	if hasOrdered {
		metrics := chordctx.Telemetry(ctx).Metrics()
		metrics.Counter("chord.cache.splices", telemetry.InstrumentOptions{}).Add(float64(shifts.Splices), nil)
		metrics.Counter("chord.cache.bytes_moved", telemetry.InstrumentOptions{}).Add(float64(shifts.Slots*cacheSlotBytes), nil)
	}
}

// Tell notifies all active listeners of changes (Pi d97099ce80, ERNDL-1354).
// A listener subscribed during Tell hears from the next commit on; one removed during Tell is skipped;
// a listener that panics is removed and reported via the host's listener_error callback while the commit stands.
func (c *TableCache) Tell(changes []CacheChange) {
	c.mu.RLock()
	if len(c.subscriptions) == 0 {
		c.mu.RUnlock()
		return
	}
	snapshot := slices.Clone(c.subscriptions)
	report := c.report
	c.mu.RUnlock()
	for _, sub := range snapshot {
		c.mu.RLock()
		_, active := c.subSet[sub]
		c.mu.RUnlock()
		if !active {
			continue
		}
		if err := callCacheListener(sub.listener, changes); err != nil {
			c.removeSubscription(sub)
			if report != nil {
				report(err)
			}
		}
	}
}

func callCacheListener(listener CacheListener, changes []CacheChange) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if asErr, ok := recovered.(error); ok {
				err = asErr
			} else {
				err = fmt.Errorf("%v", recovered)
			}
		}
	}()
	listener(changes)
	return nil
}

func (c *TableCache) removeSubscription(target *cacheSubscription) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.subSet[target]; !ok {
		return
	}
	delete(c.subSet, target)
	c.subscriptions = slices.DeleteFunc(c.subscriptions, func(s *cacheSubscription) bool { return s == target })
}

// Subscribe registers listener to receive each adopted commit's changes until the returned removal or the attempt's end (Pi d97099ce80).
// Returns an error if the cache has already ended.
func (c *TableCache) Subscribe(listener CacheListener) (func(), error) {
	if err := c.assertLive(); err != nil {
		return nil, err
	}
	sub := &cacheSubscription{listener: listener}
	c.mu.Lock()
	if c.ended != nil {
		ended := c.ended
		c.mu.Unlock()
		return nil, ended
	}
	c.subscriptions = append(c.subscriptions, sub)
	c.subSet[sub] = struct{}{}
	c.mu.Unlock()
	return func() { c.removeSubscription(sub) }, nil
}

// Load loads every row page by page in one turn of store's commit queue, settles ordered indexes, and registers the cache.
func (c *TableCache) Load(store *ChordStore, report func(error), ctx context.Context) error {
	c.mu.Lock()
	c.report = report
	c.mu.Unlock()
	order := Order{Columns: c.loadOrder, Direction: "asc"}
	return store.InLine(func() error {
		var loaded int64
		var after []sqlite.SqliteValue
		for {
			if err := c.assertLive(); err != nil {
				return err
			}
			stmt := c.sql.Select(c.loadWhere, order, after, cacheLoadPage, c.selected)
			page, err := Read(store, func(executor sqlite.SqliteExecutor) ([]sqlite.SqliteRow, error) {
				return executor.All(stmt.SQL, stmt.Params...)
			}, ctx)
			if err != nil {
				return err
			}
			if err := c.assertLive(); err != nil {
				return err
			}
			c.mu.Lock()
			for _, stored := range page {
				row, err := c.RecordOf(stored, ctx)
				if err != nil {
					c.mu.Unlock()
					return err
				}
				c.fileLoadedLocked(row)
			}
			c.mu.Unlock()
			loaded += int64(len(page))
			if len(page) < cacheLoadPage {
				break
			}
			last := page[len(page)-1]
			after = make([]sqlite.SqliteValue, len(order.Columns))
			for i, col := range order.Columns {
				after[i] = last[col]
			}
		}
		c.mu.Lock()
		for _, ord := range c.ordered {
			ord.Settle()
		}
		c.mu.Unlock()
		chordctx.Telemetry(ctx).Metrics().Counter("chord.cache.loaded", telemetry.InstrumentOptions{}).Add(float64(loaded), nil)
		store.Caches.Register(c)
		return nil
	})
}

func (c *TableCache) fileLoadedLocked(row CachedRow) {
	c.Intern(row)
	key := c.KeyOfRow(row)
	c.rows[key] = row
	for _, idx := range c.indexes {
		idx.File(key, row)
	}
	for _, ord := range c.ordered {
		ord.Load(row)
	}
}

// End ends the cache: unregisters it from store and causes future reads to return err.
func (c *TableCache) End(store *ChordStore, err *data.ChordError) {
	c.mu.Lock()
	c.ended = err
	c.overlay = nil
	c.subscriptions = nil
	clear(c.subSet)
	c.mu.Unlock()
	store.Caches.Unregister(c)
}

func (c *TableCache) compileIndexes(spec CacheSpec, sel string) (map[string]*CacheIndex, error) {
	out := make(map[string]*CacheIndex, len(spec.Indexes))
	for name, form := range spec.Indexes {
		what := fmt.Sprintf(`%s: index "%s"`, c.Label, name)
		equal, prefix, err := c.formColumns(form, what)
		if err != nil {
			return nil, err
		}
		var where contracts.IndexWhere
		switch f := form.(type) {
		case *contracts.ByEqForm:
			where = f.Where
		case *contracts.ByPrefixForm:
			where = f.Where
		}
		eq, err := c.buildEqKey(equal, where, what)
		if err != nil {
			return nil, err
		}
		var then []string
		if prefix != nil {
			then = []string{prefix.Name}
		}
		mirrors, err := c.findMirror(equal, then, what)
		if err != nil {
			return nil, err
		}
		out[name] = NewCacheIndex(name, form, mirrors, eq, c.interner, sel, c.assertLive)
	}
	return out, nil
}

func (c *TableCache) formColumns(form contracts.IndexForm, what string) ([]Column, *Column, error) {
	switch f := form.(type) {
	case *contracts.ByEqForm:
		if f == nil {
			return nil, nil, errors.New(what + ": expected byEq(...) or byPrefix(...)")
		}
		equal, err := c.indexColumns(f.Columns, what)
		if err != nil {
			return nil, nil, err
		}
		if len(equal) == 0 {
			return nil, nil, errors.New(what + ": byEq needs a column")
		}
		return equal, nil, nil
	case *contracts.ByPrefixForm:
		if f == nil {
			return nil, nil, errors.New(what + ": expected byEq(...) or byPrefix(...)")
		}
		pfxs, err := c.indexColumns([]string{f.Column}, what)
		if err != nil {
			return nil, nil, err
		}
		if pfxs[0].Type != ColStr {
			return nil, nil, fmt.Errorf(`%s: byPrefix's column "%s" is not a str()`, what, pfxs[0].Name)
		}
		equal, err := c.indexColumns(f.Eq, what+": eq")
		if err != nil {
			return nil, nil, err
		}
		for _, col := range equal {
			if col.Name == pfxs[0].Name {
				return nil, nil, fmt.Errorf(`%s: the prefix column "%s" is also an eq column`, what, pfxs[0].Name)
			}
		}
		return equal, &pfxs[0], nil
	default:
		return nil, nil, errors.New(what + ": expected byEq(...) or byPrefix(...)")
	}
}

func (c *TableCache) compileOrdered(spec CacheSpec, sel string) (map[string]*OrderedIndex, error) {
	out := make(map[string]*OrderedIndex, len(spec.Ordered))
	for name, form := range spec.Ordered {
		what := fmt.Sprintf(`%s: ordered index "%s"`, c.Label, name)
		if form.By == nil {
			return nil, errors.New(what + ": expected by: byEq(...)")
		}
		dir := form.Direction
		if dir == "" {
			dir = "asc"
		}
		if dir != "asc" && dir != "desc" {
			return nil, fmt.Errorf(`%s: direction "asc" or "desc", not %q`, what, dir)
		}
		by, err := c.indexColumns(form.By.Columns, what)
		if err != nil {
			return nil, err
		}
		if len(by) == 0 {
			return nil, errors.New(what + ": by: byEq needs a column")
		}
		declared, err := c.indexColumns(form.Order, what+": order")
		if err != nil {
			return nil, err
		}
		bySet := map[string]bool{}
		for _, col := range by {
			bySet[col.Name] = true
		}
		seen := map[string]bool{}
		var orderCols []OrderColumn
		var thenNames []string
		for _, col := range declared {
			if bySet[col.Name] || seen[col.Name] {
				continue
			}
			seen[col.Name] = true
			orderCols = append(orderCols, OrderColumn{Name: col.Name, Text: col.Type == ColStr})
			thenNames = append(thenNames, col.Name)
		}
		for _, k := range c.definition.Key {
			if bySet[k] || seen[k] {
				continue
			}
			seen[k] = true
			orderCols = append(orderCols, OrderColumn{Name: k, Text: c.definition.ByName[k].Type == ColStr})
			thenNames = append(thenNames, k)
		}
		mirrors, err := c.findMirror(by, thenNames, what)
		if err != nil {
			return nil, err
		}
		eq, err := c.buildEqKey(by, form.By.Where, what)
		if err != nil {
			return nil, err
		}
		out[name] = NewOrderedIndex(name, mirrors, eq, orderCols, dir, sel, c.assertLive)
	}
	return out, nil
}

func (c *TableCache) indexColumns(names []string, what string) ([]Column, error) {
	seen := map[string]bool{}
	cols := make([]Column, len(names))
	for i, name := range names {
		if seen[name] {
			return nil, errors.New(what + ": a column occurs twice")
		}
		seen[name] = true
		col, err := c.cachedColumn(name, what)
		if err != nil {
			return nil, err
		}
		if col.Optional || col.Type == ColNum || col.Type == ColJson {
			return nil, fmt.Errorf(`%s: column "%s" is not a non-opt str(), int() or bool() column`, what, name)
		}
		cols[i] = col
	}
	return cols, nil
}

func (c *TableCache) cachedColumn(name, what string) (Column, error) {
	if !c.names[name] {
		return Column{}, fmt.Errorf(`%s: column %q is not cached`, what, name)
	}
	return c.definition.ByName[name], nil
}

func (c *TableCache) buildEqKey(columns []Column, where contracts.IndexWhere, what string) (*EqKey, error) {
	for name, val := range where {
		col, err := c.cachedColumn(name, what+": where")
		if err != nil {
			return nil, err
		}
		if col.Type == ColJson {
			return nil, fmt.Errorf(`%s: where: column "%s" is a json(...) column`, what, name)
		}
		if _, err := CheckScalar(col.Type, val, fmt.Sprintf(`%s: where: column "%s"`, what, name)); err != nil {
			return nil, err
		}
	}
	return NewEqKey(columns, where, c.interner, c.HeldTerms...), nil
}

func (c *TableCache) findMirror(leading []Column, then []string, what string) (string, error) {
	names := make([]string, len(leading))
	for i, col := range leading {
		names[i] = col.Name
	}
	if found, ok := MirroredIndex(c.definition, names, then); ok {
		return found, nil
	}
	var parts []string
	if len(names) > 0 {
		parts = append(parts, strings.Join(names, ", "))
	}
	if len(then) > 0 {
		parts = append(parts, strings.Join(then, ", "))
	}
	return "", fmt.Errorf("%s: no table index starts with %s (declare one in the table's indexes)", what, strings.Join(parts, ", then "))
}

func selectCachedColumns(definition *TableDefinition, spec CacheSpec, label string) ([]Column, error) {
	var cols []Column
	if spec.Columns == nil {
		for _, col := range definition.Columns {
			if col.Type != ColJson && !isHostColumn(col) {
				cols = append(cols, col)
			}
		}
	} else {
		seen := map[string]bool{}
		for _, name := range spec.Columns {
			if seen[name] {
				return nil, errors.New(label + ": columns: a column occurs twice")
			}
			seen[name] = true
			if _, ok := definition.ByName[name]; !ok {
				return nil, fmt.Errorf(`%s: columns: unknown column "%s"`, label, name)
			}
		}
		for _, col := range definition.Columns {
			if seen[col.Name] {
				cols = append(cols, col)
			}
		}
	}
	for _, col := range cols {
		if isHostColumn(col) {
			return nil, fmt.Errorf(`%s: column "%s" is a host(...) column: not cached`, label, col.Name)
		}
	}
	for _, k := range definition.Key {
		found := false
		for _, col := range cols {
			if col.Name == k {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf(`%s: the key column "%s" is not cached`, label, k)
		}
	}
	return cols, nil
}

func isHostColumn(col Column) bool {
	return col.Type == ColStr && col.Host != nil
}

type cacheWhereTerm struct {
	column Column
	value  any
	stored sqlite.SqliteValue
}

func parseCacheWhere(definition *TableDefinition, where contracts.IndexWhere, what string) ([]cacheWhereTerm, error) {
	if where == nil {
		return nil, nil
	}
	if len(where) == 0 {
		return nil, errors.New(what + ": at least one column")
	}
	names := make([]string, 0, len(where))
	for name := range where {
		names = append(names, name)
	}
	slices.Sort(names)
	terms := make([]cacheWhereTerm, 0, len(names))
	for _, name := range names {
		col, ok := definition.ByName[name]
		if !ok {
			return nil, fmt.Errorf(`%s: unknown column "%s"`, what, name)
		}
		if col.Optional || col.Type == ColNum || col.Type == ColJson || (col.Type == ColStr && col.Host != nil) {
			return nil, fmt.Errorf(`%s: column "%s" is not a non-opt str(), int() or bool() column`, what, name)
		}
		checked, err := CheckScalar(col.Type, where[name], fmt.Sprintf(`%s: column "%s"`, what, name))
		if err != nil {
			return nil, err
		}
		terms = append(terms, cacheWhereTerm{
			column: col,
			value:  checked,
			stored: ToSqlite(checked),
		})
	}
	return terms, nil
}

func buildCacheLoadWhere(terms []cacheWhereTerm) *WhereNode {
	if len(terms) == 0 {
		return nil
	}
	nodes := make([]WhereNode, len(terms))
	for i, t := range terms {
		nodes[i] = WhereNode{Op: WhereEq, Column: t.column.Name, Value: t.value}
	}
	if len(nodes) == 1 {
		return &nodes[0]
	}
	return &WhereNode{Op: WhereAnd, Nodes: nodes}
}
