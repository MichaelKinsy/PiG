package agent

// Ports packages/env/daemon/src/agent/visitors.rs

import (
	"sync"
	"sync/atomic"
)

const (
	// MaxVisitorSockets caps anonymous WebSocket channels per machine (of Radius' 32).
	MaxVisitorSockets = 8
	// MaxVisitorRequests caps anonymous HTTP requests per machine (of Radius' 128).
	MaxVisitorRequests = 32
)

// VisitKind is what an anonymous visitor opened.
type VisitKind int

const (
	VisitSocket VisitKind = iota
	VisitRequest
)

type visitEntry struct {
	forward string
	kind    VisitKind
	ended   *atomic.Bool
	end     func()
}

// Visitors tracks active anonymous visitor channels by forward.
type Visitors struct {
	mu     sync.Mutex
	next   uint64
	visits map[uint64]visitEntry
}

// NewVisitors returns an empty Visitors tracker.
func NewVisitors() *Visitors {
	return &Visitors{visits: map[uint64]visitEntry{}}
}

// Visit is an admitted visitor channel; call Release when the channel ends.
type Visit struct {
	visitors *Visitors
	key      uint64
	ended    *atomic.Bool
	once     sync.Once
}

// Ended reports whether the visit was taken (the forward changed or was removed).
func (v *Visit) Ended() bool { return v.ended.Load() }

// Release removes the visit from its tracker, freeing its slot.
func (v *Visit) Release() {
	v.once.Do(func() {
		v.visitors.mu.Lock()
		delete(v.visitors.visits, v.key)
		v.visitors.mu.Unlock()
	})
}

// Admit admits a visit of kind to forward (with end callback), returning nil if at capacity.
func (v *Visitors) Admit(forward string, kind VisitKind, end func()) *Visit {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.visits == nil {
		v.visits = map[uint64]visitEntry{}
	}
	limit := MaxVisitorRequests
	if kind == VisitSocket {
		limit = MaxVisitorSockets
	}
	count := 0
	for _, entry := range v.visits {
		if entry.kind == kind {
			count++
		}
	}
	if count >= limit {
		return nil
	}
	v.next++
	key := v.next
	ended := &atomic.Bool{}
	v.visits[key] = visitEntry{
		forward: forward,
		kind:    kind,
		ended:   ended,
		end:     end,
	}
	return &Visit{visitors: v, key: key, ended: ended}
}

// Take removes all visits for forward, marks them ended, and returns their end callbacks to invoke without locks.
func (v *Visitors) Take(forward string) []func() {
	v.mu.Lock()
	defer v.mu.Unlock()
	var ends []func()
	for key, entry := range v.visits {
		if entry.forward == forward {
			entry.ended.Store(true)
			if entry.end != nil {
				ends = append(ends, entry.end)
			}
			delete(v.visits, key)
		}
	}
	return ends
}
