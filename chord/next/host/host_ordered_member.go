package host

import (
	"context"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/state"
)

// Ports packages/chord/src/host/ordered-member.ts (ERNDL-1317).

type resolvedOrderedKind uint8

const (
	resolvedOrderedSource resolvedOrderedKind = iota
	resolvedOrderedLoading
	resolvedOrderedFailed
)

// ResolvedOrdered is where resolving an ordered member's path stands (D125): the instance's source, or why there is
// none, by state.
type ResolvedOrdered struct {
	Kind   resolvedOrderedKind
	Source *OrderedSource
	Err    error
}

// OrderedRows is the runtime representation of an ordered member (ERNDL-1317): implemented by *OrderedSource
// (self.Ordered) and *ReferenceOrdered (ref.Ordered).
type OrderedRows interface {
	orderedRows()
}

// ReferenceOrdered is an ordered member of a reference: the source of its object's serving instance, and its declaration.
type ReferenceOrdered struct {
	binding *binding
	// Member is its name in the reference's contract.
	Member string
	// Data is its declaration, as the reference's contract (its version) has it: the order its lists keep.
	Data *contracts.OrderedData
}

func (*ReferenceOrdered) orderedRows() {}

// Label is the member in errors and reports.
func (r *ReferenceOrdered) Label() string {
	return r.binding.label() + `: ordered "` + r.Member + `"`
}

// Provider is its provider in a list's kept end: the reference's object.
func (r *ReferenceOrdered) Provider() string {
	return r.binding.label()
}

// Resolve reports where its path stands.
func (r *ReferenceOrdered) Resolve() ResolvedOrdered {
	return r.binding.resolveOrdered(r.Member)
}

func (r *ReferenceOrdered) follow(follower QueryFollower) {
	r.binding.followQueries(follower)
}

func (r *ReferenceOrdered) unfollow(follower QueryFollower) {
	r.binding.unfollowQueries(follower)
}

// GivenOrdered is a reference's ordered member as a list was given it.
type GivenOrdered struct {
	Member   *ReferenceOrdered
	batch    *state.Batch
	follower givenFollower
}

var (
	_ givenSource   = (*GivenOrdered)(nil)
	_ QueryFollower = (*GivenOrdered)(nil)
)

func newGivenOrdered(member *ReferenceOrdered, batch *state.Batch) *GivenOrdered {
	return &GivenOrdered{Member: member, batch: batch}
}

func (g *GivenOrdered) batchOf() *state.Batch { return g.batch }

func (g *GivenOrdered) argumentsSource() state.DeriveSource { return nil }

func (g *GivenOrdered) opening(_ context.Context) (any, *Opened) {
	resolved := g.Member.Resolve()
	if resolved.Kind == resolvedOrderedSource {
		return resolved.Source, nil
	}
	return nil, &Opened{Kind: OpenedWaiting, Err: resolved.Err}
}

func (g *GivenOrdered) now(_ context.Context) (any, targetOutcome, error) {
	resolved := g.Member.Resolve()
	switch resolved.Kind {
	case resolvedOrderedSource:
		return resolved.Source, targetOK, nil
	case resolvedOrderedLoading:
		return nil, targetGap, nil
	default:
		return nil, targetFailed, resolved.Err
	}
}

func (g *GivenOrdered) argumentsPending() bool { return false }

func (g *GivenOrdered) follow(follower givenFollower) {
	g.follower = follower
	g.Member.follow(g)
}

func (g *GivenOrdered) demand()   {}
func (g *GivenOrdered) undemand() {}

func (g *GivenOrdered) Release() {
	g.Member.unfollow(g)
	g.follower = nil
}

func (g *GivenOrdered) QueriesChanged(change QueriesChange) {
	if change.Kind == QueriesInstance && g.follower != nil {
		g.follower.moved()
	}
}
