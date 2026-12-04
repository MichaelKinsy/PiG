package store

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/sqlite"
)

// Ports packages/chord/src/store/cache-index.ts (ERNDL-1354, design §10 "Cached tables").

// CachedRow is a cached row: its cached columns' values (an opt(...) column absent when NULL).
type CachedRow = map[string]any

// RowKey is a row's key in a cache: string or int64 for single-column keys, or short text of interned numbers.
type RowKey = any

// Route is where a row is filed in an index, as a group's overlay records it.
type Route = any

// NoRows is the shared empty map returned for an absent index entry. Never mutate.
var NoRows = map[RowKey]CachedRow{}

const prefixSeparator = "/"

type whereClause struct {
	column string
	value  any
}

// HeldTerm is one stored equality term of a cache's where clause (ERNDL-1390).
type HeldTerm struct {
	Column string
	Value  sqlite.SqliteValue
}

// HeldConditions renders `+"c" = ?` equality terms so SQLite does not switch away from the mirrored/write index.
func HeldConditions(pairs []HeldTerm, params *[]sqlite.SqliteValue) []string {
	if len(pairs) == 0 {
		return nil
	}
	terms := make([]string, len(pairs))
	for i, p := range pairs {
		*params = append(*params, p.Value)
		terms[i] = "+" + Quote(p.Column) + " = ?"
	}
	return terms
}

// EqKey is the equality part of an index (byEq columns, byPrefix eq columns, ordered by columns) and its where filter.
type EqKey struct {
	Columns  []string
	where    []whereClause
	held     []HeldTerm
	isText   []bool
	interner *Interner
}

// NewEqKey builds an EqKey over columns with optional where clauses and optional cache-level held terms.
func NewEqKey(columns []Column, where contracts.IndexWhere, interner *Interner, held ...HeldTerm) *EqKey {
	names := make([]string, len(columns))
	isText := make([]bool, len(columns))
	for i, c := range columns {
		names[i] = c.Name
		isText[i] = c.Type == ColStr
	}
	var clauses []whereClause
	if len(where) > 0 {
		keys := make([]string, 0, len(where))
		for k := range where {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		clauses = make([]whereClause, len(keys))
		for i, k := range keys {
			clauses[i] = whereClause{column: k, value: normalizeCacheScalar(where[k])}
		}
	}
	return &EqKey{Columns: names, where: clauses, held: held, isText: isText, interner: interner}
}

func normalizeCacheScalar(v any) any {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case float64:
		if float64(int64(x)) == x { //portlint:allow numbers exact integer check before int64 conversion
			return int64(x) //portlint:allow numbers exact integer verified on preceding line
		}
		return x
	default:
		return x
	}
}

// Admits reports whether row matches all where equality predicates.
func (eq *EqKey) Admits(row CachedRow) bool {
	for _, w := range eq.where {
		if normalizeCacheScalar(row[w.column]) != w.value {
			return false
		}
	}
	return true
}

// Same reports whether before and after hold equal values in all equality columns.
func (eq *EqKey) Same(before, after CachedRow) bool {
	for _, col := range eq.Columns {
		if normalizeCacheScalar(before[col]) != normalizeCacheScalar(after[col]) {
			return false
		}
	}
	return true
}

// OfRow returns the entry key of row (its text values already interned).
func (eq *EqKey) OfRow(row CachedRow) any {
	if len(eq.Columns) == 1 {
		return normalizeCacheScalar(row[eq.Columns[0]])
	}
	return eq.PartsOfRow(row)
}

// OfValues returns the entry key of values, or (nil, false) if any text value is not held in the interner.
func (eq *EqKey) OfValues(values []any) (any, bool) {
	if len(values) == 1 {
		return normalizeCacheScalar(values[0]), true
	}
	return eq.PartsOf(values)
}

// PartsOfRow formats row's equality column values as a composite interned-id string.
func (eq *EqKey) PartsOfRow(row CachedRow) string {
	vals := make([]any, len(eq.Columns))
	for i, col := range eq.Columns {
		vals[i] = row[col]
	}
	key, _ := eq.PartsOf(vals)
	return key
}

// PartsOf formats values as a `.`-joined composite key using interned base-36 ids for strings.
func (eq *EqKey) PartsOf(values []any) (string, bool) {
	var b strings.Builder
	for i, raw := range values {
		val := normalizeCacheScalar(raw)
		var part string
		if eq.isText[i] {
			s, ok := val.(string)
			if !ok {
				return "", false
			}
			id, held := eq.interner.ID(s)
			if !held {
				return "", false
			}
			part = strconv.FormatInt(id, 36)
		} else {
			switch x := val.(type) {
			case bool:
				if x {
					part = "t"
				} else {
					part = "f"
				}
			case int64:
				part = strconv.FormatInt(x, 10)
			case float64:
				part = strconv.FormatFloat(x, 'g', -1, 64)
			default:
				return "", false
			}
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(part)
	}
	return b.String(), true
}

// Condition renders SQL equality predicates for values + where clauses, appending bound params.
func (eq *EqKey) Condition(values []any, params *[]sqlite.SqliteValue) []string {
	terms := make([]string, 0, len(eq.Columns)+len(eq.where)+len(eq.held))
	for i, col := range eq.Columns {
		*params = append(*params, ToSqlite(normalizeCacheScalar(values[i])))
		terms = append(terms, Quote(col)+" = ?")
	}
	return append(terms, eq.WhereTerms(params)...)
}

// WhereTerms renders the index's own where terms and the cache's held terms with unary `+` (ERNDL-1390).
func (eq *EqKey) WhereTerms(params *[]sqlite.SqliteValue) []string {
	all := make([]HeldTerm, 0, len(eq.where)+len(eq.held))
	for _, w := range eq.where {
		all = append(all, HeldTerm{Column: w.column, Value: ToSqlite(w.value)})
	}
	all = append(all, eq.held...)
	return HeldConditions(all, params)
}

type cacheIndexEntry struct {
	rows   map[RowKey]CachedRow
	prefix string
	hasPfx bool
}

// CacheIndex is one byEq or byPrefix index of a TableCache.
type CacheIndex struct {
	Name     string
	Form     contracts.IndexForm
	Mirrors  string
	eq       *EqKey
	prefix   string
	interner *Interner
	entries  map[any]*cacheIndexEntry
	sel      string
	live     func() error
}

// NewCacheIndex creates a CacheIndex.
func NewCacheIndex(name string, form contracts.IndexForm, mirrors string, eq *EqKey, interner *Interner, sel string, live func() error) *CacheIndex {
	var pfx string
	if pf, ok := form.(*contracts.ByPrefixForm); ok {
		pfx = pf.Column
	}
	return &CacheIndex{
		Name:     name,
		Form:     form,
		Mirrors:  mirrors,
		eq:       eq,
		prefix:   pfx,
		interner: interner,
		entries:  map[any]*cacheIndexEntry{},
		sel:      sel,
		live:     live,
	}
}

// Get returns the adopted rows of the entry for values (or NoRows). Returns an error if the cache ended.
func (idx *CacheIndex) Get(values ...any) (map[RowKey]CachedRow, error) {
	if err := idx.live(); err != nil {
		return nil, err
	}
	return idx.RowsOf(values), nil
}

// RowsOf returns the adopted rows of the entry for values without liveness check (for overlay views).
func (idx *CacheIndex) RowsOf(values []any) map[RowKey]CachedRow {
	key, ok := idx.keyOfValues(values)
	if !ok {
		return NoRows
	}
	entry := idx.entries[key]
	if entry == nil {
		return NoRows
	}
	return entry.rows
}

// File inserts row (already interned) into its index entries.
func (idx *CacheIndex) File(key RowKey, row CachedRow) {
	if !idx.eq.Admits(row) {
		return
	}
	if idx.prefix == "" {
		at := idx.eq.OfRow(row)
		entry := idx.entries[at]
		if entry == nil {
			entry = &cacheIndexEntry{rows: map[RowKey]CachedRow{}}
			idx.entries[at] = entry
		}
		entry.rows[key] = row
		return
	}
	val, _ := row[idx.prefix].(string)
	for _, pfx := range PrefixesOf(val) {
		held := idx.interner.Acquire(pfx)
		at := idx.prefixKey(held, row)
		entry := idx.entries[at]
		if entry == nil {
			entry = &cacheIndexEntry{rows: map[RowKey]CachedRow{}, prefix: held, hasPfx: true}
			idx.entries[at] = entry
		} else {
			idx.interner.Release(held)
		}
		entry.rows[key] = row
	}
}

// Unfile removes row from its index entries, releasing empty entries and held prefixes.
func (idx *CacheIndex) Unfile(key RowKey, row CachedRow) {
	if !idx.eq.Admits(row) {
		return
	}
	if idx.prefix == "" {
		idx.unfileAt(idx.eq.OfRow(row), key)
		return
	}
	val, _ := row[idx.prefix].(string)
	for _, pfx := range PrefixesOf(val) {
		idx.unfileAt(idx.prefixKey(pfx, row), key)
	}
}

// Replace updates row in place when routing is unchanged, else unfiles before and files after.
func (idx *CacheIndex) Replace(key RowKey, before, after CachedRow) {
	admitted := idx.eq.Admits(before)
	moves := admitted != idx.eq.Admits(after) || !idx.eq.Same(before, after) || (idx.prefix != "" && before[idx.prefix] != after[idx.prefix])
	if moves {
		idx.Unfile(key, before)
		idx.File(key, after)
		return
	}
	if !admitted {
		return
	}
	if idx.prefix == "" {
		idx.entries[idx.eq.OfRow(after)].rows[key] = after
		return
	}
	val, _ := after[idx.prefix].(string)
	for _, pfx := range PrefixesOf(val) {
		idx.entries[idx.prefixKey(pfx, after)].rows[key] = after
	}
}

// RoutesOf returns the overlay routes where row is filed.
func (idx *CacheIndex) RoutesOf(row CachedRow) []Route {
	if !idx.eq.Admits(row) {
		return nil
	}
	if idx.prefix == "" {
		return []Route{idx.eq.OfRow(row)}
	}
	val, _ := row[idx.prefix].(string)
	pfxs := PrefixesOf(val)
	if len(idx.eq.Columns) == 0 {
		out := make([]Route, len(pfxs))
		for i, p := range pfxs {
			out[i] = p
		}
		return out
	}
	parts := idx.eq.PartsOfRow(row)
	out := make([]Route, len(pfxs))
	for i, p := range pfxs {
		out[i] = p + "\x00" + parts
	}
	return out
}

// RouteOf returns the overlay route for read values.
func (idx *CacheIndex) RouteOf(values []any) (Route, bool) {
	if idx.prefix == "" {
		return idx.eq.OfValues(values)
	}
	pfx, ok := values[0].(string)
	if !ok {
		return nil, false
	}
	if len(idx.eq.Columns) == 0 {
		return pfx, true
	}
	parts, ok := idx.eq.PartsOf(values[1:])
	if !ok {
		return nil, false
	}
	return pfx + "\x00" + parts, true
}

// Size returns the number of non-empty entries.
func (idx *CacheIndex) Size() int { return len(idx.entries) }

// Statement builds the SQL query reading the entry for values by the mirrored table index.
func (idx *CacheIndex) Statement(values []any) Statement {
	var params []sqlite.SqliteValue
	if idx.prefix == "" {
		return Statement{SQL: idx.sel + " WHERE " + strings.Join(idx.eq.Condition(values, &params), " AND "), Params: params}
	}
	terms := make([]string, 0, len(idx.eq.Columns)+1+len(idx.eq.where))
	for i, col := range idx.eq.Columns {
		params = append(params, ToSqlite(normalizeCacheScalar(values[i+1])))
		terms = append(terms, Quote(col)+" = ?")
	}
	pfx, _ := values[0].(string)
	terms = append(terms, prefixRangeSQL(idx.prefix, pfx, &params))
	terms = append(terms, idx.eq.WhereTerms(&params)...)
	return Statement{SQL: idx.sel + " WHERE " + strings.Join(terms, " AND "), Params: params}
}

func (idx *CacheIndex) keyOfValues(values []any) (any, bool) {
	if idx.prefix == "" {
		return idx.eq.OfValues(values)
	}
	pfx, ok := values[0].(string)
	if !ok {
		return nil, false
	}
	if len(idx.eq.Columns) == 0 {
		return pfx, true
	}
	id, held := idx.interner.ID(pfx)
	if !held {
		return nil, false
	}
	parts, ok := idx.eq.PartsOf(values[1:])
	if !ok {
		return nil, false
	}
	return strconv.FormatInt(id, 36) + ":" + parts, true
}

func (idx *CacheIndex) prefixKey(pfx string, row CachedRow) any {
	if len(idx.eq.Columns) == 0 {
		return pfx
	}
	id, _ := idx.interner.ID(pfx)
	return strconv.FormatInt(id, 36) + ":" + idx.eq.PartsOfRow(row)
}

func (idx *CacheIndex) unfileAt(key any, rowKey RowKey) {
	entry := idx.entries[key]
	if entry == nil {
		return
	}
	delete(entry.rows, rowKey)
	if len(entry.rows) > 0 {
		return
	}
	delete(idx.entries, key)
	if entry.hasPfx {
		idx.interner.Release(entry.prefix)
	}
}

func prefixRangeSQL(column, prefix string, params *[]sqlite.SqliteValue) string {
	name := Quote(column)
	*params = append(*params, prefix)
	if !strings.HasSuffix(prefix, prefixSeparator) {
		return name + " = ?"
	}
	upper, ok := PrefixUpperBound(prefix)
	if !ok {
		return name + " >= ?"
	}
	*params = append(*params, upper)
	return name + " >= ? AND " + name + " < ?"
}

// PrefixesOf returns every `/`-ending prefix of value, plus value itself if it does not end in `/`.
func PrefixesOf(value string) []string {
	var out []string
	for offset := 0; ; {
		at := strings.Index(value[offset:], prefixSeparator) //portlint:allow utf16units prefixSeparator is ASCII 0x00 byte delimiter; byte offset matches UTF-16 boundary
		if at < 0 {
			break
		}
		end := offset + at + len(prefixSeparator)
		out = append(out, value[:end])
		offset = end
	}
	if !strings.HasSuffix(value, prefixSeparator) {
		out = append(out, value)
	}
	return out
}

// MirroredIndex finds the primary key ("primary key") or declared table index whose leading columns are
// `leading` (in any order) followed by `then` (in exact order).
func MirroredIndex(definition *TableDefinition, leading, then []string) (string, bool) {
	type candidate struct {
		name string
		cols []string
	}
	candidates := make([]candidate, 0, 1+len(definition.Indexes))
	candidates = append(candidates, candidate{name: "primary key", cols: definition.Key})
	for _, idx := range definition.Indexes {
		cols := slices.Clone(idx.Columns)
		for _, k := range definition.Key {
			if !slices.Contains(cols, k) {
				cols = append(cols, k)
			}
		}
		candidates = append(candidates, candidate{name: idx.Name, cols: cols})
	}
	for _, cand := range candidates {
		if len(cand.cols) < len(leading)+len(then) {
			continue
		}
		head := map[string]bool{}
		for _, c := range cand.cols[:len(leading)] {
			head[c] = true
		}
		ok := true
		for _, c := range leading {
			if !head[c] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		for i, c := range then {
			if cand.cols[len(leading)+i] != c {
				ok = false
				break
			}
		}
		if ok {
			return cand.name, true
		}
	}
	return "", false
}

// PatchedRowsMap returns a merged map of adopted rows with overlay patches applied.
func PatchedRowsMap(adopted map[RowKey]CachedRow, patches map[RowKey]overlayPending) map[RowKey]CachedRow {
	out := make(map[RowKey]CachedRow, len(adopted)+len(patches))
	maps.Copy(out, adopted)
	for k, p := range patches {
		if p.row == nil {
			delete(out, k)
		} else {
			out[k] = p.row
		}
	}
	return out
}
