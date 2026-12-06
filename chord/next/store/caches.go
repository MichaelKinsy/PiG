package store

import "sync"

// Ports packages/chord/src/store/caches.ts (ERNDL-1354, design §10 "Cached tables"):
// the store's registry of active TableCaches by SQL table name.

// Caches maps SQL table names to the live TableCache keeping each table current. One per store.
type Caches struct {
	mu      sync.RWMutex
	byTable map[string]*TableCache
}

// NewCaches creates an empty Caches registry.
func NewCaches() *Caches {
	return &Caches{byTable: map[string]*TableCache{}}
}

// Get returns the active cache keeping table current, or nil.
func (c *Caches) Get(table string) *TableCache {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.byTable[table]
}

// Register registers cache for its table's SQL name.
func (c *Caches) Register(cache *TableCache) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byTable[cache.Table] = cache
}

// Unregister removes cache if it is still the registered cache for its table.
func (c *Caches) Unregister(cache *TableCache) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byTable[cache.Table] == cache {
		delete(c.byTable, cache.Table)
	}
}
