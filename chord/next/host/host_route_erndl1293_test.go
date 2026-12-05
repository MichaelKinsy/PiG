package host

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/link"
)

// Ports packages/chord/test/host/route.test.ts (ERNDL-1293):
// - RouteHandle.Suspend returns whether the address was suspended (false when unheld)
// - RouteHandle.Recover retries a failed address, leaves a suspended address suspended
// - a resolve completing while suspended refuses the link (Refused before Close), tells holders suspended
// - a resolve rejecting while suspended reports no resolve_failed and tells holders suspended
// - a resolve under a lifted suspension (retry) takes its link, or re-resolves after rejection
// - a resolve under a suspension lifted by last-holder release refuses its link when nobody holds it now (D131)
func TestRouteRefusalAndRecoverERNDL1293(t *testing.T) {
	t.Run("suspend returns whether held and recover leaves suspended address suspended", func(t *testing.T) {
		r := relay(t, relayedOptions{})
		address := Session.Address(jsonObject("id", "S1"))
		if r.Route.Suspend(address) {
			t.Fatal("Suspend of unheld address returned true")
		}
		notes, err := r.Tab.Get(background, PlacedNotes, routeS("S1"), GetOptions{})
		must(t, err)
		if !r.Route.Suspend(address) {
			t.Fatal("Suspend of held address returned false")
		}
		r.RouteLinks()[0].Close()
		r.Transported()
		wantRouteWaiting(t, notes, "session|S1: suspended")
		if r.Route.Recover(address) {
			t.Fatal("Recover of suspended address started a resolve")
		}
		r.Transported()
		wantResolves(t, r, "session|S1")
		if !r.Route.Retry(address) {
			t.Fatal("Retry of suspended held address did not start a resolve")
		}
		r.Transported()
		wantRouteState(t, notes, RefStateLive)
		wantResolves(t, r, "session|S1", "session|S1")
	})

	t.Run("resolve completing while suspended refuses link in order and notifies holders", func(t *testing.T) {
		finish := make(chan struct{})
		var mu sync.Mutex
		var order []string
		r := relay(t, relayedOptions{Resolve: func(_ contracts.Address, worker func() resolved, ctx context.Context) (resolved, error) {
			chordctx.Suspend(ctx)
			<-finish
			made := worker()
			orig := made.Link
			made.Link = &closeHookLink{
				Link: orig,
				onClose: func() {
					mu.Lock()
					order = append(order, "closed")
					mu.Unlock()
				},
			}
			made.Refused = func() {
				mu.Lock()
				order = append(order, "refused")
				mu.Unlock()
			}
			return made, nil
		}})
		address := Session.Address(jsonObject("id", "S1"))
		notes, err := r.Tab.Hold(background, PlacedNotes, routeS("S1"), GetOptions{})
		must(t, err)
		r.Transported()
		wantRouteState(t, notes, RefStateLoading)
		if !r.Route.Suspend(address) {
			t.Fatal("Suspend during resolving returned false")
		}
		close(finish)
		r.Transported()
		wantRouteWaiting(t, notes, "session|S1: suspended")
		mu.Lock()
		gotOrder := append([]string(nil), order...)
		mu.Unlock()
		if len(gotOrder) < 2 || gotOrder[0] != "refused" || gotOrder[1] != "closed" {
			t.Fatalf("order = %v, want [refused closed ...]", gotOrder)
		}
	})

	t.Run("resolve rejecting while suspended does not report resolve_failed", func(t *testing.T) {
		finish := make(chan struct{})
		r := relay(t, relayedOptions{
			Resolve: func(_ contracts.Address, _ func() resolved, ctx context.Context) (resolved, error) {
				chordctx.Suspend(ctx)
				<-finish
				return resolved{}, errors.New("start aborted during stop")
			},
		})
		address := Session.Address(jsonObject("id", "S1"))
		notes, err := r.Tab.Hold(background, PlacedNotes, routeS("S1"), GetOptions{})
		must(t, err)
		r.Transported()
		if !r.Route.Suspend(address) {
			t.Fatal("Suspend returned false")
		}
		close(finish)
		r.Transported()
		wantRouteWaiting(t, notes, "session|S1: suspended")
		for _, e := range r.Errors.Server.All() {
			if e.Kind == ErrResolveFailed {
				t.Fatalf("unexpected resolve_failed reported: %+v", e)
			}
		}
	})

	t.Run("resolve rejecting after suspension lifted by retry resolves again without reporting", func(t *testing.T) {
		finish1 := make(chan struct{})
		var calls atomic.Int32
		r := relay(t, relayedOptions{
			Resolve: func(_ contracts.Address, worker func() resolved, ctx context.Context) (resolved, error) {
				if calls.Add(1) == 1 {
					chordctx.Suspend(ctx)
					<-finish1
					return resolved{}, errors.New("killed by earlier stop")
				}
				return worker(), nil
			},
		})
		address := Session.Address(jsonObject("id", "S1"))
		notes, err := r.Tab.Hold(background, PlacedNotes, routeS("S1"), GetOptions{})
		must(t, err)
		r.Transported()
		if !r.Route.Suspend(address) {
			t.Fatal("Suspend returned false")
		}
		r.Route.Retry(address)
		close(finish1)
		r.Transported()
		wantRouteState(t, notes, RefStateLive)
		if got := calls.Load(); got != 2 {
			t.Fatalf("resolve calls = %d, want 2", got)
		}
		for _, e := range r.Errors.Server.All() {
			if e.Kind == ErrResolveFailed {
				t.Fatalf("unexpected resolve_failed reported: %+v", e)
			}
		}
	})

	t.Run("D131 resolve completing after suspension lifted by last release refuses link", func(t *testing.T) {
		finish := make(chan struct{})
		var refused atomic.Bool
		var closed atomic.Bool
		r := relay(t, relayedOptions{Resolve: func(_ contracts.Address, worker func() resolved, ctx context.Context) (resolved, error) {
			chordctx.Suspend(ctx)
			<-finish
			made := worker()
			made.Link = &closeHookLink{Link: made.Link, onClose: func() { closed.Store(true) }}
			made.Refused = func() { refused.Store(true) }
			return made, nil
		}})
		address := Session.Address(jsonObject("id", "S1"))
		notes, err := r.Tab.Hold(background, PlacedNotes, routeS("S1"), GetOptions{})
		must(t, err)
		r.Transported()
		if !r.Route.Suspend(address) {
			t.Fatal("Suspend returned false")
		}
		notes.Release()
		r.Transported()
		close(finish)
		r.Transported()
		scopeEventually(t, "refused and closed", func() bool { return refused.Load() && closed.Load() })
		h := r.Server.(*chordHost)
		scopeEventually(t, "address forgotten", func() bool {
			var n int
			h.loop().Run(func() { n = len(h.routes["session"].addresses) })
			return n == 0
		})
	})
}

type closeHookLink struct {
	link.Link
	onClose func()
}

func (c *closeHookLink) Close() {
	if c.onClose != nil {
		c.onClose()
	}
	c.Link.Close()
}
