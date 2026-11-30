package host

// pi: packages/chord/src/host/query-reader.ts
// Ports packages/chord/src/host/query-reader.ts (slice 14 §3.2, ERNDL-1242): the readers of named queries, what
// `self.liveQuery`, `self.count` and `self.list` have in common.

import (
	"context"
	"fmt"
	"sync"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/state"
	"github.com/MichaelKinsy/PiG/chord/next/store"
)

// The kinds of GivenArguments: a value, or a watchable the arguments follow.
const (
	GivenFixed     = "fixed"
	GivenFollowing = "following"
)

// GivenArguments are the arguments a factory gave a reader: a value (Kind GivenFixed, Value), or a watchable the
// arguments follow (Kind GivenFollowing, Source; a constant source never changes).
type GivenArguments struct {
	Kind   string
	Value  delta.JsonValue
	Source state.DeriveSource
}

// The kinds of Opened.
const (
	OpenedReady   = "ready"
	OpenedLoading = "loading"
	OpenedWaiting = "waiting"
	OpenedBroken  = "broken"
)

// Opened is how opening a reader ended.
type Opened struct {
	Kind string
	Err  error
}

// Reading is what a reader reads through and feeds: a live query, a count, a list.
type Reading interface {
	state.SourceHandle
	Ready() bool
	Failure() error
	Open(target any, ctx context.Context) (load func())
	Fail(err error, ctx context.Context)
	Retire()
	Pause()
	Arm(demand state.Demand)
	Detach(err error)
}

// givenSource is what a reader was given (*GivenQuery or *GivenOrdered).
type givenSource interface {
	batchOf() *state.Batch
	argumentsSource() state.DeriveSource
	opening(ctx context.Context) (any, *Opened)
	now(ctx context.Context) (any, targetOutcome, error)
	argumentsPending() bool
	follow(follower givenFollower)
	demand()
	undemand()
	Release()
}

// liveReading adapts *store.LiveQuery to Reading.
type liveReading struct{ *store.LiveQuery }

func newLiveReading(live *store.LiveQuery) Reading { return liveReading{live} }

func (r liveReading) Open(target any, ctx context.Context) func() {
	load := r.LiveQuery.Open(target.(store.LiveTarget), ctx)
	return func() { load() }
}

type pendingRead struct {
	load    func()
	waiters []chan struct{}
}

type readerState uint8

const (
	readerDeclared readerState = iota
	readerOpening
	readerReading
	readerPaused
	readerWaiting
	readerClosed
)

type targetOutcome uint8

const (
	targetOK targetOutcome = iota
	targetGap
	targetFailed
)

// reader is one reader of an attempt: opened before the attempt goes live when something follows it, armed afterwards
// to run only while followed (ERNDL-1242), and closed at its end.
type reader struct {
	given    givenSource
	reading  Reading
	wake     func()
	spawn    func(task func())
	state    readerState
	ctx      context.Context
	pending  *pendingRead
	draining bool
	drains   sync.WaitGroup
}

var (
	_ state.Demand  = (*reader)(nil)
	_ givenFollower = (*reader)(nil)
)

func newReader(given givenSource, reading Reading, wake func(), spawn func(task func())) *reader {
	return &reader{given: given, reading: reading, wake: wake, spawn: spawn, state: readerDeclared}
}

func (r *reader) source() Reading { return r.reading }

// sourceKey returns the underlying source pointer (*store.LiveQuery or *list) as checked.state holds it.
func (r *reader) sourceKey() any {
	if lr, ok := r.reading.(liveReading); ok {
		return lr.LiveQuery
	}
	return r.reading
}

func (r *reader) argumentsSource() state.DeriveSource { return r.given.argumentsSource() }

// wanted reports whether something follows its source when its attempt opens its readers; begins opening and demands
// its arguments source at once. Inside a section.
func (r *reader) wanted(ctx context.Context) bool {
	if r.reading.Followers() == 0 {
		return false
	}
	r.begin(ctx)
	return true
}

// Open opens the read and waits for its first run to settle; called off the host's section.
func (r *reader) Open(ctx context.Context) (opened func() Opened) {
	var refused *Opened
	var done chan struct{}
	r.given.batchOf().Section(func() {
		switch r.state {
		case readerDeclared:
			r.begin(ctx)
		case readerPaused:
			r.reopen()
		}
		if r.state == readerOpening {
			target, notTarget := r.given.opening(ctx)
			if notTarget != nil {
				refused = notTarget
				return
			}
			r.state = readerReading
			done = r.enqueue(r.reading.Open(target, ctx))
		}
	})
	if done != nil {
		<-done
	}
	return func() Opened {
		if refused != nil {
			return *refused
		}
		switch failure := r.reading.Failure(); {
		case r.reading.Ready():
			return Opened{Kind: OpenedReady}
		case failure == nil:
			return Opened{Kind: OpenedLoading}
		default:
			return Opened{Kind: OpenedWaiting, Err: failure}
		}
	}
}

// Arm arms this reader after its attempt's reader step so it reads only while followed. Inside a section.
func (r *reader) Arm(ctx context.Context) {
	switch r.state {
	case readerDeclared:
		r.ctx = ctx
		r.given.follow(r)
		r.state = readerPaused
	case readerOpening:
		r.state = readerWaiting
	}
	r.reading.Arm(r)
}

// Resume starts reading again when something follows a paused reader. Inside a section.
func (r *reader) Resume() {
	if r.state != readerPaused {
		return
	}
	r.given.demand()
	r.tryRead()
}

// Pause stops reading when nothing follows the reader. Inside a section.
func (r *reader) Pause() {
	if r.state != readerReading && r.state != readerWaiting && r.state != readerOpening {
		return
	}
	r.state = readerPaused
	r.given.undemand()
	r.drop()
	r.reading.Pause()
}

// Close ends the reader with its attempt. Inside a section.
func (r *reader) Close(err error) {
	prev := r.state
	r.state = readerClosed
	if prev == readerOpening || prev == readerReading || prev == readerWaiting {
		r.given.undemand()
	}
	r.given.Release()
	r.drop()
	r.reading.Detach(err)
}

func (r *reader) reopen() {
	r.given.demand()
	r.state = readerOpening
}

func (r *reader) begin(ctx context.Context) {
	r.ctx = ctx
	r.given.follow(r)
	r.given.demand()
	r.state = readerOpening
}

func (r *reader) tryRead() {
	if r.given.argumentsPending() {
		r.state = readerWaiting
		return
	}
	target, outcome := r.targetNow(r.ctx)
	if outcome != targetOK {
		r.state = readerWaiting
		return
	}
	r.state = readerReading
	r.enqueue(r.reading.Open(target, r.ctx))
}

func (r *reader) gone() {
	if r.state == readerReading {
		r.drop()
		r.reading.Retire()
	}
}

func (r *reader) moved() {
	switch r.state {
	case readerOpening:
		r.wake()
	case readerWaiting:
		r.tryRead()
	case readerReading:
		r.reread()
	}
}

func (r *reader) reread() {
	target, outcome := r.targetNow(r.ctx)
	switch outcome {
	case targetGap:
		r.drop()
		r.reading.Retire()
	case targetOK:
		r.enqueue(r.reading.Open(target, r.ctx))
	}
}

func (r *reader) targetNow(ctx context.Context) (any, targetOutcome) {
	target, outcome, err := r.given.now(ctx)
	if outcome == targetFailed {
		r.drop()
		r.reading.Fail(err, ctx)
		return nil, targetFailed
	}
	return target, outcome
}

func (r *reader) enqueue(load func()) chan struct{} {
	if r.pending == nil {
		r.pending = &pendingRead{}
	}
	r.pending.load = load
	done := make(chan struct{})
	r.pending.waiters = append(r.pending.waiters, done)
	if !r.draining {
		r.draining = true
		r.drains.Add(1)
		r.spawn(r.drain)
	}
	return done
}

func (r *reader) drop() {
	if r.pending == nil {
		return
	}
	for _, each := range r.pending.waiters {
		close(each)
	}
	r.pending = nil
}

func (r *reader) drain() {
	defer r.drains.Done()
	for {
		var next *pendingRead
		r.given.batchOf().Section(func() {
			next = r.pending
			r.pending = nil
			if next == nil {
				r.draining = false
			}
		})
		if next == nil {
			return
		}
		next.load()
		for _, each := range next.waiters {
			close(each)
		}
	}
}

func (r *reader) settle() { r.drains.Wait() }

type givenFollower interface {
	moved()
	gone()
}

// GivenQuery is a named query with the arguments a factory gave it.
type GivenQuery struct {
	Handle   NamedQueryHandle
	args     GivenArguments
	batch    *state.Batch
	read     string
	hasRead  bool
	follower givenFollower
	source   state.SourceHandle
	checking bool
}

var (
	_ state.Dependent = (*GivenQuery)(nil)
	_ QueryFollower   = (*GivenQuery)(nil)
)

func NewGivenQuery(handle NamedQueryHandle, args GivenArguments, batch *state.Batch) *GivenQuery {
	return &GivenQuery{Handle: handle, args: args, batch: batch}
}

var _ givenSource = (*GivenQuery)(nil)

func (g *GivenQuery) batchOf() *state.Batch { return g.batch }

func (g *GivenQuery) opening(ctx context.Context) (any, *Opened) {
	resolved := g.Handle.Resolve()
	if resolved.Kind != ResolvedQueryFound {
		return nil, &Opened{Kind: OpenedWaiting, Err: resolved.Err}
	}
	if g.argumentsPending() {
		return nil, &Opened{Kind: OpenedLoading}
	}
	args, err := g.readArguments()
	if err != nil {
		opened := g.openingFailure(err)
		return nil, &opened
	}
	target, err := g.targetAt(resolved.Query, args, ctx)
	if err != nil {
		return nil, &Opened{Kind: OpenedBroken, Err: err}
	}
	return target, nil
}

func (g *GivenQuery) now(ctx context.Context) (any, targetOutcome, error) {
	resolved := g.Handle.Resolve()
	if resolved.Kind == ResolvedQueryLoading {
		return nil, targetGap, nil
	}
	if resolved.Kind == ResolvedQueryFailed {
		return nil, targetFailed, resolved.Err
	}
	target, err := g.targetOf(resolved.Query, ctx)
	if err != nil {
		return nil, targetFailed, err
	}
	return target, targetOK, nil
}

func (g *GivenQuery) argumentsSource() state.DeriveSource {
	if g.args.Kind == GivenFollowing {
		return g.args.Source
	}
	return nil
}

func (g *GivenQuery) targetOf(provided *OwnQuery, ctx context.Context) (store.LiveTarget, error) {
	args, err := g.readArguments()
	if err != nil {
		return store.LiveTarget{}, err
	}
	return g.targetAt(provided, args, ctx)
}

func (g *GivenQuery) readArguments() (delta.JsonValue, error) {
	g.hasRead = false
	return g.value()
}

func (g *GivenQuery) openingFailure(err error) Opened {
	origin := failureOriginCompute
	if g.args.Kind == GivenFollowing {
		origin = failureOriginOf(g.args.Source)
	}
	switch origin {
	case failureOriginDependency:
		return Opened{Kind: OpenedWaiting, Err: err}
	case failureOriginUnattached:
		const rule = "a reader's arguments read references, registries, writables and earlier reads"
		read := data.AsChordError(err, g.Handle.Label()).Message
		message := fmt.Sprintf(`query %q: %s, not a followed source or a native (%s)`, g.Handle.Label(), rule, read)
		return Opened{Kind: OpenedBroken, Err: data.Invalid(data.ReasonArgs, message)}
	default:
		return Opened{Kind: OpenedBroken, Err: err}
	}
}

func (g *GivenQuery) targetAt(provided *OwnQuery, args delta.JsonValue, ctx context.Context) (store.LiveTarget, error) {
	target, err := provided.Target(args, ctx)
	if err != nil {
		return store.LiveTarget{}, err
	}
	g.read, g.hasRead = target.Sharing.Args, true
	return target, nil
}

func (g *GivenQuery) argumentsPending() bool {
	if g.args.Kind != GivenFollowing {
		return false
	}
	handle, ok := g.args.Source.(state.SourceHandle)
	if !ok || !state.Valueless(handle) {
		return false
	}
	g.hasRead = false
	return true
}

func (g *GivenQuery) follow(follower givenFollower) {
	g.follower = follower
	g.Handle.FollowQueries(g)
}

func (g *GivenQuery) demand() {
	if g.args.Kind != GivenFollowing {
		return
	}
	handle, ok := g.args.Source.(state.SourceHandle)
	if !ok {
		return
	}
	g.source = handle
	handle.DependentSet().Add(g)
	handle.Follow()
}

func (g *GivenQuery) undemand() {
	g.hasRead = false
	if g.source == nil {
		return
	}
	src := g.source
	g.source = nil
	src.DependentSet().Delete(g)
	src.Unfollow()
}

func (g *GivenQuery) Release() {
	g.Handle.UnfollowQueries(g)
	g.follower = nil
}

func (g *GivenQuery) QueriesChanged(change QueriesChange) {
	if !g.Handle.Concerns(change) || g.follower == nil {
		return
	}
	if change.Kind == QueriesGone {
		g.follower.gone()
	} else {
		g.follower.moved()
	}
}

func (g *GivenQuery) Invalidate() {
	if g.checking {
		return
	}
	g.checking = true
	g.batch.Flushing(func(ctx context.Context) error {
		g.checking = false
		if g.source == nil {
			return nil
		}
		now, hasNow := "", false
		if args, err := g.value(); err == nil {
			if key, err := canonicalJSONOnly(args, ctx); err == nil {
				now, hasNow = key, true
			}
		}
		if (!hasNow || now != g.read || !g.hasRead) && g.follower != nil {
			g.follower.moved()
		}
		return nil
	})
}

func (g *GivenQuery) SourceRetired(map[state.Dependent]struct{}) {}

func (g *GivenQuery) value() (delta.JsonValue, error) {
	if g.args.Kind == GivenFixed {
		return g.args.Value, nil
	}
	return g.args.Source.Value()
}

type failureOriginKind uint8

const (
	failureOriginDependency failureOriginKind = iota
	failureOriginCompute
	failureOriginUnattached
)

func failureOriginOf(source state.DeriveInput) failureOriginKind {
	for at := source; ; {
		if _, ok := at.(*followSource); ok {
			return failureOriginUnattached
		}
		d, ok := at.(*state.Derive)
		if !ok {
			return failureOriginDependency
		}
		var failing state.DeriveInput
		for _, s := range d.Sources() {
			if _, err := s.DeriveValue(); err != nil {
				failing = s
				break
			}
		}
		if failing == nil {
			return failureOriginCompute
		}
		at = failing
	}
}
