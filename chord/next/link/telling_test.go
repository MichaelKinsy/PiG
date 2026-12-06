package link_test

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/chord/next/link"
)

// Ports packages/chord/test/link/telling.test.ts (ERNDL-1309).
func TestTellingLinkERNDL1309(t *testing.T) {
	t.Run("this side closing tells linkLost once and runs onClose", func(t *testing.T) {
		a, b := link.MemoryLinkPair()
		defer b.Close()
		var mu sync.Mutex
		var events []string
		add := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
		tl := link.NewTellingLink(a, link.TellingLinkEvents{
			LinkLost:   func() { add("lost") },
			LinkClosed: func() { add("closed") },
		})
		tl.OnClose(func() { add("listener") })
		tl.Close()
		tl.Close()
		tl.End()
		mu.Lock()
		got := slices.Clone(events)
		mu.Unlock()
		if !slices.Equal(got, []string{"lost", "listener"}) {
			t.Fatalf("events = %v, want [lost listener]", got)
		}
	})

	t.Run("peer side closing tells linkClosed once after onClose", func(t *testing.T) {
		a, b := link.MemoryLinkPair()
		var mu sync.Mutex
		var events []string
		done := make(chan struct{})
		add := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
		tl := link.NewTellingLink(a, link.TellingLinkEvents{
			LinkLost: func() { add("lost") },
			LinkClosed: func() {
				add("closed")
				close(done)
			},
		})
		tl.OnClose(func() {
			add("listener")
			// Closing inside the listener sees it closed already and does not report lost.
			tl.Close()
		})
		b.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for LinkClosed")
		}
		mu.Lock()
		got := slices.Clone(events)
		mu.Unlock()
		if !slices.Equal(got, []string{"listener", "closed"}) {
			t.Fatalf("events = %v, want [listener closed]", got)
		}
		// Setting onClose after close runs it immediately.
		late := false
		tl.OnClose(func() { late = true })
		if !late {
			t.Fatal("late onClose did not run")
		}
	})

	t.Run("End closes without telling either callback", func(t *testing.T) {
		a, b := link.MemoryLinkPair()
		defer b.Close()
		var mu sync.Mutex
		var events []string
		add := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
		tl := link.NewTellingLink(a, link.TellingLinkEvents{
			LinkLost:   func() { add("lost") },
			LinkClosed: func() { add("closed") },
		})
		tl.OnClose(func() { add("listener") })
		tl.End()
		tl.Close()
		mu.Lock()
		got := slices.Clone(events)
		mu.Unlock()
		if !slices.Equal(got, []string{"listener"}) {
			t.Fatalf("events = %v, want [listener]", got)
		}
	})
}
