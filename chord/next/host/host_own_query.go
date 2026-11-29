package host

// Ports packages/chord/src/host/own-query.ts (ERNDL-1242, design §11 "Followed members and demand").

import (
	"context"

	"github.com/MichaelKinsy/PiG/chord/next/state"
	"github.com/MichaelKinsy/PiG/chord/next/store"
)

// ownLiveQuery is one own live query of an attempt (`self.query`): its source and what it reads.
type ownLiveQuery struct {
	live    *store.LiveQuery
	target  store.LiveTarget
	owner   state.FramedOwner
	spawn   func(task func())
	ctx     context.Context
	reading bool
}

var _ state.Demand = (*ownLiveQuery)(nil)

func newOwnLiveQuery(live *store.LiveQuery, target store.LiveTarget, owner state.FramedOwner, spawn func(task func())) *ownLiveQuery {
	return &ownLiveQuery{live: live, target: target, owner: owner, spawn: spawn}
}

// load runs its first load before its object goes live (called off-section via awaitTask; reading marked inside section).
func (q *ownLiveQuery) load(ctx context.Context) error {
	return q.live.Load(q.target, ctx)
}

// markReading sets reading = true inside a section when its first load begins.
func (q *ownLiveQuery) markReading() {
	q.reading = true
}

// reportAbandoned reports a failure of an abandoned load once it finishes.
func (q *ownLiveQuery) reportAbandoned(err error) {
	if err != nil {
		q.owner.Report(state.HandedOut(err))
	}
}

// arm makes this query read only while something follows it, starting now if something does.
func (q *ownLiveQuery) arm(ctx context.Context) {
	q.ctx = ctx
	q.live.Arm(q)
}

// Resume runs its window again when something follows it.
func (q *ownLiveQuery) Resume() {
	if q.reading {
		return
	}
	q.reading = true
	load := q.live.Open(q.target, q.ctx)
	q.spawn(func() { load() })
}

// Pause drops its read from the store's index and clears its rows when nothing follows it.
func (q *ownLiveQuery) Pause() {
	if !q.reading {
		return
	}
	q.reading = false
	q.live.Pause()
}

// detach ends its reads for good when its attempt ends.
func (q *ownLiveQuery) detach(err error) {
	q.live.Detach(err)
}
