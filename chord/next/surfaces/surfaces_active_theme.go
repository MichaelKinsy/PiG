package surfaces

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/MichaelKinsy/PiG/chord"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/host"
	"github.com/MichaelKinsy/PiG/chord/next/registries"
)

// Ports packages/chord/src/surfaces/active-theme.ts. The active theme of a client (slice 11 §4b): the `Themes` registry
// on the client's host, the user's `ThemeChoice` (until it binds, or when the app serves none, the first theme of each
// mode) and the client's mode, combined; each change calls the client's writer.

// ThemeFollower is a client's active theme as it follows it: its mode can change (a page's colour scheme), and it ends.
type ThemeFollower struct {
	// SetMode says the client's mode changed: the active theme is chosen again.
	SetMode func(mode string)
	Stop    func()
}

// FollowActiveTheme follows the active theme on h for mode, calling changed with it at once (the fallback or the first
// of its mode) and at every change of the registry, the user's pick or the mode, until Stop. Stop ends its watches; so does the
// cancellation of ctx (a pick watch that ended before its start follows nothing).
func FollowActiveTheme(h host.Host, mode string, changed func(Theme), ctx context.Context) (*ThemeFollower, error) {
	ctx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	var themes []Theme
	var pick ThemePick
	current := mode
	// gate orders Stop against the pick watch's start: a watch is started only while the follower runs.
	var gate sync.Mutex
	var stopped atomic.Bool
	var out outbox
	update := func() {
		out.update(func() func() {
			mu.Lock()
			defer mu.Unlock()
			if stopped.Load() {
				return nil
			}
			theme := ActiveTheme(themes, pick, current)
			return func() {
				if !stopped.Load() {
					changed(theme)
				}
			}
		})
	}
	update()
	var stopsMu sync.Mutex
	var stops []func()
	addStop := func(stop func()) { stopsMu.Lock(); stops = append(stops, stop); stopsMu.Unlock() }
	stopAll := func() {
		gate.Lock()
		stopped.Store(true)
		gate.Unlock()
		cancel()
		stopsMu.Lock()
		defer stopsMu.Unlock()
		for _, stop := range stops {
			stop()
		}
	}
	registry, err := h.Registry(ctx, registries.Registry[any, any](Themes), host.GetOptions{})
	if err != nil {
		stopAll()
		return nil, err
	}
	registryWatch, err := registry.Watch(ctx)
	if err != nil {
		stopAll()
		return nil, err
	}
	addStop(func() { _, _ = registryWatch.Stop() })
	registryWatch.Start(func(_ context.Context, call chord.NativeWatchCall[any]) error {
		if call.Kind == chord.WatchCallValue {
			mu.Lock()
			themes, _ = call.Value.([]Theme)
			mu.Unlock()
			update()
		}
		return nil
	})
	mu.Lock()
	themes, _ = registryWatch.Value().([]Theme)
	mu.Unlock()
	update()
	choice, err := h.Hold(ctx, ThemeChoice, delta.NewJsonObject(0), host.GetOptions{})
	if err != nil {
		stopAll()
		return nil, err
	}
	addStop(choice.Release)
	// The pick follows once its hold binds, from the microtask that opens its watch in the turn that binds the hold (Pi:
	// `choice.pick.watch(ctx).then(start, () => {})`, not awaited): a change of the pick after the bind is a frame of the
	// watch. The hold ending (the follower stopped) before its first value is no error.
	choice.Member("pick").WatchThen(ctx, func(watch chord.WatchHandle[delta.JsonValue], err error) {
		if err != nil {
			return
		}
		gate.Lock()
		defer gate.Unlock()
		if stopped.Load() {
			// Nothing here may block (it is a microtask of the host's loop): Stop's cancel() aborts this watch, and the hold's release ends it.
			return
		}
		addStop(func() { _, _ = watch.Stop() })
		// pig divergence (D636): the pick the watch was acquired with is applied before Start. Pi sets `pick` only in a listener
		// call (`choice.pick.watch(ctx).then((watch) => watch.start(...))`), so a theme stored before this client's hold had
		// its first values was never applied. The follower's callback must not run inside this microtask of the host's loop: the
		// value is applied and the listener started on a goroutine, in that order; what the watch gets meanwhile waits in it for
		// Start.
		acquired := watch.Value()
		//portlint:allow golifetime ends with the update and the start below: neither waits for the host
		go func() { //portlint:allow asyncorder the acquired pick is applied, then the listener started, in that order on this one goroutine
			// Pi ERNDL-1291 (9bc7cc55a2): the pick at the start writes only a theme it changes, so a start without a pick
			// writes no third time; every later pick writes, even if it keeps the same active theme.
			applyPick := func(raw delta.JsonValue, atStart bool) {
				var nextPick ThemePick
				if value, ok := raw.(*delta.JsonObject); ok {
					nextPick = ThemePick{Dark: idOf(value.Value("dark")), Light: idOf(value.Value("light"))}
				}
				mu.Lock()
				unchanged := atStart && ActiveTheme(themes, nextPick, current).ID == ActiveTheme(themes, pick, current).ID
				pick = nextPick
				mu.Unlock()
				if !unchanged {
					update()
				}
			}
			applyPick(acquired, true)
			// Stop marks the follower stopped under gate before it ends the watches: a follower stopped by now starts nothing.
			gate.Lock()
			defer gate.Unlock()
			if stopped.Load() {
				return
			}
			// The caller may cancel the ctx it passed instead of calling Stop: the watch has ended then, and there is nothing to follow
			// (Pi: `watch(ctx).then(start, () => {})` ignores it).
			chord.StartUnlessEnded(func() {
				watch.Start(func(_ context.Context, call chord.WatchCall[delta.JsonValue]) error {
					if call.Kind == chord.WatchCallValue {
						applyPick(call.Value, false)
					}
					return nil
				})
			})
		}()
	})
	return &ThemeFollower{
		SetMode: func(next string) {
			mu.Lock()
			current = next
			mu.Unlock()
			update()
		},
		Stop: stopAll,
	}, nil
}

func idOf(value any) *string {
	if text, ok := value.(string); ok {
		return &text
	}
	return nil
}
