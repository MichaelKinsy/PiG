package host

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/MichaelKinsy/PiG/chord"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/internal/nexttest"
	"github.com/MichaelKinsy/PiG/chord/next/registries"
	"github.com/MichaelKinsy/PiG/chord/next/state"
)

// Ports packages/chord/test/host/follow.test.ts: the cases that need a FollowSource, a Batch and the loop only (the
// describe "ends during activation and in one batch (review regressions)", whose cases build a FollowSource of their
// own). The other cases serve an object through a whole host (`loaded`, `serve`, `get`): they wait for the host core.
// Own tests below mirror them on FollowSource, a Derive and the fake runtime, each naming the case it mirrors.

// followRuntime is a runtime with synchronous observers, as Durable's views have them (follow.test.ts `Runtime`). Its
// state belongs to the loop: every method but attach runs in a section; attach is what FollowSource.attach calls.
type followRuntime struct {
	loop      sectionLoop
	value     *delta.JsonObject
	observers []FollowObserver[any]
	// attachments and detached count the attach calls and the detaches.
	attachments int
	detached    int
	// gate, when set, holds every attachment until it is closed (an attachment that takes time); entered gets one value
	// once an attachment registered its observer.
	gate    chan struct{}
	entered chan struct{}
	absent  bool
}

func newFollowRuntime(loop sectionLoop) *followRuntime {
	return &followRuntime{loop: loop, value: memberCount(0), entered: make(chan struct{}, 16)}
}

func (r *followRuntime) attach(observer FollowObserver[any], _ context.Context) (*FollowAttachment[delta.JsonValue], error) {
	var gate chan struct{}
	r.loop.Run(func() {
		r.observers = append(r.observers, observer)
		r.attachments++
		gate = r.gate
	})
	r.entered <- struct{}{}
	if gate != nil {
		<-gate
	}
	var absent bool
	var value *delta.JsonObject
	r.loop.Run(func() { absent, value = r.absent, r.value })
	if absent {
		return nil, nil
	}
	return &FollowAttachment[delta.JsonValue]{
		Value: value,
		Detach: func() {
			r.loop.Run(func() {
				for i, each := range r.observers {
					if each == observer {
						r.observers = append(r.observers[:i], r.observers[i+1:]...)
						break
					}
				}
				r.detached++
			})
		},
	}, nil
}

// set is one change: every observer advanced with its ops.
func (r *followRuntime) set(n float64, retired bool) {
	r.loop.Run(func() {
		r.value = memberCount(n)
		for _, observer := range append([]FollowObserver[any]{}, r.observers...) {
			observer.Advance(chord.WatchCall[delta.JsonValue]{
				Kind:    chord.WatchCallValue,
				Value:   r.value,
				Ops:     []delta.Op{{"s", delta.Path{"n"}, n}},
				Retired: retired,
			}, memberBackground)
		}
	})
}

// end is the runtime ending every observer.
func (r *followRuntime) end(end chord.WatchEnd) {
	r.loop.Run(func() {
		observers := append([]FollowObserver[any]{}, r.observers...)
		r.observers = nil
		for _, observer := range observers {
			observer.End(end)
		}
	})
}

// counts is how often the runtime attached and detached.
func (r *followRuntime) counts() [2]int {
	var counts [2]int
	r.loop.Run(func() { counts = [2]int{r.attachments, r.detached} })
	return counts
}

// followedRuntime is a followed source of a runtime and the ends its owner was told.
type followedRuntime struct {
	source *followSource
	ended  *[]chord.WatchEnd
}

// follow makes the followed source of runtime on h (not attached yet).
func (h *memberHarness) follow(runtime *followRuntime, label string) followedRuntime {
	var ends []chord.WatchEnd
	owner := followOwner{label: label, ctx: memberBackground, ended: func(end chord.WatchEnd) { ends = append(ends, end) }}
	return followedRuntime{source: newFollowSource(runtime.attach, owner, h.batch, h.loop), ended: &ends}
}

// summed is a derive over two followed sources, its computes counted (follow.test.ts `served`'s `sum`).
type summed struct {
	derive   *state.Derive
	computes *int
}

func (h *memberHarness) sum(t *testing.T, left, right *followSource) summed {
	t.Helper()
	computes := 0
	derive := state.NewDerive([]any{left, right}, func(values []any) (delta.JsonValue, error) {
		computes++
		return values[0].(*delta.JsonObject).Value("n").(float64) + values[1].(*delta.JsonObject).Value("n").(float64), nil
	}, h.batch)
	err := derive.Attach(func(source any, _ int) (state.DeriveInput, error) { return source.(state.DeriveInput), nil }, func(error) {})
	if err != nil {
		t.Fatalf("attach derive: %v", err)
	}
	return summed{derive: derive, computes: &computes}
}

// attachBoth attaches the sources of a and b, as the activation does, and returns the sum over them.
func (h *memberHarness) attachBoth(t *testing.T, a, b *followRuntime) (left, right followedRuntime, sum summed) {
	t.Helper()
	left, right = h.follow(a, "app.view(): follow #1"), h.follow(b, "app.view(): follow #2")
	for _, each := range []followedRuntime{left, right} {
		if err := each.source.attach(memberBackground); err != nil {
			t.Fatalf("attach: %v", err)
		}
	}
	return left, right, h.sum(t, left.source, right.source)
}

func (h *memberHarness) watch(t *testing.T, source state.SourceHandle) chord.WatchHandle[delta.JsonValue] {
	t.Helper()
	var watch chord.WatchHandle[delta.JsonValue]
	var err error
	h.loop.Run(func() { watch, err = source.Watch(memberBackground) })
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	return watch
}

func (h *memberHarness) read(t *testing.T, source state.DeriveSource) delta.JsonValue {
	t.Helper()
	var value delta.JsonValue
	var err error
	h.loop.Run(func() { value, err = source.Value() })
	if err != nil {
		t.Fatalf("value: %v", err)
	}
	return value
}

// valueCall is a value call as a watch's listener gets it: a call without ops carries a nil slice (Pi's `[]`).
func valueCall(value delta.JsonValue, retired bool, ops ...delta.Op) chord.WatchCall[delta.JsonValue] {
	return chord.WatchCall[delta.JsonValue]{Kind: chord.WatchCallValue, Value: value, Ops: ops, Retired: retired}
}

func setOp(n float64) delta.Op { return delta.Op{"s", delta.Path{"n"}, n} }

func expectCalls(t *testing.T, got, want []chord.WatchCall[delta.JsonValue]) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("calls = %#v, want %#v", got, want)
	}
}

func expectEqual(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %#v, want %#v", what, got, want)
	}
}

// packages/chord/test/host/follow.test.ts:206 › ends during activation and in one batch (review regressions) › an end before the attachment resolved
// keeps the attachment's value on the source
func TestEndsDuringActivationAndInOneBatchAnEndBeforeTheAttachmentResolvedKeepsTheAttachmentsValueOnTheSource(t *testing.T) {
	h := newMemberHarness(t)
	source := newFollowSource(
		func(observer FollowObserver[any], _ context.Context) (*FollowAttachment[delta.JsonValue], error) {
			h.loop.Run(func() { observer.End(chord.WatchEnd{Kind: chord.WatchEnded}) })
			return &FollowAttachment[delta.JsonValue]{Value: memberCount(7), Detach: func() {}}, nil
		},
		followOwner{label: "early end", ctx: memberBackground, ended: func(chord.WatchEnd) {}},
		h.batch, h.loop,
	)
	if err := source.attach(memberBackground); err != nil {
		t.Fatalf("attach: %v", err)
	}
	expectEqual(t, "value", h.read(t, source), delta.JsonValue(memberCount(7)))
}

// packages/chord/test/host/follow.test.ts:270 › ends during activation and in one batch (review regressions) › a retirement and an end inside one
// batch: the watch gets the retirement, then ends
func TestEndsDuringActivationAndInOneBatchARetirementAndAnEndInsideOneBatchTheWatchGetsTheRetirementThenEnds(t *testing.T) {
	h := newMemberHarness(t)
	var observer FollowObserver[any]
	source := newFollowSource(
		func(attached FollowObserver[any], _ context.Context) (*FollowAttachment[delta.JsonValue], error) {
			observer = attached
			return &FollowAttachment[delta.JsonValue]{Value: memberCount(7), Detach: func() {}}, nil
		},
		followOwner{label: "retirement", ctx: memberBackground, ended: func(chord.WatchEnd) {}},
		h.batch, h.loop,
	)
	if err := source.attach(memberBackground); err != nil {
		t.Fatalf("attach: %v", err)
	}
	watch := h.watch(t, source)
	calls := nexttest.ChangesOf(watch)
	h.commit(t, func() {
		observer.Advance(valueCall(memberCount(7), true), memberBackground)
		observer.End(chord.WatchEnd{Kind: chord.WatchEnded})
	})
	<-watch.Closed()
	expectEqual(t, "end", watch.End(), chord.WatchEnd{Kind: chord.WatchEnded})
	expectCalls(t, calls.Items(), []chord.WatchCall[delta.JsonValue]{valueCall(memberCount(7), true)})
}

// packages/chord/test/host/follow.test.ts:292 › ends during activation and in one batch (review regressions) › a call and an end outside a batch with
// nothing watching: a later watch opens at the value and ends
func TestEndsDuringActivationAndInOneBatchACallAndAnEndOutsideABatchWithNothingWatchingALaterWatchOpensAtTheValueAndEnds(t *testing.T) {
	h := newMemberHarness(t)
	var observer FollowObserver[any]
	source := newFollowSource(
		func(attached FollowObserver[any], _ context.Context) (*FollowAttachment[delta.JsonValue], error) {
			observer = attached
			return &FollowAttachment[delta.JsonValue]{Value: memberCount(0), Detach: func() {}}, nil
		},
		followOwner{label: "unwatched", ctx: memberBackground, ended: func(chord.WatchEnd) {}},
		h.batch, h.loop,
	)
	if err := source.attach(memberBackground); err != nil {
		t.Fatalf("attach: %v", err)
	}
	h.loop.Run(func() {
		observer.Advance(valueCall(memberCount(1), true, setOp(1)), memberBackground)
		observer.End(chord.WatchEnd{Kind: chord.WatchEnded})
	})
	h.delivered()
	watch := h.watch(t, source)
	expectEqual(t, "watch value", watch.Value(), delta.JsonValue(memberCount(1)))
	<-watch.Closed()
	expectEqual(t, "end", watch.End(), chord.WatchEnd{Kind: chord.WatchEnded})
	h.loop.Run(source.detach)
}

// The calls of a runtime on a goroutine of its own (a Durable Harness closing) enter a section of the host's loop themselves:
// the owner is told of the end inside one, as it is when the call comes from a section.
func TestFollowObserverCallsFromAnotherGoroutineEnterASectionOfTheLoop(t *testing.T) {
	h := newMemberHarness(t)
	runtime := newFollowRuntime(h.loop)
	var inSection atomic.Bool
	var told atomic.Int32
	owner := followOwner{label: "app.follow", ctx: memberBackground, ended: func(chord.WatchEnd) {
		inSection.Store(h.loop.onLoop())
		told.Add(1)
	}}
	source := newFollowSource(runtime.attach, owner, h.batch, h.loop)
	h.loop.Run(func() {
		if err := source.attach(memberBackground); err != nil {
			t.Fatal(err)
		}
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		followObserverOf{source: source}.End(chord.WatchEnd{Kind: chord.WatchFailed, Error: errors.New("session closed")})
	}()
	<-done
	if told.Load() != 1 || !inSection.Load() {
		t.Fatalf("the owner was told %d times, inside a section: %v; want once, inside one", told.Load(), inSection.Load())
	}
}

// Own test, mirrors follow.test.ts › types › infers the value type from the attachment, without a type argument: a
// runtime's own observe is typed by its value, and FollowAttach carries only that type.
func TestFollowAttachIsTypedByItsAttachment(t *testing.T) {
	var attach FollowAttach[*delta.JsonObject] = func(FollowObserver[any], context.Context) (*FollowAttachment[*delta.JsonObject], error) {
		return &FollowAttachment[*delta.JsonObject]{Value: memberCount(1), Detach: func() {}}, nil
	}
	attached, err := attach(nil, memberBackground)
	if err != nil || attached.Value.Value("n") != float64(1) {
		t.Fatalf("attach = %v, %v", attached, err)
	}
}

// Compile-time form of follow.test.ts › types › infers the value type from the attachment, without a type argument
// (expectTypeOf(a).toEqualTypeOf<Watchable<Count>>()): self.Follow takes a FollowAttach of delta.JsonValue and returns a
// Watchable of delta.JsonValue, so a caller names no type argument and the result needs no assertion. The declaration
// fails to compile when either side of Follow changes type.
var _ func(Self, FollowAttach[delta.JsonValue]) chord.Watchable[delta.JsonValue] = Self.Follow

// Own test, mirrors follow.test.ts › calls › inside a running batch: one frame per commit, and a derive over two views
// computes once with both.
func TestFollowCallsInsideARunningBatchOneFramePerCommitAndADeriveOverTwoViewsComputesOnceWithBoth(t *testing.T) {
	h := newMemberHarness(t)
	a, b := newFollowRuntime(h.loop), newFollowRuntime(h.loop)
	left, _, sum := h.attachBoth(t, a, b)
	calls := nexttest.ChangesOf(h.watch(t, left.source))
	sums := nexttest.ChangesOf(h.watch(t, sum.derive))
	before := *sum.computes
	h.commit(t, func() {
		a.set(1, false)
		a.set(2, false)
		b.set(10, false)
	})
	h.delivered()
	expectCalls(t, calls.Items(), []chord.WatchCall[delta.JsonValue]{valueCall(memberCount(2), false, setOp(1), setOp(2))})
	expectEqual(t, "sums", nexttest.ValuesOf(sums.Items()), []any{float64(12)})
	expectEqual(t, "computes", *sum.computes-before, 1)
}

// Own test, mirrors follow.test.ts › calls › outside any batch: queued and applied in one batch on the next microtask.
func TestFollowCallsOutsideAnyBatchQueuedAndAppliedInOneBatchOnTheNextMicrotask(t *testing.T) {
	h := newMemberHarness(t)
	a, b := newFollowRuntime(h.loop), newFollowRuntime(h.loop)
	left, _, sum := h.attachBoth(t, a, b)
	sums := nexttest.ChangesOf(h.watch(t, sum.derive))
	before := *sum.computes
	var during delta.JsonValue
	h.loop.Run(func() {
		a.set(1, false)
		b.set(2, false)
		during, _ = left.source.Value()
	})
	expectEqual(t, "value in the section of the calls", during, delta.JsonValue(memberCount(0)))
	expectEqual(t, "value after the microtask", h.read(t, left.source), delta.JsonValue(memberCount(1)))
	h.delivered()
	expectEqual(t, "sums", nexttest.ValuesOf(sums.Items()), []any{float64(3)})
	expectEqual(t, "computes", *sum.computes-before, 1)
}

// Own test, mirrors follow.test.ts › calls › before the attachment resolved: applied in order on its value.
func TestFollowCallsBeforeTheAttachmentResolvedAppliedInOrderOnItsValue(t *testing.T) {
	h := newMemberHarness(t)
	a := newFollowRuntime(h.loop)
	a.gate = make(chan struct{})
	left := h.follow(a, "app.view(): follow #1")
	attached := make(chan error, 1)
	h.loop.Go(func() { attached <- left.source.attach(memberBackground) })
	<-a.entered
	a.set(5, false)
	a.set(6, false)
	close(a.gate)
	if err := <-attached; err != nil {
		t.Fatalf("attach: %v", err)
	}
	expectEqual(t, "value", h.read(t, left.source), delta.JsonValue(memberCount(6)))
}

// Own test, mirrors follow.test.ts › activation › an absent address fails the activation transient; a failed activation
// detaches what attached.
func TestFollowActivationAnAbsentAddressFailsAndAFailedActivationDetachesWhatAttached(t *testing.T) {
	h := newMemberHarness(t)
	a, b := newFollowRuntime(h.loop), newFollowRuntime(h.loop)
	b.absent = true
	left, right := h.follow(a, "app.view(): follow #1"), h.follow(b, "app.view(): follow #2")
	if err := left.source.attach(memberBackground); err != nil {
		t.Fatalf("attach a: %v", err)
	}
	err := right.source.attach(memberBackground)
	chordErr, ok := data.IsChordErrorCode(err, data.CodeUnavailable)
	if !ok || chordErr.Message != "app.view(): follow #2: the followed address is absent" {
		t.Fatalf("attach b = %v, want unavailable: the followed address is absent", err)
	}
	h.loop.Run(func() {
		left.source.detach()
		right.source.detach()
	})
	expectEqual(t, "a attached and detached", a.counts(), [2]int{1, 1})
}

// Own test: a followed source read before it attached fails not_ready (follow.ts `value`).
func TestFollowValueBeforeItAttachedIsNotReady(t *testing.T) {
	h := newMemberHarness(t)
	left := h.follow(newFollowRuntime(h.loop), "app.view(): follow #1")
	_, err := left.source.Value()
	chordErr, ok := data.IsChordErrorCode(err, data.CodeNotReady)
	if !ok || chordErr.Message != "app.view(): follow #1: a followed source read before it attached" {
		t.Fatalf("value = %v, want not_ready", err)
	}
}

// Own test, mirrors follow.test.ts › ends (R4) › failed: the live object fails transient once, reported, and its retry
// attaches again: the owner is told once and the value stays; the attempt's end detaches, a new attachment follows.
func TestFollowEndsFailedTheOwnerIsToldOnceTheValueStaysAndARetryAttachesAgain(t *testing.T) {
	h := newMemberHarness(t)
	a, b := newFollowRuntime(h.loop), newFollowRuntime(h.loop)
	left, _, _ := h.attachBoth(t, a, b)
	failure := chord.WatchEnd{Kind: chord.WatchFailed, Error: data.NewChordError(data.ChordErrorInit{Code: data.CodeUnavailable, Message: "session failed"}, nil)}
	a.end(failure)
	expectEqual(t, "ends told", *left.ended, []chord.WatchEnd{failure})
	expectEqual(t, "value", h.read(t, left.source), delta.JsonValue(memberCount(0)))
	// Its attempt's end detaches the source, which the runtime ended without detaching it.
	h.loop.Run(left.source.detach)
	retried := h.follow(a, "app.view(): follow #1")
	if err := retried.source.attach(memberBackground); err != nil {
		t.Fatalf("attach again: %v", err)
	}
	expectEqual(t, "a attached and detached", a.counts(), [2]int{2, 1})
	a.set(3, false)
	h.delivered()
	expectEqual(t, "value", h.read(t, retried.source), delta.JsonValue(memberCount(3)))
}

// Own test, mirrors follow.test.ts › ends (R4) › ended: final; a queued retirement reaches the watch first, the value
// stays, a new watch ends at once.
func TestFollowEndsEndedIsFinalAQueuedRetirementReachesTheWatchFirstTheValueStaysAndANewWatchEndsAtOnce(t *testing.T) {
	h := newMemberHarness(t)
	a, b := newFollowRuntime(h.loop), newFollowRuntime(h.loop)
	left, _, _ := h.attachBoth(t, a, b)
	watch := h.watch(t, left.source)
	calls := nexttest.ChangesOf(watch)
	h.loop.Run(func() {
		a.set(4, true)
		a.end(chord.WatchEnd{Kind: chord.WatchEnded})
	})
	<-watch.Closed()
	expectEqual(t, "end", watch.End(), chord.WatchEnd{Kind: chord.WatchEnded})
	expectCalls(t, calls.Items(), []chord.WatchCall[delta.JsonValue]{valueCall(memberCount(4), true, setOp(4))})
	expectEqual(t, "value", h.read(t, left.source), delta.JsonValue(memberCount(4)))
	late := h.watch(t, left.source)
	expectEqual(t, "late value", late.Value(), delta.JsonValue(memberCount(4)))
	<-late.Closed()
	expectEqual(t, "late end", late.End(), chord.WatchEnd{Kind: chord.WatchEnded})
	expectEqual(t, "reported", h.reported(), []state.BatchError{})
	expectEqual(t, "ends told", *left.ended, []chord.WatchEnd{{Kind: chord.WatchEnded}})
}

// Own test, mirrors follow.test.ts › ends during activation and in one batch › an %s end before the attachment resolved
// fails the activation transient: the owner is told at once, the attachment that arrives is still detached with the
// source.
func TestFollowAnEndBeforeTheAttachmentResolvedTellsTheOwnerAndTheAttachmentIsDetachedWithTheSource(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  chord.WatchEnd
	}{
		{"ended", chord.WatchEnd{Kind: chord.WatchEnded}},
		{"failed", chord.WatchEnd{Kind: chord.WatchFailed, Error: data.NewChordError(data.ChordErrorInit{Code: data.CodeUnavailable, Message: "early failure"}, nil)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMemberHarness(t)
			a := newFollowRuntime(h.loop)
			a.gate = make(chan struct{})
			left := h.follow(a, "app.view(): follow #1")
			attached := make(chan error, 1)
			h.loop.Go(func() { attached <- left.source.attach(memberBackground) })
			<-a.entered
			a.end(tc.end)
			close(a.gate)
			if err := <-attached; err != nil {
				t.Fatalf("attach: %v", err)
			}
			expectEqual(t, "ends told", *left.ended, []chord.WatchEnd{tc.end})
			h.loop.Run(left.source.detach)
			counts := a.counts()
			expectEqual(t, "detached", counts[1], counts[0])
		})
	}
}

// Own test, mirrors follow.test.ts › ends during activation and in one batch › an end while the object activates (after
// its sources attached) fails the activation transient: an `ended` end of an attached source tells its owner.
func TestFollowAnEndWhileTheObjectActivatesTellsTheOwner(t *testing.T) {
	h := newMemberHarness(t)
	a, b := newFollowRuntime(h.loop), newFollowRuntime(h.loop)
	left, _, _ := h.attachBoth(t, a, b)
	a.end(chord.WatchEnd{Kind: chord.WatchEnded})
	expectEqual(t, "ends told", *left.ended, []chord.WatchEnd{{Kind: chord.WatchEnded}})
}

// Own test, mirrors follow.test.ts › ends during activation and in one batch › an end outside a batch after calls of two
// views: the views of one commit are delivered together.
func TestFollowAnEndOutsideABatchAfterCallsOfTwoViewsTheViewsOfOneCommitAreDeliveredTogether(t *testing.T) {
	h := newMemberHarness(t)
	a, b := newFollowRuntime(h.loop), newFollowRuntime(h.loop)
	_, _, sum := h.attachBoth(t, a, b)
	sums := nexttest.ChangesOf(h.watch(t, sum.derive))
	before := *sum.computes
	h.loop.Run(func() {
		a.set(1, true)
		b.set(2, false)
		a.end(chord.WatchEnd{Kind: chord.WatchEnded})
	})
	h.delivered()
	expectEqual(t, "sums", nexttest.ValuesOf(sums.Items()), []any{float64(3)})
	expectEqual(t, "computes", *sum.computes-before, 1)
}

// Own test: a call of a detached source is dropped, and an attachment that arrives after its attempt detached the source
// is detached at once, leaving no value (follow.ts `attach`).
func TestFollowAnAttachmentArrivingAfterTheSourceWasDetachedIsDetachedAtOnce(t *testing.T) {
	h := newMemberHarness(t)
	a := newFollowRuntime(h.loop)
	a.gate = make(chan struct{})
	left := h.follow(a, "app.view(): follow #1")
	attached := make(chan error, 1)
	h.loop.Go(func() { attached <- left.source.attach(memberBackground) })
	<-a.entered
	h.loop.Run(left.source.detach)
	a.set(1, false)
	close(a.gate)
	if err := <-attached; err != nil {
		t.Fatalf("attach: %v", err)
	}
	expectEqual(t, "attached and detached", a.counts(), [2]int{1, 1})
	if _, err := left.source.Value(); err == nil {
		t.Fatalf("a source detached before its attachment arrived has a value")
	}
}

// Own test, mirrors follow.test.ts › GC › a source its runtime ended is still detached at the object's end, then
// collected.
func TestFollowASourceItsRuntimeEndedIsStillDetachedAtTheObjectsEndThenCollected(t *testing.T) {
	h := newMemberHarness(t)
	a := newFollowRuntime(h.loop)
	ref := func() weak.Pointer[followSource] {
		left := h.follow(a, "app.view(): follow #1")
		if err := left.source.attach(memberBackground); err != nil {
			t.Fatalf("attach: %v", err)
		}
		a.end(chord.WatchEnd{Kind: chord.WatchEnded})
		h.delivered()
		expectEqual(t, "detached before the object's end", a.counts()[1], 0)
		h.loop.Run(left.source.detach)
		expectEqual(t, "detached at the object's end", a.counts()[1], 1)
		return weak.Make(left.source)
	}()
	expectCollectedEventually(t, ref)
}

// Own test, mirrors follow.test.ts › GC › an ended object's followed sources are collected, and their observers
// detached.
func TestFollowAnEndedObjectsFollowedSourcesAreCollectedAndTheirObserversDetached(t *testing.T) {
	h := newMemberHarness(t)
	a := newFollowRuntime(h.loop)
	ref := func() weak.Pointer[followSource] {
		left := h.follow(a, "app.view(): follow #1")
		if err := left.source.attach(memberBackground); err != nil {
			t.Fatalf("attach: %v", err)
		}
		h.loop.Run(left.source.detach)
		return weak.Make(left.source)
	}()
	var observers int
	h.loop.Run(func() { observers = len(a.observers) })
	expectEqual(t, "observers", observers, 0)
	expectCollectedEventually(t, ref)
}

// Own test, mirrors follow.ts `subscribe` and `deliver`: a member source over a followed source passes its frames on, its
// watch ends `ended` once what the runtime gave is delivered, and a subscriber of an ended source ends at once (a
// reference's watch through its member source, follow.test.ts › ends (R4) › ended).
func TestFollowASubscriberOfAnEndedSourceEndsAtOnceAndAMemberSourceOverItEndsItsWatchesAfterTheirFrames(t *testing.T) {
	h := newMemberHarness(t)
	a := newFollowRuntime(h.loop)
	left := h.follow(a, "app.view(): follow #1")
	if err := left.source.attach(memberBackground); err != nil {
		t.Fatalf("attach: %v", err)
	}
	m := h.member(left.source)
	watch := h.watch(t, m)
	calls := nexttest.ChangesOf(watch)
	h.loop.Run(func() {
		a.set(1, false)
		a.end(chord.WatchEnd{Kind: chord.WatchEnded})
	})
	<-watch.Closed()
	expectEqual(t, "end", watch.End(), chord.WatchEnd{Kind: chord.WatchEnded})
	expectCalls(t, calls.Items(), []chord.WatchCall[delta.JsonValue]{valueCall(memberCount(1), false, setOp(1))})
	subscriber := &recorded{}
	h.loop.Run(func() { left.source.Subscribe(subscriber) })
	expectEqual(t, "events", subscriber.events, []any{"ended"})
}

// Own test, mirrors follow.test.ts › calls › before the attachment resolved: applied in order on its value, for an
// attachment whose value is older than the calls that came meanwhile (Durable's observation starts from the value at the
// attach call; the test's Runtime reads its value after its gate): the calls move the attachment's value on, in order,
// and calls of another kind are not applied.
func TestFollowCallsBeforeTheAttachmentResolvedMoveTheAttachmentsOlderValueOn(t *testing.T) {
	h := newMemberHarness(t)
	var observer FollowObserver[any]
	registered := make(chan struct{})
	gate := make(chan struct{})
	source := newFollowSource(
		func(attached FollowObserver[any], _ context.Context) (*FollowAttachment[delta.JsonValue], error) {
			observer = attached
			registered <- struct{}{}
			<-gate
			return &FollowAttachment[delta.JsonValue]{Value: memberCount(0), Detach: func() {}}, nil
		},
		followOwner{label: "stale", ctx: memberBackground, ended: func(chord.WatchEnd) {}},
		h.batch, h.loop,
	)
	attached := make(chan error, 1)
	h.loop.Go(func() { attached <- source.attach(memberBackground) })
	<-registered
	h.loop.Run(func() {
		observer.Advance(valueCall(memberCount(5), false, setOp(5)), memberBackground)
		observer.Advance(chord.WatchCall[delta.JsonValue]{Kind: chord.WatchCallFailed, Error: errors.New("ignored")}, memberBackground)
		observer.Advance(valueCall(memberCount(6), false, setOp(6)), memberBackground)
	})
	close(gate)
	if err := <-attached; err != nil {
		t.Fatalf("attach: %v", err)
	}
	expectEqual(t, "value", h.read(t, source), delta.JsonValue(memberCount(6)))
	h.loop.Run(source.detach)
}

// --- follow.test.ts on whole hosts -----------------------------------------------------------------------------------

var followView = mustContract(contracts.Local("app.view", contracts.LocalDeclaration{
	Params:  contracts.Params{},
	Version: 1, Members: []contracts.LocalEntry{contracts.Mem("a", kmSchema), contracts.Mem("sum", contracts.Int())},
}))

func followMs(n int) *time.Duration {
	d := time.Duration(n) * time.Millisecond
	return &d
}

// followServed is Pi's `served`: View following `a` and `b`, its `sum` a derive over both (its computes counted).
type followServed struct {
	Host     Host
	Errors   *hostErrors
	View     *Reference
	A, B     *followRuntime
	computes atomic.Int64
	loaded   chan error
}

func followSetup(s *followServed) func(h FacetHost, _ FacetSelf) error {
	return func(h FacetHost, _ FacetSelf) error {
		return h.Serve(followView, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
			left := self.Follow(s.A.attach)
			right := self.Follow(s.B.attach)
			sum := self.Derive([]any{left, right}, func(values []any) (delta.JsonValue, error) {
				s.computes.Add(1)
				return values[0].(*delta.JsonObject).Value("n").(float64) + values[1].(*delta.JsonObject).Value("n").(float64), nil
			})
			return contracts.MembersImplementation{
				State: map[string]chord.Watchable[delta.JsonValue]{"a": left, "sum": sum},
			}, nil
		}, ServeOptions{})
	}
}

// followRuntimes are the runtimes `a` and `b` on the loop the host will run on.
func followRuntimes() (*followRuntime, *followRuntime, *Loop) {
	loop := NewLoop()
	return newFollowRuntime(loop), newFollowRuntime(loop), loop
}

// followServeOn serves on a host whose loop is loop (the runtimes' own).
func followServeOn(t *testing.T, a, b *followRuntime, loop *Loop) *followServed {
	t.Helper()
	s := &followServed{A: a, B: b, loaded: make(chan error, 1)}
	s.Errors = &hostErrors{}
	s.Host = newHost(t, HostOptions{OnError: s.Errors.push, loop: loop})
	go func() {
		_, err := s.Host.Load([]HostFacet{{Name: "@test/app", Facet: DefineFacet(followSetup(s))}}, background)
		s.loaded <- err
	}()
	return s
}

func followFinish(t *testing.T, s *followServed) {
	t.Helper()
	must(t, <-s.loaded)
	var err error
	s.View, err = s.Host.Get(background, followView, jsonObject(), GetOptions{})
	must(t, err)
}

func followBatch(s *followServed) *state.Batch { return s.Host.(*chordHost).batch }

func followCalls(calls []chord.WatchCall[delta.JsonValue]) []any { return msCalls(calls) }

// packages/chord/test/host/follow.test.ts:80 › calls › inside a running batch: one frame per commit, and a derive over two views computes once with
// both.
func TestHostFollowCallsInsideARunningBatchOneFramePerCommitAndADeriveOverTwoViewsComputesOnceWithBoth(t *testing.T) {
	a, b, loop := followRuntimes()
	s := followServeOn(t, a, b, loop)
	followFinish(t, s)
	calls := kmWatch(t, s.View.Member("a"))
	sums := kmWatch(t, s.View.Member("sum"))
	before := s.computes.Load()
	loop.Run(func() {
		must(t, followBatch(s).Commit(func() error {
			a.set(1, false)
			a.set(2, false)
			b.set(10, false)
			return nil
		}, background))
	})
	deliveredOn(s.Host)
	nexttest.RequireJSONEqual(t, followCalls(calls.Items()), []any{
		[]any{"value", kmN(2), []any{[]any{"s", []any{"n"}, float64(1)}, []any{"s", []any{"n"}, float64(2)}}, false},
	})
	nexttest.RequireJSONEqual(t, nexttest.ValuesOf(sums.Items()), []any{float64(12)})
	if got := s.computes.Load() - before; got != 1 {
		t.Fatalf("computes = %d, want 1", got)
	}
}

// packages/chord/test/host/follow.test.ts:106 › calls › outside any batch: queued and applied in one batch on the next microtask.
func TestHostFollowCallsOutsideAnyBatchQueuedAndAppliedInOneBatchOnTheNextMicrotask(t *testing.T) {
	a, b, loop := followRuntimes()
	s := followServeOn(t, a, b, loop)
	followFinish(t, s)
	sums := kmWatch(t, s.View.Member("sum"))
	before := s.computes.Load()
	var seen any
	// One section: the calls are queued, the next microtask (the section's end) applies them.
	loop.Run(func() {
		a.set(1, false)
		b.set(2, false)
		seen = kmMember(t, s.View, "a")
	})
	nexttest.RequireJSONEqual(t, seen, kmN(0))
	deliveredOn(s.Host)
	nexttest.RequireJSONEqual(t, kmMember(t, s.View, "a"), kmN(1))
	nexttest.RequireJSONEqual(t, nexttest.ValuesOf(sums.Items()), []any{float64(3)})
	if got := s.computes.Load() - before; got != 1 {
		t.Fatalf("computes = %d, want 1", got)
	}
}

// packages/chord/test/host/follow.test.ts:119 › calls › before the attachment resolved: applied in order on its value.
func TestHostFollowCallsBeforeTheAttachmentResolvedAppliedInOrderOnItsValue(t *testing.T) {
	a, b, loop := followRuntimes()
	a.gate = make(chan struct{})
	s := followServeOn(t, a, b, loop)
	<-a.entered
	a.set(5, false)
	a.set(6, false)
	close(a.gate)
	followFinish(t, s)
	nexttest.RequireJSONEqual(t, kmMember(t, s.View, "a"), kmN(6))
}

// packages/chord/test/host/follow.test.ts:149 › activation › an absent address fails the activation transient; a failed activation detaches what
// attached.
func TestHostFollowActivationAnAbsentAddressFailsTheActivationTransientAFailedActivationDetachesWhatAttached(t *testing.T) {
	a, b, loop := followRuntimes()
	b.absent = true
	s := followServeOn(t, a, b, loop)
	<-s.loaded
	_, err := s.Host.Get(background, followView, jsonObject(), GetOptions{ReadyTimeout: followMs(50)})
	if err == nil || !strings.Contains(err.Error(), "followed address is absent") {
		t.Fatalf("get = %v, want it to fail with followed address is absent", err)
	}
	var kinds []data.FailureKind
	for _, each := range s.Errors.All() {
		if each.Kind == ErrActivationFailed {
			kinds = append(kinds, each.Failure.Kind)
		}
	}
	if len(kinds) == 0 || kinds[0] != data.FailureTransient {
		t.Fatalf("activation failures = %v, want a transient one", kinds)
	}
	deliveredOn(s.Host)
	if counts := a.counts(); counts[0] != counts[1] {
		t.Fatalf("attached %d, detached %d, want the same", counts[0], counts[1])
	}
	must(t, s.Host.Close(background))
}

// packages/chord/test/host/follow.test.ts:167 › ends (R4) › failed: the live object fails transient once, reported, and its retry attaches again.
func TestHostFollowEndsFailedTheLiveObjectFailsTransientOnceReportedAndItsRetryAttachesAgain(t *testing.T) {
	a, b, loop := followRuntimes()
	s := followServeOn(t, a, b, loop)
	followFinish(t, s)
	failedEnd := chord.WatchEnd{Kind: chord.WatchFailed, Error: data.NewChordError(data.ChordErrorInit{Code: data.CodeUnavailable, Message: "session failed"}, nil)}
	a.end(failedEnd)
	b.end(failedEnd)
	got := s.View.State().Value()
	if got.Kind != RefStateFailed || got.Cause.Kind != data.FailureTransient || got.RetryAt == nil || *got.RetryAt <= 0 {
		t.Fatalf("state = %+v, want failed transient with a retryAt", got)
	}
	objectFailed := 0
	for _, each := range s.Errors.All() {
		if each.Kind == ErrObjectFailed {
			objectFailed++
		}
	}
	if objectFailed != 1 {
		t.Fatalf("object_failed reports = %d, want 1", objectFailed)
	}
	nexttest.RequireJSONEqual(t, kmMember(t, s.View, "a"), kmN(0))
	deliveredOn(s.Host)
	s.View.Retry()
	scopeEventually(t, "the view is live again", func() bool { return s.View.State().Value().Kind == RefStateLive })
	if a, b := a.counts(), b.counts(); a != [2]int{2, 1} || b[0] != 2 {
		t.Fatalf("attachments [a, a detached, b] = [%d %d %d], want [2 1 2]", a[0], a[1], b[0])
	}
	a.set(3, false)
	deliveredOn(s.Host)
	nexttest.RequireJSONEqual(t, kmMember(t, s.View, "a"), kmN(3))
	must(t, s.Host.Close(background))
}

// packages/chord/test/host/follow.test.ts:187 › ends (R4) › ended: final; a queued retirement reaches the watch first, the value stays, a new watch ends
// at once.
func TestHostFollowEndsEndedIsFinalAQueuedRetirementReachesTheWatchFirstTheValueStaysANewWatchEndsAtOnce(t *testing.T) {
	a, b, loop := followRuntimes()
	s := followServeOn(t, a, b, loop)
	followFinish(t, s)
	watch, err := s.View.Member("a").Watch(background)
	must(t, err)
	calls := nexttest.ChangesOf(watch)
	loop.Run(func() {
		a.set(4, true)
		a.end(chord.WatchEnd{Kind: chord.WatchEnded})
	})
	<-watch.Closed()
	if end := watch.End(); end.Kind != chord.WatchEnded {
		t.Fatalf("end = %+v, want ended", end)
	}
	items := calls.Items()
	if len(items) != 1 || items[0].Kind != chord.WatchCallValue || !items[0].Retired {
		t.Fatalf("calls = %+v, want one retired value", items)
	}
	nexttest.RequireJSONEqual(t, items[0].Value, kmN(4))
	nexttest.RequireJSONEqual(t, kmMember(t, s.View, "a"), kmN(4))
	late, err := s.View.Member("a").Watch(background)
	must(t, err)
	nexttest.RequireJSONEqual(t, late.Value(), kmN(4))
	<-late.Closed()
	if end := late.End(); end.Kind != chord.WatchEnded {
		t.Fatalf("late end = %+v, want ended", end)
	}
	if got := s.Errors.All(); len(got) != 0 {
		t.Fatalf("errors = %v, want none", got)
	}
	if kind := s.View.State().Value().Kind; kind != RefStateLive {
		t.Fatalf("view state = %s, want live", kind)
	}
	must(t, s.Host.Close(background))
}

// follow.test.ts › ends during activation and in one batch (review regressions) › an ended end before the attachment
// resolved fails the activation transient / a failed end before the attachment resolved fails the activation transient.
func TestHostFollowAnEndedOrFailedEndBeforeTheAttachmentResolvedFailsTheActivationTransient(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  chord.WatchEnd
	}{
		{"ended", chord.WatchEnd{Kind: chord.WatchEnded}},
		{"failed", chord.WatchEnd{Kind: chord.WatchFailed, Error: errors.New("early failure")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, loop := followRuntimes()
			a.gate = make(chan struct{})
			// Loading activates the object (local, empty params): its follow attaches meanwhile.
			s := followServeOn(t, a, b, loop)
			<-a.entered
			a.end(tc.end)
			close(a.gate)
			must(t, <-s.loaded)
			// The end failed the activation while the attachment was pending; the attachment that arrives is detached on its own
			// task. Pi's `await loading` and `delivered()` run that continuation (a microtask) before `host.close`.
			loop.Wait()
			deliveredOn(s.Host)
			var kinds []data.FailureKind
			for _, each := range s.Errors.All() {
				if each.Kind == ErrActivationFailed {
					kinds = append(kinds, each.Failure.Kind)
				}
			}
			if len(kinds) == 0 || kinds[0] != data.FailureTransient {
				t.Fatalf("activation failures = %v, want a transient one", kinds)
			}
			must(t, s.Host.Close(background))
			if counts := a.counts(); counts[1] != counts[0] {
				t.Fatalf("attached %d, detached %d, want the same", counts[0], counts[1])
			}
		})
	}
}

// packages/chord/test/host/follow.test.ts:245 › ends during activation and in one batch (review regressions) › an end while the object activates (after
// its sources attached) fails the activation transient.
func TestHostFollowAnEndWhileTheObjectActivatesAfterItsSourcesAttachedFailsTheActivationTransient(t *testing.T) {
	a, _, loop := followRuntimes()
	var ended atomic.Bool
	errs := &hostErrors{}
	host := newHost(t, HostOptions{OnError: errs.push, loop: loop})
	view := followView
	mustLoad(t)(host.Load([]HostFacet{{Name: "@test/app", Facet: DefineFacet(func(h FacetHost, _ FacetSelf) error {
		return h.Serve(view, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
			left := self.Follow(a.attach)
			// The activation computes the derives after the follows attached: the runtime ends then.
			sum := self.Derive([]any{left}, func(values []any) (delta.JsonValue, error) {
				if ended.CompareAndSwap(false, true) {
					a.end(chord.WatchEnd{Kind: chord.WatchEnded})
				}
				return values[0].(*delta.JsonObject).Value("n"), nil
			})
			return contracts.MembersImplementation{
				State: map[string]chord.Watchable[delta.JsonValue]{"a": left, "sum": sum},
			}, nil
		}, ServeOptions{})
	})}}, background))
	if _, err := host.Get(background, view, jsonObject(), GetOptions{ReadyTimeout: followMs(50)}); err == nil {
		t.Fatalf("get succeeded, want a rejection")
	}
	if !ended.Load() {
		t.Fatalf("the runtime never ended")
	}
	var kinds []data.FailureKind
	for _, each := range errs.All() {
		if each.Kind == ErrActivationFailed {
			kinds = append(kinds, each.Failure.Kind)
		}
	}
	if len(kinds) == 0 || kinds[0] != data.FailureTransient {
		t.Fatalf("activation failures = %v, want a transient one", kinds)
	}
	must(t, host.Close(background))
}

// packages/chord/test/host/follow.test.ts:312 › ends during activation and in one batch (review regressions) › an end outside a batch after calls of two
// views: the views of one commit are delivered together.
func TestHostFollowAnEndOutsideABatchAfterCallsOfTwoViewsTheViewsOfOneCommitAreDeliveredTogether(t *testing.T) {
	a, b, loop := followRuntimes()
	s := followServeOn(t, a, b, loop)
	followFinish(t, s)
	sums := kmWatch(t, s.View.Member("sum"))
	before := s.computes.Load()
	loop.Run(func() {
		a.set(1, true)
		b.set(2, false)
		a.end(chord.WatchEnd{Kind: chord.WatchEnded})
	})
	deliveredOn(s.Host)
	nexttest.RequireJSONEqual(t, nexttest.ValuesOf(sums.Items()), []any{float64(3)})
	if got := s.computes.Load() - before; got != 1 {
		t.Fatalf("computes = %d, want 1", got)
	}
	must(t, s.Host.Close(background))
}

// sourcesOf is the followed sources the runtimes' observers stand for, weakly.
func followSourcesOf(runtimes ...*followRuntime) []weak.Pointer[followSource] {
	var out []weak.Pointer[followSource]
	for _, runtime := range runtimes {
		runtime.loop.Run(func() {
			for _, observer := range runtime.observers {
				out = append(out, weak.Make(observer.(followObserverOf).source))
			}
		})
	}
	return out
}

// packages/chord/test/host/follow.test.ts:327 › GC › a source its runtime ended is still detached at the object's end, then collected.
func TestHostFollowGCASourceItsRuntimeEndedIsStillDetachedAtTheObjectsEndThenCollected(t *testing.T) {
	var refs []weak.Pointer[followSource]
	var a *followRuntime
	func() {
		var b *followRuntime
		var loop *Loop
		a, b, loop = followRuntimes()
		s := followServeOn(t, a, b, loop)
		followFinish(t, s)
		refs = followSourcesOf(a, b)
		a.end(chord.WatchEnd{Kind: chord.WatchEnded})
		deliveredOn(s.Host)
		if got := a.counts()[1]; got != 0 {
			t.Fatalf("detached before the object's end = %d, want 0", got)
		}
		must(t, s.Host.Close(background))
		if got := a.counts()[1]; got != 1 {
			t.Fatalf("detached after the object's end = %d, want 1", got)
		}
	}()
	expectCollectedEventually(t, refs...)
}

// packages/chord/test/host/follow.test.ts:338 › GC › an ended object's followed sources are collected, and their observers detached.
func TestHostFollowGCAnEndedObjectsFollowedSourcesAreCollectedAndTheirObserversDetached(t *testing.T) {
	var refs []weak.Pointer[followSource]
	var a *followRuntime
	func() {
		var b *followRuntime
		var loop *Loop
		a, b, loop = followRuntimes()
		s := followServeOn(t, a, b, loop)
		followFinish(t, s)
		refs = followSourcesOf(a, b)
		must(t, s.Host.Close(background))
	}()
	a.loop.Run(func() {
		if len(a.observers) != 0 {
			t.Errorf("observers = %d, want 0", len(a.observers))
		}
	})
	expectCollectedEventually(t, refs...)
}

// packages/chord/test/host/follow.test.ts (ERNDL-1289): a live source keeps no first value once a call replaced it.
func TestHostFollowGCALiveSourceKeepsNoFirstValueOnceACallReplacedIt(t *testing.T) {
	a, b, loop := followRuntimes()
	var firstRef weak.Pointer[delta.JsonObject]
	var s *followServed
	func() {
		firstRef = weak.Make(a.value)
		s = followServeOn(t, a, b, loop)
		followFinish(t, s)
		a.set(1, false)
		deliveredOn(s.Host)
		got, err := s.View.Member("a").Value()
		must(t, err)
		nexttest.RequireJSONEqual(t, got, map[string]any{"n": float64(1)})
	}()
	expectCollectedEventually(t, firstRef)
	must(t, s.Host.Close(background))
}

// packages/chord/test/host/follow.test.ts (ERNDL-1289): a follow over a changing source keeps no first value of its attachments once a call replaced it.
func TestHostFollowOverGCKeepsNoFirstValueOnceReplaced(t *testing.T) {
	reg, err := registries.DefineRegistry[any, any]("app.follow.over.gc.reg", registries.DefineRegistryOptions{Version: 1})
	must(t, err)
	viewer := exLocal("app.follow.over.gc.viewer", contracts.Params{}, contracts.Mem("a", kmSchema))

	h, err := CreateHost(HostOptions{})
	must(t, err)
	t.Cleanup(func() { _ = h.Close(background) })
	loop := h.(*chordHost).loop()

	a := newFollowRuntime(loop)
	b := newFollowRuntime(loop)
	b.set(10, false)
	firstOfA := weak.Make(a.value)
	firstOfB := weak.Make(b.value)

	prov := func(rt *followRuntime) HostFacet {
		return HostFacet{
			Name: "@test/prov",
			Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
				return fh.Serve(reg, registries.RegistryProvider[any, any]{
					Compose: func(registries.RegistryTable[any], registries.ComposeContext) (any, error) { return rt, nil },
				}, ServeOptions{})
			}),
		}
	}
	vPlugin := HostFacet{
		Name: "@test/viewer",
		Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
			return fh.Serve(viewer, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
				r := self.Registry(reg)
				aVal := self.FollowOver(r, func(val any, obs FollowObserver[any], ctx context.Context) (*FollowAttachment[delta.JsonValue], error) {
					rt, ok := val.(*followRuntime)
					if !ok || rt == nil {
						return nil, nil
					}
					return rt.attach(obs, ctx)
				})
				return contracts.MembersImplementation{State: map[string]chord.Watchable[delta.JsonValue]{"a": aVal}}, nil
			}, ServeOptions{})
		}),
	}

	_, err = h.Load([]HostFacet{prov(a), vPlugin}, background)
	must(t, err)
	ref := mustGet(t, h, viewer, jsonObject())
	defer ref.Release()

	a.set(1, false)
	deliveredOn(h)
	expectCollectedEventually(t, firstOfA)

	_, err = h.Reload([]HostFacet{prov(b), vPlugin}, background, ReloadOptions{})
	must(t, err)
	deliveredOn(h)
	b.set(11, false)
	deliveredOn(h)
	got, err := ref.Member("a").Value()
	must(t, err)
	nexttest.RequireJSONEqual(t, got, map[string]any{"n": float64(11)})
	expectCollectedEventually(t, firstOfB)
}
