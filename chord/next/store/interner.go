package store

import "sync"

// Ports packages/chord/src/store/interner.ts (ERNDL-1354, design §10 "Cached tables"):
// one string per distinct value of key and index columns, each with a monotonically increasing short id
// used to build composite row keys. Numbers are never reused after release so a key built from a released
// id names no row ever after.

type internedEntry struct {
	value   string
	id      int64
	holders int
}

// Interner holds one owner's interned string values (shared across an attempt's caches).
type Interner struct {
	mu     sync.RWMutex
	values map[string]*internedEntry
	next   int64
}

// NewInterner creates an empty Interner.
func NewInterner() *Interner {
	return &Interner{values: map[string]*internedEntry{}}
}

// Acquire interns value and increments its hold count, returning the canonical string.
func (in *Interner) Acquire(value string) string {
	in.mu.Lock()
	defer in.mu.Unlock()
	if found, ok := in.values[value]; ok {
		found.holders++
		return found.value
	}
	in.values[value] = &internedEntry{value: value, id: in.next, holders: 1}
	in.next++
	return value
}

// Release decrements value's hold count; the last release deletes it from the interner.
func (in *Interner) Release(value string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	found := in.values[value]
	if found == nil {
		return
	}
	found.holders--
	if found.holders == 0 {
		delete(in.values, value)
	}
}

// ID returns value's short numeric id while held, or (0, false) if nothing holds it.
func (in *Interner) ID(value string) (int64, bool) {
	in.mu.RLock()
	defer in.mu.RUnlock()
	found, ok := in.values[value]
	if !ok {
		return 0, false
	}
	return found.id, true
}

// Size returns how many distinct values are currently held.
func (in *Interner) Size() int {
	in.mu.RLock()
	defer in.mu.RUnlock()
	return len(in.values)
}
