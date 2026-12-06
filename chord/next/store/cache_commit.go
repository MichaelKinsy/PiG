package store

import (
	"fmt"
	"sync"

	"github.com/MichaelKinsy/PiG/chord/next/data"
)

// Ports packages/chord/src/store/cache-commit.ts (ERNDL-1389, design §10 "Cached tables"):
// One owner's commit feed: self.SubscribeCommit(listener) in a factory calls listener once per adopted commit that
// changed any of the attempt's caches, with all of them, after every cache of the commit adopted it and its per-table
// listeners ran, inside the commit's publication.

// CommitChanges exposes one adopted commit's changes to the caches of one object (self.SubscribeCommit).
type CommitChanges interface {
	// Changes returns this commit's changes to cache, one of this object's caches (empty if unchanged).
	// Returns an invalid/args error if cache belongs to another object.
	Changes(cache *TableCache) ([]CacheChange, error)
}

// CommitListener receives one adopted commit's changes across an object's caches.
type CommitListener func(commit CommitChanges)

// CacheChanges pairs one cache with its changes in an adopted commit.
type CacheChanges struct {
	Cache   *TableCache
	Changes []CacheChange
}

type commitSubscription struct {
	listener CommitListener
}

// CommitFeed holds the commit listeners of one owner's caches, in declaration order; its caches hold it.
type CommitFeed struct {
	mu            sync.Mutex
	subscriptions []*commitSubscription
	subSet        map[*commitSubscription]struct{}
	report        func(error)
}

// NewCommitFeed constructs an empty CommitFeed.
func NewCommitFeed() *CommitFeed {
	return &CommitFeed{
		subSet: map[*commitSubscription]struct{}{},
	}
}

// Listening reports whether this feed has at least one listener; an owner with none costs a commit nothing.
func (f *CommitFeed) Listening() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	n := len(f.subSet)
	f.mu.Unlock()
	return n > 0
}

// Listen registers listener to receive each adopted commit's changes until End is called.
func (f *CommitFeed) Listen(listener CommitListener) {
	if listener == nil {
		return
	}
	sub := &commitSubscription{listener: listener}
	f.mu.Lock()
	f.subscriptions = append(f.subscriptions, sub)
	f.subSet[sub] = struct{}{}
	f.mu.Unlock()
}

// Start sets the error reporter (host.batch.ReportListener) once caches load.
func (f *CommitFeed) Start(report func(error)) {
	f.mu.Lock()
	f.report = report
	f.mu.Unlock()
}

// Tell notifies all active listeners with changed (each cache belonging to this owner, with changes).
// A listener that panics is removed and reported via report, and the commit stands.
func (f *CommitFeed) Tell(changed []CacheChanges) {
	f.mu.Lock()
	subs := make([]*commitSubscription, 0, len(f.subscriptions))
	for _, sub := range f.subscriptions {
		if _, ok := f.subSet[sub]; ok {
			subs = append(subs, sub)
		}
	}
	report := f.report
	f.mu.Unlock()

	commit := &commitView{changed: changed, feed: f}
	for _, sub := range subs {
		f.mu.Lock()
		_, active := f.subSet[sub]
		f.mu.Unlock()
		if !active {
			continue
		}
		var caught error
		func() {
			defer func() {
				if r := recover(); r != nil {
					if err, ok := r.(error); ok {
						caught = err
					} else {
						caught = fmt.Errorf("%v", r)
					}
				}
			}()
			sub.listener(commit)
		}()
		if caught != nil {
			f.mu.Lock()
			delete(f.subSet, sub)
			f.mu.Unlock()
			if report != nil {
				report(caught)
			}
		}
	}
}

// End drops all listeners when the owner attempt ends.
func (f *CommitFeed) End() {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.subscriptions = nil
	clear(f.subSet)
	f.mu.Unlock()
}

// TellOwners notifies each owner in changed once with all of its changed caches, in the order of each owner's first
// changed cache. Allocates nothing when no owner has a commit listener.
func TellOwners(changed []CacheChanges) {
	var order []*CommitFeed
	var byOwner map[*CommitFeed][]CacheChanges
	for i := range changed {
		commits := changed[i].Cache.Commits
		if !commits.Listening() {
			continue
		}
		if byOwner == nil {
			byOwner = map[*CommitFeed][]CacheChanges{}
		}
		if _, exists := byOwner[commits]; !exists {
			order = append(order, commits)
		}
		byOwner[commits] = append(byOwner[commits], changed[i])
	}
	for _, commits := range order {
		commits.Tell(byOwner[commits])
	}
}

type commitView struct {
	changed []CacheChanges
	feed    *CommitFeed
}

func (c *commitView) Changes(cache *TableCache) ([]CacheChange, error) {
	if cache == nil {
		return nil, data.Invalid(data.ReasonArgs, "cache is nil")
	}
	for i := range c.changed {
		if c.changed[i].Cache == cache {
			return c.changed[i].Changes, nil
		}
	}
	if cache.Commits != c.feed {
		return nil, data.Invalid(data.ReasonArgs, cache.Label+" is not a cache of this object")
	}
	return nil, nil
}
