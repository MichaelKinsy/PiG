package surfaces

import (
	"context"
	"fmt"
	"sync"

	"github.com/MichaelKinsy/PiG/chord"
	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/host"
	next "github.com/MichaelKinsy/PiG/chord/next/surfaces"
)

// Ports packages/chord/src/node/surfaces/current.ts (ERNDL-1294). The scripts objects a surface serves (slice 11 §1,
// decision "Slice 11, P5"): on the server, one local object per surface follows the surface build's state
// (`self.follow`: building, or the set it published), and the surface's scripts object (WebScripts, TuiScripts), made
// per principal, shows it. Nothing is pushed: whatever the build shows reaches every holder, also one that held during
// the build.

// SurfaceName is a surface: the web (pages) or the terminal.
type SurfaceName string

const (
	Web SurfaceName = "web"
	Tui SurfaceName = "tui"
)

// current is the local object following a surface's state, by surface.
var current = map[SurfaceName]*contracts.Contract{
	Web: currentContract("chord.web.current"),
	Tui: currentContract("chord.tui.current"),
}

// scripts is the scripts object each surface serves.
var scripts = map[SurfaceName]*contracts.Contract{Web: next.WebScripts, Tui: next.TuiScripts}

// currentContract is the contract of a surface's state as the server follows it (version 2, ERNDL-1294).
func currentContract(name string) *contracts.Contract {
	contract, err := contracts.Local(name, contracts.LocalDeclaration{
		Version: 2,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("scripts", next.ScriptsStateSchema),
		},
	})
	if err != nil {
		panic(err)
	}
	return contract
}

// ScriptsFacet is the surface's facet: the object following attach (the surface build's ScriptsState observer) and the
// surface's scripts object for every principal that may hold it.
//
// A surface that is none of the two fails the facet's load.
func ScriptsFacet(surface SurfaceName, attach host.FollowAttach[delta.JsonValue]) host.Facet {
	contract, ok := current[surface]
	if !ok {
		return host.DefineFacet(func(host.FacetHost, host.FacetSelf) error {
			return fmt.Errorf("surfaces: unknown surface %q", surface)
		})
	}
	return host.DefineFacet(func(h host.FacetHost, _ host.FacetSelf) error {
		err := h.Serve(contract, func(_ *delta.JsonObject, self host.Self) (contracts.MembersImplementation, error) {
			return contracts.MembersImplementation{
				State: map[string]chord.Watchable[delta.JsonValue]{
					"scripts": self.Follow(attach),
				},
			}, nil
		}, host.ServeOptions{})
		if err != nil {
			return err
		}
		return h.Serve(scripts[surface], func(_ *delta.JsonObject, _ data.Principal, self host.Self) (contracts.MembersImplementation, error) {
			now := self.Get(contract, delta.NewJsonObject(0))
			return contracts.MembersImplementation{
				State: map[string]chord.Watchable[delta.JsonValue]{
					"scripts": self.Derive([]any{now.Member("scripts")}, func(values []any) (delta.JsonValue, error) { return values[0], nil }),
				},
			}, nil
		}, host.ServeOptions{})
	})
}

// ScriptsSource is an observable ScriptsState holder (building, then each built ScriptSet) whose Attach method feeds
// ScriptsFacet via self.Follow.
type ScriptsSource struct {
	mu        sync.Mutex
	state     next.ScriptsState
	observers map[host.FollowObserver[any]]struct{}
}

// NewScriptsSource returns a ScriptsSource starting at initial.
func NewScriptsSource(initial next.ScriptsState) *ScriptsSource {
	return &ScriptsSource{
		state:     initial,
		observers: map[host.FollowObserver[any]]struct{}{},
	}
}

// Attach implements host.FollowAttach[delta.JsonValue].
func (s *ScriptsSource) Attach(observer host.FollowObserver[any], _ context.Context) (*host.FollowAttachment[delta.JsonValue], error) {
	s.mu.Lock()
	s.observers[observer] = struct{}{}
	value := s.state.JSON()
	s.mu.Unlock()
	return &host.FollowAttachment[delta.JsonValue]{
		Value: value,
		Detach: func() {
			s.mu.Lock()
			delete(s.observers, observer)
			s.mu.Unlock()
		},
	}, nil
}

// Show updates the state to built with set unless it already shows an identical set, advancing every observer.
func (s *ScriptsSource) Show(set next.ScriptSet) {
	s.mu.Lock()
	if s.state.Kind == next.ScriptsStateBuilt && sameScriptSet(s.state.Set, set) {
		s.mu.Unlock()
		return
	}
	s.state = next.ScriptsState{Kind: next.ScriptsStateBuilt, Set: set}
	val := s.state.JSON()
	obs := make([]host.FollowObserver[any], 0, len(s.observers))
	for o := range s.observers {
		obs = append(obs, o)
	}
	s.mu.Unlock()
	call := chord.WatchCall[any]{Kind: chord.WatchCallValue, Value: val, Ops: delta.Ops{delta.Op{"r", val}}}
	bg := chordctx.Background()
	for _, o := range obs {
		o.Advance(call, bg)
	}
}

// Clear detaches all observer references when a surface closes.
func (s *ScriptsSource) Clear() {
	s.mu.Lock()
	clear(s.observers)
	s.mu.Unlock()
}
