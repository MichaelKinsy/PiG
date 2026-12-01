package store

import (
	"slices"
	"strings"

	"github.com/MichaelKinsy/PiG/chord/sqlite"
)

// Ports packages/chord/src/store/cache-ordered.ts (ERNDL-1354, design §10 "Cached tables").

// NoOrderedRows is the shared empty slice returned for an absent ordered entry.
var NoOrderedRows = []CachedRow{}

// OrderColumn is one column of an effective order.
type OrderColumn struct {
	Name string
	Text bool
}

// Shifts counts splices and array slots moved during an adoption.
type Shifts struct {
	Splices int
	Slots   int
}

// OrderedIndex maintains a sorted flat slice of rows per byEq entry.
type OrderedIndex struct {
	Name    string
	Mirrors string
	eq      *EqKey
	order   []OrderColumn
	sign    int
	entries map[any][]CachedRow
	sel     string
	live    func() error
}

// NewOrderedIndex creates an OrderedIndex.
func NewOrderedIndex(name, mirrors string, eq *EqKey, order []OrderColumn, direction, sel string, live func() error) *OrderedIndex {
	sign := 1
	if direction == "desc" {
		sign = -1
	}
	return &OrderedIndex{
		Name:    name,
		Mirrors: mirrors,
		eq:      eq,
		order:   order,
		sign:    sign,
		entries: map[any][]CachedRow{},
		sel:     sel,
		live:    live,
	}
}

// Rows returns the adopted sorted rows for values (or NoOrderedRows).
func (ord *OrderedIndex) Rows(values ...any) ([]CachedRow, error) {
	if err := ord.live(); err != nil {
		return nil, err
	}
	return ord.RowsOf(values), nil
}

// RowsOf returns the adopted sorted rows for values without a liveness check.
func (ord *OrderedIndex) RowsOf(values []any) []CachedRow {
	entry, ok := ord.eq.OfValues(values)
	if !ok {
		return NoOrderedRows
	}
	rows := ord.entries[entry]
	if rows == nil {
		return NoOrderedRows
	}
	return rows
}

// Load appends row unsorted during activation load; Settle sorts once at the end.
func (ord *OrderedIndex) Load(row CachedRow) {
	if !ord.eq.Admits(row) {
		return
	}
	entry := ord.eq.OfRow(row)
	ord.entries[entry] = append(ord.entries[entry], row)
}

// Settle sorts every loaded entry once.
func (ord *OrderedIndex) Settle() {
	for _, rows := range ord.entries {
		slices.SortFunc(rows, ord.Compare)
	}
}

// File splices row into its entry at its sorted position.
func (ord *OrderedIndex) File(row CachedRow, shifts *Shifts) {
	if !ord.eq.Admits(row) {
		return
	}
	entry := ord.eq.OfRow(row)
	rows := ord.entries[entry]
	at := ord.place(rows, row)
	rows = slices.Insert(rows, at, row)
	ord.entries[entry] = rows
	shifts.Splices++
	shifts.Slots += len(rows) - 1 - at
}

// Unfile removes row from its entry, dropping empty entries.
func (ord *OrderedIndex) Unfile(row CachedRow, shifts *Shifts) {
	if !ord.eq.Admits(row) {
		return
	}
	entry := ord.eq.OfRow(row)
	rows := ord.entries[entry]
	at := ord.slotOf(rows, row)
	rows = slices.Delete(rows, at, at+1)
	shifts.Splices++
	shifts.Slots += len(rows) - at
	if len(rows) == 0 {
		delete(ord.entries, entry)
	} else {
		ord.entries[entry] = rows
	}
}

// Replace updates before with after in place when slot is unchanged, shifts minimal slice when reordered, or moves entries.
func (ord *OrderedIndex) Replace(before, after CachedRow, shifts *Shifts) {
	admitted := ord.eq.Admits(before)
	if admitted != ord.eq.Admits(after) || !ord.eq.Same(before, after) {
		ord.Unfile(before, shifts)
		ord.File(after, shifts)
		return
	}
	if !admitted {
		return
	}
	entry := ord.eq.OfRow(before)
	rows := ord.entries[entry]
	from := ord.slotOf(rows, before)
	var place int
	if ord.Compare(before, after) == 0 {
		place = from + 1
	} else {
		place = ord.place(rows, after)
	}
	to := place
	if place > from {
		to = place - 1
	}
	if to == from {
		rows[from] = after
		return
	}
	if to > from {
		copy(rows[from:to], rows[from+1:to+1])
	} else {
		copy(rows[to+1:from+1], rows[to:from])
	}
	rows[to] = after
	shifts.Splices++
	if to > from {
		shifts.Slots += to - from
	} else {
		shifts.Slots += from - to
	}
}

// RoutesOf returns the single overlay route if row is admitted.
func (ord *OrderedIndex) RoutesOf(row CachedRow) []Route {
	if !ord.eq.Admits(row) {
		return nil
	}
	return []Route{ord.eq.OfRow(row)}
}

// RouteOf returns the overlay route for read values.
func (ord *OrderedIndex) RouteOf(values []any) (Route, bool) {
	return ord.eq.OfValues(values)
}

// Patched overlays group patches onto the adopted entry in sorted order.
func (ord *OrderedIndex) Patched(values []any, patches map[RowKey]overlayPending, adopted func(RowKey) CachedRow) []CachedRow {
	entry, ok := ord.eq.OfValues(values)
	rows := slices.Clone(ord.RowsOf(values))
	if ok {
		for key := range patches {
			before := adopted(key)
			if before == nil || !ord.eq.Admits(before) || ord.eq.OfRow(before) != entry {
				continue
			}
			at := ord.slotOf(rows, before)
			if at >= 0 && at < len(rows) {
				rows = slices.Delete(rows, at, at+1)
			}
		}
	}
	for _, p := range patches {
		if p.row != nil {
			at := ord.place(rows, p.row)
			rows = slices.Insert(rows, at, p.row)
		}
	}
	return rows
}

// Size returns the number of non-empty entries.
func (ord *OrderedIndex) Size() int { return len(ord.entries) }

// Compare compares a and b under the effective total order and direction.
func (ord *OrderedIndex) Compare(a, b CachedRow) int {
	for _, col := range ord.order {
		x := normalizeCacheScalar(a[col.Name])
		y := normalizeCacheScalar(b[col.Name])
		if x == y {
			continue
		}
		var cmp int
		if col.Text {
			xs, _ := x.(string)
			ys, _ := y.(string)
			cmp = CompareText(xs, ys)
		} else {
			cmp = compareCacheScalar(x, y)
		}
		if cmp != 0 {
			return cmp * ord.sign
		}
	}
	return 0
}

func compareCacheScalar(x, y any) int {
	switch xv := x.(type) {
	case int64:
		yv, _ := y.(int64)
		if xv < yv {
			return -1
		}
		if xv > yv {
			return 1
		}
		return 0
	case float64:
		yv, _ := y.(float64)
		if xv < yv {
			return -1
		}
		if xv > yv {
			return 1
		}
		return 0
	case bool:
		yv, _ := y.(bool)
		if !xv && yv {
			return -1
		}
		if xv && !yv {
			return 1
		}
		return 0
	}
	return 0
}

// Statement builds the SQL query reading the entry in order.
func (ord *OrderedIndex) Statement(values []any) Statement {
	var params []sqlite.SqliteValue
	where := strings.Join(ord.eq.Condition(values, &params), " AND ")
	if len(ord.order) == 0 {
		return Statement{SQL: ord.sel + " WHERE " + where, Params: params}
	}
	dir := "ASC"
	if ord.sign < 0 {
		dir = "DESC"
	}
	parts := make([]string, len(ord.order))
	for i, col := range ord.order {
		parts[i] = Quote(col.Name) + " " + dir
	}
	return Statement{SQL: ord.sel + " WHERE " + where + " ORDER BY " + strings.Join(parts, ", "), Params: params}
}

func (ord *OrderedIndex) slotOf(rows []CachedRow, row CachedRow) int {
	return ord.place(rows, row) - 1
}

func (ord *OrderedIndex) place(rows []CachedRow, row CachedRow) int {
	low, high := 0, len(rows)
	for low < high {
		mid := int(uint(low+high) >> 1)
		if ord.Compare(rows[mid], row) <= 0 {
			low = mid + 1
		} else {
			high = mid
		}
	}
	return low
}
