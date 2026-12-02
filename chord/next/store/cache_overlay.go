package store

import (
	"iter"

	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/sqlite"
)

// Ports packages/chord/src/store/cache-overlay.ts (ERNDL-1354, design §10 "Cached tables").

// CheckScope gates reads through a step check's CheckRead while the check runs.
type CheckScope struct {
	Open bool
}

type overlayPending struct {
	row CachedRow
}

// cacheFiling is implemented by *CacheIndex and *OrderedIndex for overlay recording.
type cacheFiling interface {
	RoutesOf(row CachedRow) []Route
}

// CacheOverlay holds the pending changes of one commit group to one TableCache before COMMIT/adoption.
type CacheOverlay struct {
	Transaction sqlite.SqliteExecutor
	rows        map[RowKey]overlayPending
	entries     map[cacheFiling]map[Route]map[RowKey]overlayPending
}

// NewCacheOverlay creates an overlay bound to transaction.
func NewCacheOverlay(transaction sqlite.SqliteExecutor) *CacheOverlay {
	return &CacheOverlay{
		Transaction: transaction,
		rows:        map[RowKey]overlayPending{},
		entries:     map[cacheFiling]map[Route]map[RowKey]overlayPending{},
	}
}

// Row returns the pending state for key, or (nil, false) if untouched in this group.
func (ov *CacheOverlay) Row(key RowKey) (CachedRow, bool) {
	p, ok := ov.rows[key]
	if !ok {
		return nil, false
	}
	return p.row, true
}

// Patches returns the pending patches for index+entry, or nil if untouched.
func (ov *CacheOverlay) Patches(index cacheFiling, entry Route) map[RowKey]overlayPending {
	m := ov.entries[index]
	if m == nil {
		return nil
	}
	return m[entry]
}

// Record records one step's change into the overlay.
func (ov *CacheOverlay) Record(change CacheChange, filings []cacheFiling) {
	ov.rows[change.Key] = overlayPending{row: change.After}
	for _, idx := range filings {
		if change.Before != nil {
			for _, route := range idx.RoutesOf(change.Before) {
				ov.patch(idx, route, change.Key, nil)
			}
		}
		if change.After != nil {
			for _, route := range idx.RoutesOf(change.After) {
				ov.patch(idx, route, change.Key, change.After)
			}
		}
	}
}

func (ov *CacheOverlay) patch(index cacheFiling, entry Route, key RowKey, row CachedRow) {
	byEntry := ov.entries[index]
	if byEntry == nil {
		byEntry = map[Route]map[RowKey]overlayPending{}
		ov.entries[index] = byEntry
	}
	byKey := byEntry[entry]
	if byKey == nil {
		byKey = map[RowKey]overlayPending{}
		byEntry[entry] = byKey
	}
	byKey[key] = overlayPending{row: row}
}

// CacheView reads a TableCache through a commit group's overlay while scope is open.
type CacheView struct {
	cache   *TableCache
	overlay *CacheOverlay
	scope   *CheckScope
}

// NewCacheView builds a CacheView over cache and optional overlay gated by scope.
func NewCacheView(cache *TableCache, overlay *CacheOverlay, scope *CheckScope) *CacheView {
	return &CacheView{cache: cache, overlay: overlay, scope: scope}
}

func (v *CacheView) assertOpen() error {
	if !v.scope.Open {
		return data.Invalid(data.ReasonArgs, v.cache.Label+": read through a step check's read after the check")
	}
	return nil
}

// Get returns the row for key as of adopted + group overlay.
func (v *CacheView) Get(key map[string]any) (CachedRow, error) {
	if err := v.assertOpen(); err != nil {
		return nil, err
	}
	rk, ok := v.cache.KeyOfKey(key)
	if !ok {
		return nil, nil
	}
	if v.overlay != nil {
		if row, found := v.overlay.Row(rk); found {
			return row, nil
		}
	}
	return v.cache.Adopted(rk), nil
}

// Index returns a read handle for named index through the overlay.
func (v *CacheView) Index(name string) (*CacheViewIndex, error) {
	idx, err := v.cache.Index(name)
	if err != nil {
		return nil, err
	}
	return &CacheViewIndex{view: v, idx: idx}, nil
}

// Ordered returns a read handle for named ordered index through the overlay.
func (v *CacheView) Ordered(name string) (*CacheViewOrdered, error) {
	ord, err := v.cache.Ordered(name)
	if err != nil {
		return nil, err
	}
	return &CacheViewOrdered{view: v, ord: ord}, nil
}

// Size returns the row count as of adopted + group overlay.
func (v *CacheView) Size() (int, error) {
	if err := v.assertOpen(); err != nil {
		return 0, err
	}
	size := v.cache.AdoptedSize()
	if v.overlay != nil {
		for k, p := range v.overlay.rows {
			adopted := v.cache.HasAdopted(k)
			if p.row != nil && !adopted {
				size++
			} else if p.row == nil && adopted {
				size--
			}
		}
	}
	return size, nil
}

// Rows returns an iterator over every row as the group's steps so far leave it (ERNDL-1395):
// without an overlay the adopted rows' iterator; with one, adopted rows unchanged by the overlay
// followed by present overlay rows (O(adopted keys + overlay keys)).
func (v *CacheView) Rows() (iter.Seq[CachedRow], error) {
	if err := v.assertOpen(); err != nil {
		return nil, err
	}
	if v.overlay == nil {
		return v.cache.AdoptedRows(), nil
	}
	overlay := v.overlay
	return func(yield func(CachedRow) bool) {
		for key := range v.cache.AdoptedKeys() {
			if _, changed := overlay.rows[key]; !changed {
				if !yield(v.cache.Adopted(key)) {
					return
				}
			}
		}
		for _, pending := range overlay.rows {
			if pending.row != nil {
				if !yield(pending.row) {
					return
				}
			}
		}
	}, nil
}

// CacheViewIndex reads one byEq/byPrefix index through a CacheView.
type CacheViewIndex struct {
	view *CacheView
	idx  *CacheIndex
}

// Get returns the entry rows for values through the overlay.
func (vi *CacheViewIndex) Get(values ...any) (map[RowKey]CachedRow, error) {
	if err := vi.view.assertOpen(); err != nil {
		return nil, err
	}
	adopted := vi.idx.RowsOf(values)
	if vi.view.overlay == nil {
		return adopted, nil
	}
	route, ok := vi.idx.RouteOf(values)
	if !ok {
		return adopted, nil
	}
	patches := vi.view.overlay.Patches(vi.idx, route)
	if patches == nil {
		return adopted, nil
	}
	return PatchedRowsMap(adopted, patches), nil
}

// CacheViewOrdered reads one ordered index through a CacheView.
type CacheViewOrdered struct {
	view *CacheView
	ord  *OrderedIndex
}

// Rows returns the sorted entry rows for values through the overlay.
func (vo *CacheViewOrdered) Rows(values ...any) ([]CachedRow, error) {
	if err := vo.view.assertOpen(); err != nil {
		return nil, err
	}
	if vo.view.overlay == nil {
		return vo.ord.RowsOf(values), nil
	}
	route, ok := vo.ord.RouteOf(values)
	if !ok {
		return vo.ord.RowsOf(values), nil
	}
	patches := vo.view.overlay.Patches(vo.ord, route)
	if patches == nil {
		return vo.ord.RowsOf(values), nil
	}
	return vo.ord.Patched(values, patches, vo.view.cache.Adopted), nil
}
