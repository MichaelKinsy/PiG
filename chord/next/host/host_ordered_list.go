package host

import (
	"context"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/state"
)

// Ports packages/chord/src/host/ordered-list.ts (ERNDL-1317, D231, D232; design §11 "Lists over an ordered source").

type orderedList struct {
	state.FramedSource
	name     string
	batch    *state.Batch
	loop     sectionLoop
	member   *ReferenceOrdered
	pages    WindowPages
	memory   *ListMemory
	serving  func() bool
	requests orderedListRequests
	inGap    bool
	current  *orderedWindow
	next     *orderedWindow
	settled  chan struct{}
}

var (
	_ Reading            = (*orderedList)(nil)
	_ orderedWindowOwner = (*orderedList)(nil)
)

func newOrderedList(
	name string,
	batch *state.Batch,
	loop sectionLoop,
	owner state.FramedOwner,
	member *ReferenceOrdered,
	pages WindowPages,
	memory *ListMemory,
	serving func() bool,
) *orderedList {
	if pages.Whole && memory != nil {
		// ERNDL-1411: a whole list forgets any end kept by prior paged code at its declaration.
		memory.clear()
	}
	l := &orderedList{
		name:    name,
		batch:   batch,
		loop:    loop,
		member:  member,
		pages:   pages,
		memory:  memory,
		serving: serving,
	}
	l.Init(batch, owner)
	return l
}

// Open opens a window on target (must be *OrderedSource) inside a section and returns a load func that waits until the
// window settles (rows, failure, retirement, or overtaken).
func (l *orderedList) OpenTarget(target any, ctx context.Context) func() {
	source, ok := target.(*OrderedSource)
	if !ok || source == nil || l.Detached() {
		return func() {}
	}
	l.inGap = false
	if l.next != nil {
		l.next.close()
	}
	l.settle()
	read := l.readOf(source)
	asked := l.requests.reading(read)
	from := orderedFrom{kind: orderedFromFirst}
	if !l.pages.Whole {
		if end, kept := l.memory.openingOrdered(read); kept {
			from = orderedFrom{kind: orderedFromEnd, end: end}
		}
	}
	window := newOrderedWindow(source, read, l.pages, from, asked, l, ctx)
	l.next = window
	settled := make(chan struct{})
	l.settled = settled
	_ = l.batch.Within(func() error {
		window.open()
		return nil
	}, ctx)
	return func() { <-settled }
}

func (l *orderedList) Open(target any, ctx context.Context) func() {
	return l.OpenTarget(target, ctx)
}

func (l *orderedList) Fail(err error, ctx context.Context) {
	if l.Detached() {
		return
	}
	l.requests.failed(err)
	l.closeWindows()
	l.inGap = false
	_ = l.batch.Within(func() error {
		l.FailWith(err)
		return nil
	}, ctx)
}

func (l *orderedList) Retire() {
	l.closeWindows()
	l.inGap = true
}

func (l *orderedList) Pause() {
	if l.Detached() {
		return
	}
	l.closeWindows()
	l.requests.ended()
	l.inGap = false
	if l.serving == nil || l.serving() {
		l.memory.clear()
	}
	l.Vacate()
}

func (l *orderedList) Detach(err error) {
	l.closeWindows()
	l.requests.ended()
	l.End(err)
}

func (l *orderedList) more(ctx context.Context) error {
	var waiter *orderedWaiter
	var syncErr error
	l.loop.Run(func() {
		if active := l.next; active != nil {
			active.source.reconcile()
		} else if l.current != nil {
			l.current.source.reconcile()
		}
		if l.inGap {
			waiter = l.requests.askNext()
			return
		}
		next := l.next
		window := next
		if window == nil {
			window = l.current
		}
		failure := l.Failure()
		if window == nil {
			if failure != nil {
				syncErr = failure
			}
			return
		}
		if window.opening() {
			waiter = l.requests.ask()
			window.ask()
			return
		}
		if failure != nil {
			if window.end == nil {
				syncErr = failure
				return
			}
			waiter = l.requests.ask()
			window.ask()
			l.requests.failed(failure)
			return
		}
		if window.end == nil {
			return
		}
		waiter = l.requests.ask()
		_ = l.batch.Within(func() error {
			window.ask()
			return nil
		}, ctx)
		l.keep(window)
		l.requests.shown(window.took)
	})
	if syncErr != nil {
		return syncErr
	}
	if waiter == nil {
		return nil
	}
	if _, err := chordctx.Receive(ctx, waiter.done); err != nil {
		return err
	}
	return waiter.err
}

func (l *orderedList) shown(window *orderedWindow, change orderedChange) {
	if l.Detached() {
		return
	}
	if window == l.next {
		l.takeNext(window)
	} else if window != l.current {
		return
	}
	rowsCopy := window.rows
	if rowsCopy == nil {
		rowsCopy = []any{}
	}
	value := delta.JsonObjectOf("rows", rowsCopy, "moreAfter", window.moreAfter)
	if change.kind == orderedChangeOps && l.Ready() {
		l.Update(value, change.ops)
	} else {
		l.Set(value)
	}
	if l.next != nil {
		return
	}
	l.keep(window)
	l.requests.shown(window.took)
}

func (l *orderedList) failed(window *orderedWindow, failure windowFailure) {
	if l.Detached() {
		return
	}
	if window == l.next {
		l.takeNext(window)
	} else if window != l.current {
		return
	}
	if l.next == nil {
		l.requests.failed(failure.err)
	}
	if failure.kind == windowFailureSource {
		l.Quiet()
	}
	l.FailWith(failure.err)
}

func (l *orderedList) retired(window *orderedWindow) {
	switch window {
	case l.next:
		l.next = nil
		l.settle()
	case l.current:
		l.current = nil
	default:
		return
	}
	if l.next == nil && l.current == nil {
		l.inGap = true
	}
}

func (l *orderedList) closeWindows() {
	if l.current != nil {
		l.current.close()
	}
	if l.next != nil {
		l.next.close()
	}
	l.next = nil
	l.current = nil
	l.settle()
}

func (l *orderedList) takeNext(window *orderedWindow) {
	if l.current != nil {
		l.current.close()
	}
	l.next = nil
	l.current = window
	l.settle()
}

func (l *orderedList) settle() {
	if l.settled != nil {
		close(l.settled) //portlint:allow doubleclose guarded by l.settled single-close state transition
		l.settled = nil
	}
}

func (l *orderedList) keep(window *orderedWindow) {
	if l.pages.Whole {
		l.memory.clear()
		return
	}
	l.memory.keepOrdered(window.read, window.end)
}

var _ = contracts.SameOrder

func (l *orderedList) restarted(window *orderedWindow) {
	if l.Detached() {
		return
	}
	read := l.readOf(window.source)
	latest := l.next
	if latest == nil {
		latest = l.current
	}
	switch window {
	case latest:
		window.restart(read, l.requests.reading(read))
	case l.current:
		window.restart(read, 0)
	}
}

func (l *orderedList) readOf(source *OrderedSource) OrderedRead {
	return OrderedRead{
		Provider: l.member.Provider(),
		Member:   l.member.Member,
		Order:    l.member.Data,
		Input:    source.InputKey(),
	}
}
