package host

import (
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

// Ports the ordered-list parts of packages/chord/src/host/list-requests.ts (ERNDL-1317).

// OrderedRead identifies what a list over an ordered member reads: provider object, member name, and effective order.
type OrderedRead struct {
	Provider string
	Member   string
	Order    *contracts.OrderedData
	// Input identifies the current input of a self.OrderedOver source (ERNDL-1399); nil for fixed sources.
	Input *struct{}
}

func sameOrderedRead(a, b OrderedRead) bool {
	return a.Provider == b.Provider && a.Member == b.Member && a.Input == b.Input && contracts.SameOrder(a.Order, b.Order)
}

type orderedWaiter struct {
	done chan struct{}
	err  error
}

type orderedListRequests struct {
	requested    int
	served       int
	forSuccessor int
	hasAsking    bool
	asking       OrderedRead
	base         int
	waiting      []*orderedWaiter
	firstWaiting int
}

func (r *orderedListRequests) reading(read OrderedRead) int {
	outstanding := r.requested - r.served
	kept := min(r.forSuccessor, outstanding)
	if r.hasAsking && sameOrderedRead(r.asking, read) {
		kept = outstanding
	}
	r.serve(r.requested - kept)
	r.forSuccessor = 0
	r.hasAsking = true
	r.asking = read
	r.base = r.served
	return kept
}

func (r *orderedListRequests) ask() *orderedWaiter {
	r.requested++
	return r.wait()
}

func (r *orderedListRequests) askNext() *orderedWaiter {
	r.forSuccessor++
	return r.ask()
}

func (r *orderedListRequests) shown(took int) {
	r.serve(r.base + took)
}

func (r *orderedListRequests) failed(err error) {
	if len(r.waiting) == 0 {
		return
	}
	waiting := r.waiting
	r.firstWaiting += len(waiting)
	r.waiting = nil
	for _, w := range waiting {
		w.err = err
		close(w.done) //portlint:allow doubleclose guarded by waiter settlement state machine
	}
}

func (r *orderedListRequests) ended() {
	r.forSuccessor = 0
	r.serve(r.requested)
	r.hasAsking = false
}

func (r *orderedListRequests) wait() *orderedWaiter {
	w := &orderedWaiter{done: make(chan struct{})}
	if len(r.waiting) == 0 {
		r.firstWaiting = r.requested
	}
	r.waiting = append(r.waiting, w)
	return w
}

func (r *orderedListRequests) serve(served int) {
	if served > r.served {
		r.served = served
	}
	for len(r.waiting) > 0 && r.firstWaiting <= r.served {
		w := r.waiting[0]
		r.waiting = r.waiting[1:]
		close(w.done) //portlint:allow doubleclose guarded by waiter settlement state machine
		r.firstWaiting++
	}
}
