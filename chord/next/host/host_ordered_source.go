package host

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/MichaelKinsy/PiG/chord"
	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/state"
	"github.com/MichaelKinsy/PiG/telemetry"
)

// Ports packages/chord/src/host/ordered-source.ts (ERNDL-1317, D231, D232): `self.ordered(attach)`, the implementation
// of an ordered member. Attached only while a window reads it (ERNDL-1242), detached a microtask after the last window
// closes; screens of one provider object share one attachment.

type orderedOwner struct {
	label   string
	ctx     context.Context
	loop    sectionLoop
	metrics telemetry.TelemetryMetrics
	batch   *state.Batch
	report  func(err error)
}

// SourceSplice is one change of a source's rows as its windows take it: at At of the rows before, Removed rows taken
// out and Inserted put in. A change's splices are in ascending order and do not overlap.
type SourceSplice struct {
	At       int
	Removed  int
	Inserted []delta.JsonValue
}

// RowsListener is a window over an ordered source: told of its changes, each inside the batch that made it.
type RowsListener interface {
	sourceChanged(rows []delta.JsonValue, splices []SourceSplice)
	sourceFailed(err error)
	sourceRestarted()
	sourceRetired()
}

// OrderedOverAttach attaches observer for one input value of self.OrderedOver(over, attach) (ERNDL-1399).
type OrderedOverAttach func(input any, observer FollowObserver[any], ctx context.Context) (*FollowAttachment[[]delta.JsonValue], error)

func notWritableOrdered(label string) error {
	return fmt.Errorf("%s: self.ordered(over, attach) takes a writable as its input", label)
}

type orderedStartKind uint8

const (
	orderedStartNone orderedStartKind = iota
	orderedStartRows
	orderedStartFailed
	orderedStartRetired
)

type orderedStart struct {
	kind orderedStartKind
	rows []delta.JsonValue
	err  error
}

type orderedStateKind uint8

const (
	orderedIdle orderedStateKind = iota
	orderedAttaching
	orderedAttached
	orderedEnded
	orderedWaiting
	orderedDetached
)

type orderedPending struct {
	hasLast bool
	last    chord.WatchCall[[]delta.JsonValue]
	end     *chord.WatchEnd
	source  *OrderedSource
}

type orderedState struct {
	kind    orderedStateKind
	pending *orderedPending
	detach  func()
	timer   Timer
}

// OrderedProjection projects one owner value of an ordered source into the member's row (ERNDL-1381).
type OrderedProjection func(value any) delta.JsonValue

// OrderedSourceOptions configures self.Ordered (ERNDL-1381).
type OrderedSourceOptions struct {
	// Project turns each owner value into a member row on demand (only rows entering a window or compared with its end).
	// When set, every observer advance call outside a batch applies at once in its own batch instead of queuing.
	Project OrderedProjection
}

// OrderedSource is an ordered member's source: its runtime's rows (or owner values with Project) while a window reads
// them, each change told to the windows. Returned by self.Ordered(attach, opts...).
type OrderedSource struct {
	project     OrderedProjection
	attachFn    FollowAttach[[]delta.JsonValue]
	over        *state.WritableSource[any]
	overAttach  OrderedOverAttach
	owner       orderedOwner
	windows     map[RowsListener]struct{}
	winOrder    []RowsListener
	state       orderedState
	hasRows     bool
	rows        []delta.JsonValue
	failure     error
	failing     bool
	delay       time.Duration
	queued      []chord.WatchCall[[]delta.JsonValue]
	scheduled   bool
	checking    bool
	input       any
	inputKey    *struct{}
	moving      bool
	reconciling bool
}

var _ state.Dependent = (*OrderedSource)(nil)

func (*OrderedSource) orderedRows() {}

func newOrderedSource(attach FollowAttach[[]delta.JsonValue], owner orderedOwner, project OrderedProjection) *OrderedSource {
	return &OrderedSource{
		project:  project,
		attachFn: attach,
		owner:    owner,
		windows:  map[RowsListener]struct{}{},
		state:    orderedState{kind: orderedIdle},
	}
}

func newOrderedSourceOver(over *state.WritableSource[any], attach OrderedOverAttach, owner orderedOwner, project OrderedProjection) *OrderedSource {
	s := &OrderedSource{
		project:    project,
		over:       over,
		overAttach: attach,
		owner:      owner,
		windows:    map[RowsListener]struct{}{},
		state:      orderedState{kind: orderedIdle},
		input:      over.Value(),
		inputKey:   new(struct{}),
	}
	over.DependentSet().Add(s)
	return s
}

// InputKey returns the identity token of the current input for self.OrderedOver, or nil for fixed sources.
func (s *OrderedSource) InputKey() *struct{} { return s.inputKey }

// Invalidate implements state.Dependent: marks over as changed and schedules reconciliation outside the batch.
func (s *OrderedSource) Invalidate() {
	s.moving = true
	if s.reconciling {
		return
	}
	s.reconciling = true
	s.owner.loop.Queue(func() {
		s.reconciling = false
		s.movedOn()
	})
}

// SourceRetired implements state.Dependent.
func (s *OrderedSource) SourceRetired(map[state.Dependent]struct{}) {}

func (s *OrderedSource) reconcile() {
	s.movedOn()
}

func (s *OrderedSource) movedOn() bool {
	if !s.moving || s.over == nil {
		return false
	}
	s.moving = false
	if s.state.kind == orderedDetached || s.over.Value() == s.input {
		return false
	}
	s.restart(s.over.Value())
	return true
}

func (s *OrderedSource) restart(input any) {
	prev := s.state
	s.input = input
	s.inputKey = new(struct{})
	s.reset()
	if prev.kind == orderedWaiting && prev.timer != nil {
		prev.timer.Stop()
	}
	if (prev.kind == orderedAttached || prev.kind == orderedEnded) && prev.detach != nil {
		s.letGo(prev.detach)
	}
	if len(s.windows) == 0 {
		return
	}
	_ = s.owner.batch.Within(func() error {
		for _, w := range s.winOrder {
			w.sourceRestarted()
		}
		return nil
	}, s.owner.ctx)
	s.start("input")
}

// Label names its object in errors.
func (s *OrderedSource) Label() string { return s.owner.label }

// Rows returns its rows now, as a `more` reads them; nil while it has none or is failed.
func (s *OrderedSource) Rows() ([]delta.JsonValue, bool) {
	if s.failure != nil || !s.hasRows {
		return nil, false
	}
	return s.rows, true
}

func (s *OrderedSource) open(window RowsListener) orderedStart {
	if s.state.kind == orderedDetached {
		return orderedStart{kind: orderedStartRetired}
	}
	if _, exists := s.windows[window]; !exists {
		s.windows[window] = struct{}{}
		s.winOrder = append(s.winOrder, window)
	}
	if s.state.kind == orderedIdle {
		s.start("demand")
	}
	if s.failure != nil {
		return orderedStart{kind: orderedStartFailed, err: s.failure}
	}
	if !s.hasRows {
		return orderedStart{kind: orderedStartNone}
	}
	return orderedStart{kind: orderedStartRows, rows: s.rows}
}

func (s *OrderedSource) close(window RowsListener) {
	if _, exists := s.windows[window]; !exists {
		return
	}
	delete(s.windows, window)
	for i, w := range s.winOrder {
		if w == window {
			s.winOrder = append(s.winOrder[:i], s.winOrder[i+1:]...)
			break
		}
	}
	if len(s.windows) > 0 || s.checking {
		return
	}
	s.checking = true
	s.owner.loop.Queue(func() {
		s.checking = false
		if len(s.windows) == 0 {
			s.idle()
		}
	})
}

func (s *OrderedSource) detach() {
	prev := s.state
	if s.over != nil {
		s.over.DependentSet().Delete(s)
	}
	s.enter(orderedState{kind: orderedDetached})
	s.queued = nil
	s.hasRows = false
	s.rows = nil
	s.failure = nil
	if prev.kind == orderedWaiting && prev.timer != nil {
		prev.timer.Stop()
	}
	if (prev.kind == orderedAttached || prev.kind == orderedEnded) && prev.detach != nil {
		s.cleanUp(prev.detach)
	}
	windows := append([]RowsListener(nil), s.winOrder...)
	clear(s.windows)
	s.winOrder = nil
	for _, w := range windows {
		w.sourceRetired()
	}
}

func (s *OrderedSource) idle() {
	prev := s.state
	if prev.kind == orderedDetached || prev.kind == orderedIdle {
		return
	}
	s.reset()
	if prev.kind == orderedWaiting && prev.timer != nil {
		prev.timer.Stop()
	}
	if (prev.kind == orderedAttached || prev.kind == orderedEnded) && prev.detach != nil {
		s.cleanUp(prev.detach)
	}
}

func (s *OrderedSource) enter(next orderedState) {
	prev := s.state
	s.state = next
	if prev.kind != orderedAttaching && prev.kind != orderedAttached {
		return
	}
	if (next.kind == orderedAttaching || next.kind == orderedAttached) && next.pending == prev.pending {
		return
	}
	letGoOfOrderedPending(prev.pending)
}

func (s *OrderedSource) reset() {
	s.enter(orderedState{kind: orderedIdle})
	s.queued = nil
	s.hasRows = false
	s.rows = nil
	s.failure = nil
	s.failing = false
	s.delay = 0
}

func (s *OrderedSource) start(reason string) {
	pending := &orderedPending{source: s}
	s.enter(orderedState{kind: orderedAttaching, pending: pending})
	s.owner.loop.Queue(func() {
		if !s.current(pending) {
			return
		}
		if len(s.windows) == 0 {
			s.reset()
			return
		}
		if s.owner.metrics != nil {
			s.owner.metrics.Counter("chord.ordered.attaches", telemetry.InstrumentOptions{}).Add(1, telemetry.SpanAttributes{
				telemetry.Attr("reason", reason),
			})
		}
		obs := orderedSourceObserver{pending: pending, loop: s.owner.loop}
		attachFn := s.attachFn
		overAttach := s.overAttach
		input := s.input
		ctx := s.owner.ctx
		report := s.owner.report
		loop := s.owner.loop
		startTask(loop, func() {
			var attached *FollowAttachment[[]delta.JsonValue]
			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						if e, ok := r.(error); ok {
							err = e
						} else {
							err = fmt.Errorf("%v", r)
						}
					}
				}()
				if overAttach != nil {
					attached, err = overAttach(input, obs, ctx)
				} else {
					attached, err = attachFn(obs, ctx)
				}
			}()
			loop.Run(func() {
				if err != nil {
					if src := pending.source; src != nil {
						src.rejected(err)
					}
					return
				}
				if src := pending.source; src != nil {
					src.resolved(pending, attached)
				} else if attached != nil && attached.Detach != nil {
					cleanUpOrderedDetach(attached.Detach, report)
				}
			})
		})
	})
}

func (s *OrderedSource) rejected(err error) {
	if s.movedOn() {
		return
	}
	s.fail(err)
}

func (s *OrderedSource) resolved(pending *orderedPending, attached *FollowAttachment[[]delta.JsonValue]) {
	if s.movedOn() {
		if attached != nil && attached.Detach != nil {
			s.cleanUp(attached.Detach)
		}
		return
	}
	hasLast, last, end := pending.hasLast, pending.last, pending.end
	releaseOrderedPending(pending)
	if attached == nil {
		s.fail(data.NewChordError(data.ChordErrorInit{
			Code:    data.CodeUnavailable,
			Message: s.owner.label + ": the ordered source is absent",
		}, nil))
		return
	}
	value, detach := attached.Value, attached.Detach
	if value == nil {
		value = []delta.JsonValue{}
	}
	if detach == nil {
		detach = func() {}
	}
	if end != nil && end.Kind == chord.WatchFailed {
		// The failure first: its report comes before a throwing detach's (ERNDL-1381).
		s.fail(end.Error)
		s.cleanUp(detach)
		return
	}
	if end == nil {
		s.enter(orderedState{kind: orderedAttached, pending: pending, detach: detach})
	} else {
		s.enter(orderedState{kind: orderedEnded, detach: detach})
	}
	_ = s.owner.batch.Within(func() error {
		if !hasLast || last.Kind != chord.WatchCallFailed {
			rows := value
			if hasLast {
				rows = last.Value
			}
			s.take(rows, nil)
			return nil
		}
		s.hasRows = true
		s.rows = value
		s.failed(last.Error)
		return nil
	}, s.owner.ctx)
}

type orderedSourceObserver struct {
	pending *orderedPending
	loop    sectionLoop
}

func (o orderedSourceObserver) Advance(call chord.WatchCall[any], ctx context.Context) {
	typed := toRowsWatchCall(call)
	pending := o.pending
	if chordctx.StepBatch(ctx, o.loop, func() {
		if src := pending.source; src != nil {
			src.advance(pending, typed)
		}
	}, func(items []func()) {
		o.loop.Run(func() {
			for _, item := range items {
				item()
			}
		})
	}) {
		return
	}
	o.loop.Run(func() {
		if src := pending.source; src != nil {
			src.advance(pending, typed)
		}
	})
}

func (o orderedSourceObserver) End(end chord.WatchEnd) {
	pending := o.pending
	o.loop.Run(func() {
		if src := pending.source; src != nil {
			src.end(pending, end)
		}
	})
}

func (o orderedSourceObserver) Section(work func()) {
	o.loop.Run(work)
}

func toRowsWatchCall(call chord.WatchCall[any]) chord.WatchCall[[]delta.JsonValue] {
	out := chord.WatchCall[[]delta.JsonValue]{
		Kind:    call.Kind,
		Ops:     call.Ops,
		Retired: call.Retired,
		Error:   call.Error,
	}
	if call.Kind == chord.WatchCallValue {
		if rows, ok := call.Value.([]delta.JsonValue); ok {
			if rows == nil {
				rows = []delta.JsonValue{}
			}
			out.Value = rows
		} else {
			out.Value = []delta.JsonValue{}
		}
	}
	return out
}

func (s *OrderedSource) current(pending *orderedPending) bool {
	return s.state.kind == orderedAttaching && s.state.pending == pending
}

func (s *OrderedSource) advance(pending *orderedPending, call chord.WatchCall[[]delta.JsonValue]) {
	if s.movedOn() {
		return
	}
	if s.current(pending) {
		pending.hasLast = true
		pending.last = call
		return
	}
	if s.state.kind != orderedAttached || s.state.pending != pending {
		return
	}
	if s.owner.batch.Running() {
		s.applyQueued()
		s.apply(call)
		return
	}
	if s.project != nil {
		_ = s.owner.batch.Within(func() error {
			s.apply(call)
			return nil
		}, s.owner.ctx)
		return
	}
	s.queued = append(s.queued, call)
	s.schedule()
}

func (s *OrderedSource) end(pending *orderedPending, end chord.WatchEnd) {
	if s.movedOn() {
		return
	}
	if s.current(pending) {
		if pending.end == nil {
			copyEnd := end
			pending.end = &copyEnd
		}
		return
	}
	if s.state.kind != orderedAttached || s.state.pending != pending {
		return
	}
	if end.Kind == chord.WatchFailed {
		s.queued = nil
		s.letGo(s.state.detach)
		s.fail(end.Error)
		return
	}
	s.enter(orderedState{kind: orderedEnded, detach: s.state.detach})
}

func (s *OrderedSource) schedule() {
	if s.scheduled {
		return
	}
	s.scheduled = true
	s.owner.batch.Soon(func() {
		s.scheduled = false
		s.applyQueued()
	}, s.owner.ctx)
}

func (s *OrderedSource) applyQueued() {
	if len(s.queued) == 0 {
		return
	}
	queued := s.queued
	s.queued = nil
	for _, call := range queued {
		s.apply(call)
	}
}

func (s *OrderedSource) apply(call chord.WatchCall[[]delta.JsonValue]) {
	if call.Kind == chord.WatchCallFailed {
		s.failed(call.Error)
		return
	}
	var splices []SourceSplice
	var ok bool
	if s.failure == nil {
		splices, ok = AscendingSplices(call.Ops, call.Value)
	}
	if !ok {
		splices = nil
	}
	s.take(call.Value, splices)
}

func (s *OrderedSource) take(rows []delta.JsonValue, splices []SourceSplice) {
	if rows == nil {
		rows = []delta.JsonValue{}
	}
	s.hasRows = true
	s.rows = rows
	s.failure = nil
	s.failing = false
	s.delay = 0
	for _, w := range append([]RowsListener(nil), s.winOrder...) {
		w.sourceChanged(rows, splices)
	}
}

func (s *OrderedSource) failed(err error) {
	s.failure = err
	if !s.failing {
		s.failing = true
		s.owner.report(state.HandedOut(err))
	}
	for _, w := range append([]RowsListener(nil), s.winOrder...) {
		w.sourceFailed(err)
	}
}

func (s *OrderedSource) fail(err error) {
	if len(s.windows) == 0 {
		s.reset()
		return
	}
	s.delay = nextDelay(s.delay)
	timer := s.owner.loop.AfterFunc(s.delay, func() {
		if s.state.kind == orderedWaiting {
			s.start("retry")
		}
	})
	s.enter(orderedState{kind: orderedWaiting, timer: timer})
	_ = s.owner.batch.Within(func() error {
		s.failed(err)
		return nil
	}, s.owner.ctx)
}

func (s *OrderedSource) letGo(detach func()) {
	s.owner.loop.Queue(func() { s.cleanUp(detach) })
}

func (s *OrderedSource) cleanUp(detach func()) {
	cleanUpOrderedDetach(detach, s.owner.report)
}

func cleanUpOrderedDetach(detach func(), report func(err error)) {
	if detach == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			var err error
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = fmt.Errorf("%v", r)
			}
			report(state.HandedOut(err))
		}
	}()
	detach()
}

func releaseOrderedPending(pending *orderedPending) {
	if pending == nil {
		return
	}
	pending.hasLast = false
	pending.last = chord.WatchCall[[]delta.JsonValue]{}
	pending.end = nil
}

func letGoOfOrderedPending(pending *orderedPending) {
	if pending == nil {
		return
	}
	releaseOrderedPending(pending)
	pending.source = nil
}

// AscendingSplices reads a change's ops once for every window (D232 2): as splices of the rows before when they are all
// top-level splices in ascending order (each at or after the rows the one before put in), else (nil, false). Touching
// splices are coalesced into one, no-op splices are dropped. Note: an empty ops slice returns (empty non-nil slice, true).
func AscendingSplices(ops []delta.Op, rows []delta.JsonValue) ([]SourceSplice, bool) {
	splices := []SourceSplice{}
	type sliceFill struct {
		idx   int
		start int
		end   int
	}
	var slicesToFill []sliceFill
	shift := 0
	next := 0
	type runState struct {
		at       int
		removed  int
		start    int
		count    int
		inserted []delta.JsonValue
	}
	var run *runState
	bringing := 0
	closeRun := func() {
		if run == nil {
			return
		}
		idx := len(splices)
		splices = append(splices, SourceSplice{At: run.at, Removed: run.removed, Inserted: run.inserted})
		if bringing > 1 {
			slicesToFill = append(slicesToFill, sliceFill{idx: idx, start: run.start, end: run.start + run.count})
		}
	}
	for _, op := range ops {
		if delta.Verb(op) != "p" || len(op) < 5 {
			return nil, false
		}
		path, ok := op[1].([]any)
		if !ok || len(path) != 0 {
			return nil, false
		}
		now, ok1 := asExactInt(op[2])
		removed, ok2 := asExactInt(op[3])
		inserted, ok3 := op[4].([]any)
		if !ok1 || !ok2 || !ok3 || removed < 0 {
			return nil, false
		}
		at := now - shift
		if at < next {
			return nil, false
		}
		next = at + removed
		shift += len(inserted) - removed
		if removed == 0 && len(inserted) == 0 {
			continue
		}
		if run != nil && run.at+run.removed == at {
			run.removed += removed
			run.count += len(inserted)
			if len(inserted) > 0 {
				bringing++
				run.inserted = inserted
			}
			continue
		}
		closeRun()
		run = &runState{at: at, removed: removed, start: now, count: len(inserted), inserted: inserted}
		if len(inserted) > 0 {
			bringing = 1
		} else {
			bringing = 0
		}
	}
	closeRun()
	for _, fill := range slicesToFill {
		end := min(fill.end, len(rows))
		start := min(fill.start, end)
		splices[fill.idx].Inserted = rows[start:end]
	}
	return splices, true
}

func asExactInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return int(n), true //portlint:allow numbers validated non-negative integer page count
	}
	return 0, false
}
