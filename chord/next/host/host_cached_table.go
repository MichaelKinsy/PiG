package host

import (
	"context"
	"fmt"

	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/store"
)

// Ports packages/chord/src/host/cached-table.ts (ERNDL-1354, design §10 "Cached tables"):
// an attempt's declared cached tables, sharing one interner, loaded before activation completes and ended at teardown.

type attemptCaches struct {
	store    *store.ChordStore
	interner *store.Interner
	commits  *store.CommitFeed
	caches   []*store.TableCache
}

func newAttemptCaches(chordStore *store.ChordStore, commits *store.CommitFeed) *attemptCaches {
	return &attemptCaches{
		store:    chordStore,
		interner: store.NewInterner(),
		commits:  commits,
	}
}

func (ac *attemptCaches) declare(definition *store.TableDefinition, table string, spec store.CacheSpec, label string) (*store.TableCache, error) {
	for _, existing := range ac.caches {
		if existing.Table == table {
			return nil, fmt.Errorf(`%s: table "%s" is cached twice`, label, definition.Name)
		}
	}
	cache, err := store.NewTableCache(definition, table, spec, ac.interner, label, ac.commits)
	if err != nil {
		return nil, err
	}
	ac.caches = append(ac.caches, cache)
	return cache, nil
}

func (ac *attemptCaches) owns(value any) (*store.TableCache, bool) {
	if ac == nil {
		return nil, false
	}
	cache, ok := value.(*store.TableCache)
	if !ok || cache == nil {
		return nil, false
	}
	for _, existing := range ac.caches {
		if existing == cache {
			return cache, true
		}
	}
	return nil, false
}

func (ac *attemptCaches) load(report func(error), ctx context.Context) error {
	ac.commits.Start(report)
	for _, cache := range ac.caches {
		if err := cache.Load(ac.store, report, ctx); err != nil {
			return err
		}
	}
	return nil
}

func (ac *attemptCaches) end(err *data.ChordError) {
	for _, cache := range ac.caches {
		cache.End(ac.store, err)
	}
}
