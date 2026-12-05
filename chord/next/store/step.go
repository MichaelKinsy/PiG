package store

import (
	"cmp"
	"maps"
	"slices"

	"github.com/MichaelKinsy/PiG/chord/sqlite"
)

// Ports packages/chord/src/store/step.ts
//
// The commit step's working state (slice 6a §3, slice 6b §1.3) and the shape every write takes into it: a write
// staged before the queue (serialized, rule 8), applied inside the step, returning the writes it recorded.
//
// Async contract: Pi's Step methods return Promises that settle in call order within the step's one backend
// transaction; here they block and return `(value, error)` in the same order. The step runs under the store's commit
// queue on one goroutine, so no lock guards it.

// WriteOrder is where a staged write goes in its commit: retirements, creations, then everything else, each phase in
// staging order. A retirement frees a live address before a creation takes it (the partial unique index); an
// adapter's composite write orders its own parts inside Apply.
type WriteOrder string

// The write orders.
const (
	OrderCheck  WriteOrder = "check"
	OrderRetire WriteOrder = "retire"
	OrderCreate WriteOrder = "create"
	OrderWrite  WriteOrder = "write"
)

// StagedWrite is a write staged for the commit step: its order and what it does there, returning the writes as
// recorded (Pi's `{ order, apply }` object is this interface).
type StagedWrite interface {
	// StageOrder is the write's phase.
	StageOrder() WriteOrder
	// Apply applies the write inside the step's backend transaction; returns the writes as the outbox records them,
	// in the order applied, with what only the step knows resolved (its seq, a record's revision).
	Apply(step *Step) ([]StoreWrite, error)
}

// Step is one commit step: its backend transaction, its seq, the store's id allocator (D3: ids are taken from it as
// the writes apply, never copied), the ids of the documents it created, the table records it changed (the store's
// catalog takes them after `COMMIT`) and the statements it ran (`chord.store.statements`). Its reads are the step
// reader of adapters: they see the step's own writes.
type Step struct {
	Executor sqlite.SqliteExecutor
	Seq      int64
	IDs      *IdAllocator
	// Created are the ids of the commit's created documents, in the order of their writes.
	Created []int64
	// Tables are the table records this step changed, by SQL name.
	Tables  map[string]*TableRecord
	catalog map[string]*TableRecord
	// Statements counts the statements the step ran.
	Statements int
	// Rows are the table rows its writes changed: a `put` one, the others the count their statement returned.
	Rows int

	caches       *Caches
	changed      map[*TableCache]map[string][]sqlite.SqliteValue
	changedOrder []*TableCache
}

type stepChangedEntry struct {
	cache *TableCache
	keys  map[string][]sqlite.SqliteValue
}

// NewStep is a step over executor at seq; catalog is the store's catalog as the step starts (read only here).
func NewStep(executor sqlite.SqliteExecutor, seq int64, ids *IdAllocator, catalog map[string]*TableRecord, caches ...*Caches) *Step {
	var c *Caches
	if len(caches) > 0 {
		c = caches[0]
	}
	return &Step{Executor: executor, Seq: seq, IDs: ids, Tables: map[string]*TableRecord{}, catalog: catalog, caches: c}
}

// Cached returns the active cache for SQL table name, or nil.
func (step *Step) Cached(table string) *TableCache {
	if step.caches == nil {
		return nil
	}
	return step.caches.Get(table)
}

// ChangedKeys returns the mutable changed-keys map for cache on this step.
func (step *Step) ChangedKeys(cache *TableCache) map[string][]sqlite.SqliteValue {
	if step.changed == nil {
		step.changed = map[*TableCache]map[string][]sqlite.SqliteValue{}
	}
	keys := step.changed[cache]
	if keys == nil {
		keys = map[string][]sqlite.SqliteValue{}
		step.changed[cache] = keys
		step.changedOrder = append(step.changedOrder, cache)
	}
	return keys
}

// Changed returns every cache with changed keys on this step in deterministic order.
func (step *Step) Changed() []stepChangedEntry {
	if len(step.changedOrder) == 0 {
		return nil
	}
	out := make([]stepChangedEntry, len(step.changedOrder))
	for i, c := range step.changedOrder {
		out[i] = stepChangedEntry{cache: c, keys: step.changed[c]}
	}
	return out
}

// Records is every recorded table as this step leaves it so far, in the order of Pi's catalog Map: the tables as the store
// opened (Pi's `readCatalog` reads `chord_tables`, a `WITHOUT ROWID` table, so by name), then the ones recorded since in
// the order they were first recorded; a table recorded again keeps its place, with the step's record in it.
func (step *Step) Records() []*TableRecord {
	records := make(map[string]*TableRecord, len(step.catalog)+len(step.Tables))
	maps.Copy(records, step.catalog)
	maps.Copy(records, step.Tables)
	return slices.SortedFunc(maps.Values(records), func(a, b *TableRecord) int { return cmp.Compare(a.position, b.position) })
}

// record is Pi's `step.tables.set(name, record)`: the record keeps the place of the table's earlier record, or, for a table
// not recorded yet, takes the place after every recorded one.
func (step *Step) record(name string, record *TableRecord) {
	if earlier := step.Table(name); earlier != nil {
		record.position = earlier.position
	} else {
		next := 0
		for _, other := range step.Records() {
			next = max(next, other.position+1)
		}
		record.position = next
	}
	step.Tables[name] = record
}

// Table is the record of table name as this step leaves it so far; nil when there is none.
func (step *Step) Table(name string) *TableRecord {
	if record, ok := step.Tables[name]; ok {
		return record
	}
	return step.catalog[name]
}

// Run runs one statement.
func (step *Step) Run(sql string, params ...sqlite.SqliteValue) error {
	step.Statements++
	return step.Executor.Run(sql, params...)
}

// RunCounted runs one statement and returns the rows it changed.
func (step *Step) RunCounted(sql string, params ...sqlite.SqliteValue) (int64, error) {
	step.Statements++
	return step.Executor.RunCounted(sql, params...)
}

// Get runs one query for its first row; nil when there is none.
func (step *Step) Get(sql string, params ...sqlite.SqliteValue) (sqlite.SqliteRow, error) {
	step.Statements++
	return step.Executor.Get(sql, params...)
}

// All runs one query.
func (step *Step) All(sql string, params ...sqlite.SqliteValue) ([]sqlite.SqliteRow, error) {
	step.Statements++
	return step.Executor.All(sql, params...)
}
