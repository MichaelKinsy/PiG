package host

import (
	"context"
	"testing"

	"github.com/MichaelKinsy/PiG/chord"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/state"
)

// Ports ERNDL-1304 host admission closure, member-name refusal, and older-consumer GrantedAt behavior (D149/D153).
func TestHostTicksAdmissionAndOlderConsumerERNDL1304(t *testing.T) {
	modeContract := mustContract(contracts.Local("test.ticks.mode", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("mode", contracts.Str()),
			contracts.Mem("set", contracts.NewMethod(contracts.Str())),
		},
	}))
	serveMode := func(fh FacetHost, initial string) error {
		return fh.Serve(modeContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
			w := self.Writable(initial)
			return contracts.MembersImplementation{
				State: map[string]chord.Watchable[delta.JsonValue]{"mode": self.Derive([]any{w}, func(v []any) (delta.JsonValue, error) { return v[0], nil })},
				Methods: map[string]contracts.MethodFunction{
					"set": func(v delta.JsonValue, _ context.Context) (delta.JsonValue, error) { return nil, w.Set(v) },
				},
			}, nil
		}, ServeOptions{})
	}

	notesV1 := mustContract(contracts.Remote("test.ticks.notes", contracts.RemoteDeclaration{
		Version:     1,
		Params:      contracts.Params{},
		HostAddress: func(*delta.JsonObject) (contracts.Address, error) { return Server.Address(nil), nil },
		State: []contracts.RemoteStateEntry{
			contracts.StateEntry("title", contracts.Str()),
			contracts.StateEntry("draft", contracts.Str()),
		},
		Methods: []contracts.RemoteMethodEntry{
			contracts.Meth("add", contracts.NewMethod(contracts.Str(), contracts.Str())),
		},
		Ticks: []contracts.TickEntry{
			contracts.Tick("edit", contracts.TickDeclaration{Gives: []string{"draft", "add"}}),
			contracts.Tick("admin", contracts.TickDeclaration{Gives: []string{"edit"}}),
		},
	}))
	notesV2, err := contracts.Evolve(notesV1, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
		return e.SplitTick("edit", []contracts.TickEntry{
			contracts.Tick("draftTick", contracts.TickDeclaration{Gives: []string{"draft"}}),
			contracts.Tick("addTick", contracts.TickDeclaration{Gives: []string{"add"}}),
		})
	})
	must(t, err)

	t.Run("admit expands tick closure to ticks and members; naming a member breaks admission", func(t *testing.T) {
		var errs hostErrors
		h := newHost(t, HostOptions{Address: new(Server.Address(nil)), Principal: ownerPrincipal(), OnError: errs.push})
		defer closeHosts(t, h)
		mustLoad(t)(h.Load([]HostFacet{{Name: "@test/ticks", Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
			if err := serveMode(fh, "admin"); err != nil {
				return err
			}
			return fh.Serve(notesV1, func(_ *delta.JsonObject, _ data.Principal, admitted AdmittedValue, _ Self) (contracts.MembersImplementation, error) {
				if !admitted.Granted["admin"] || !admitted.Granted["edit"] || !admitted.Granted["draft"] || !admitted.Granted["add"] {
					t.Errorf("admitted.Granted = %v, want admin+edit+draft+add", admitted.Granted)
				}
				return contracts.MembersImplementation{
					State:      map[string]chord.Watchable[delta.JsonValue]{"title": Expose(state.NewConstant("t"))},
					StateBuild: map[string]contracts.StateBuilder{"draft": func() chord.Watchable[delta.JsonValue] { return Expose(state.NewConstant("d")) }},
					Methods:    map[string]contracts.MethodFunction{"add": func(a delta.JsonValue, _ context.Context) (delta.JsonValue, error) { return a, nil }},
				}, nil
			}, ServeOptions{Admit: func(_ *delta.JsonObject, _ data.Principal, self AdmitSelf) (chord.Watchable[delta.JsonValue], error) {
				m := self.Get(modeContract, jsonObject()).Member("mode")
				return self.Derive([]any{m}, func(vals []any) (delta.JsonValue, error) {
					switch vals[0] {
					case "admin":
						return Allow(delta.JsonObjectOf("granted", []delta.JsonValue{"admin"})), nil
					case "admin_redundant":
						// Same closure as ["admin"] because admin already gives edit (D153 Q8).
						return Allow(delta.JsonObjectOf("granted", []delta.JsonValue{"admin", "edit"})), nil
					default:
						// Naming a member instead of a tick must break the admission.
						return Allow(delta.JsonObjectOf("granted", []delta.JsonValue{"add"})), nil
					}
				}), nil
			}})
		})}}, background))

		modeRef := mustGet(t, h, modeContract, jsonObject())
		defer modeRef.Release()
		ref := mustGet(t, h, notesV1, jsonObject())
		defer ref.Release()
		g, err := ref.Granted()
		must(t, err)
		if !g["admin"] || !g["edit"] || !g["draft"] || !g["add"] {
			t.Fatalf("ref.Granted = %v, want admin+edit+draft+add", g)
		}
		if got, err := ref.Call("add", "hi", background); err != nil || got != "hi" {
			t.Fatalf("Call(add) = %v, %v", got, err)
		}
		// Switching to redundant ["admin", "edit"] produces the same closure (no rebuild / stays live).
		_, err = modeRef.Call("set", "admin_redundant", background)
		must(t, err)
		if got, err := ref.Call("add", "ok", background); err != nil || got != "ok" {
			t.Fatalf("Call(add) after same-closure update = %v, %v", got, err)
		}
		// Switching to member name ["add"] breaks the admission.
		_, err = modeRef.Call("set", "member_name", background)
		must(t, err)
		rhWaitFor(t, func() bool { return stateOfRef(ref).Kind == RefStateFailed })
		if st := stateOfRef(ref); st.Cause.Kind != data.FailureBroken {
			t.Fatalf("state after member grant = %+v, want failure broken", st)
		}
	})

	t.Run("older consumer gets v1 tick only when all split targets are granted (D153 Q1)", func(t *testing.T) {
		h := newHost(t, HostOptions{Address: new(Server.Address(nil)), Principal: ownerPrincipal(), OnError: func(HostError) {}})
		defer closeHosts(t, h)
		mustLoad(t)(h.Load([]HostFacet{{Name: "@test/v2", Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
			if err := serveMode(fh, "partial"); err != nil {
				return err
			}
			return fh.Serve(notesV2, func(_ *delta.JsonObject, _ data.Principal, _ AdmittedValue, _ Self) (contracts.MembersImplementation, error) {
				return contracts.MembersImplementation{
					State:      map[string]chord.Watchable[delta.JsonValue]{"title": Expose(state.NewConstant("t"))},
					StateBuild: map[string]contracts.StateBuilder{"draft": func() chord.Watchable[delta.JsonValue] { return Expose(state.NewConstant("d")) }},
					Methods:    map[string]contracts.MethodFunction{"add": func(a delta.JsonValue, _ context.Context) (delta.JsonValue, error) { return a, nil }},
				}, nil
			}, ServeOptions{
				Accepts: contracts.AcceptsTable{{Name: "1", Value: contracts.VersionMappings{}}},
				Admit: func(_ *delta.JsonObject, _ data.Principal, self AdmitSelf) (chord.Watchable[delta.JsonValue], error) {
					m := self.Get(modeContract, jsonObject()).Member("mode")
					return self.Derive([]any{m}, func(vals []any) (delta.JsonValue, error) {
						if vals[0] == "partial" {
							return Allow(delta.JsonObjectOf("granted", []delta.JsonValue{"addTick"})), nil
						}
						return Allow(delta.JsonObjectOf("granted", []delta.JsonValue{"addTick", "draftTick"})), nil
					}), nil
				},
			})
		})}}, background))

		modeRef := mustGet(t, h, modeContract, jsonObject())
		defer modeRef.Release()
		ref := mustGet(t, h, notesV1, jsonObject())
		defer ref.Release()
		g, err := ref.Granted()
		must(t, err)
		if g["edit"] || !g["add"] || g["draft"] {
			t.Fatalf("partial split v1 ref.Granted = %v, want add only (no edit)", g)
		}
		_, err = modeRef.Call("set", "both", background)
		must(t, err)
		rhWaitFor(t, func() bool {
			g2, err := ref.Granted()
			return err == nil && g2["edit"] && g2["add"] && g2["draft"]
		})
	})
}

// Ports packages/chord/test/host/adapted.test.ts (Pi e9c339709b, 6c78f467d6, d85af22c5c, ERNDL-1358):
// a removed method's replacement receives the attempt's current methods and state members (omitting ungranted
// grantable members) and runs only for callers granted the removed method through an older tick.
func TestMethodReplacementReceivesCurrentMembersAndRespectsGrantsERNDL1358(t *testing.T) {
	v1 := mustContract(contracts.Remote("test.r1358.notes", contracts.RemoteDeclaration{
		Version:     1,
		Params:      contracts.Params{},
		HostAddress: func(*delta.JsonObject) (contracts.Address, error) { return Server.Address(nil), nil },
		State: []contracts.RemoteStateEntry{
			contracts.StateEntry("notes", contracts.Arr(contracts.Str())),
		},
		Methods: []contracts.RemoteMethodEntry{
			contracts.Meth("add", contracts.NewMethod(contracts.Str(), contracts.Int())),
			contracts.Meth("addPair", contracts.NewMethod(contracts.Str(), contracts.Int())),
		},
		Ticks: []contracts.TickEntry{
			contracts.Tick("write", contracts.TickDeclaration{Gives: []string{"add", "addPair"}}),
		},
	}))
	v2, err := contracts.Evolve(v1, func(e *contracts.RemoteEditor) *contracts.RemoteEditor {
		return e.RemoveMethod("addPair")
	})
	must(t, err)

	var sawCurrentStateLen int
	var sawMissingAdd bool
	h := newHost(t, HostOptions{Address: new(Server.Address(nil)), Principal: ownerPrincipal()})
	defer closeHosts(t, h)
	mustLoad(t)(h.Load([]HostFacet{{Name: "@test/r1358", Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
		return fh.Serve(v2, func(_ *delta.JsonObject, _ data.Principal, _ AdmittedValue, self Self) (contracts.MembersImplementation, error) {
			w := self.Writable([]any{})
			return contracts.MembersImplementation{
				State: map[string]chord.Watchable[delta.JsonValue]{
					"notes": self.Derive([]any{w}, func(vals []any) (delta.JsonValue, error) { return vals[0], nil }),
				},
				Methods: map[string]contracts.MethodFunction{
					"add": func(args delta.JsonValue, _ context.Context) (delta.JsonValue, error) {
						cur := w.Value()
						next := append(append([]any{}, cur.([]any)...), args.(string))
						if err := w.Set(next); err != nil {
							return nil, err
						}
						return float64(len(next)), nil
					},
				},
			}, nil
		}, ServeOptions{
			Admit: func(_ *delta.JsonObject, principal data.Principal, _ AdmitSelf) (chord.Watchable[delta.JsonValue], error) {
				if principal != nil && principal.Value("kind") == "owner" {
					return Expose(state.NewConstant(Allow(delta.JsonObjectOf("granted", []delta.JsonValue{"write"})))), nil
				}
				return Expose(state.NewConstant(Allow(delta.JsonObjectOf("granted", []delta.JsonValue{})))), nil
			},
			Accepts: contracts.AcceptsTable{{Name: "1", Value: contracts.VersionMappings{
				Methods: []contracts.Entry[contracts.MethodMapping]{{
					Name: "addPair",
					Value: contracts.MethodMapping{Call: func(args delta.JsonValue, ctx context.Context, current contracts.ReplacementMembers) (delta.JsonValue, error) {
						if current.State["notes"] != nil {
							if v := current.State["notes"].Value(); v != nil {
								sawCurrentStateLen = len(v.([]any))
							}
						}
						addFn := current.Methods["add"]
						if addFn == nil {
							sawMissingAdd = true
							return nil, data.Forbidden("missing add", "")
						}
						text := args.(string)
						if _, err := addFn(text+"-1", ctx); err != nil {
							return nil, err
						}
						return addFn(text+"-2", ctx)
					}},
				}},
			}}},
		})
	})}}, background))

	// Owner granted "write" in v2 is granted v1's removed "addPair" via GrantedAt and invokes current.Methods["add"] + current.State["notes"].
	ref := mustGet(t, h, v1, jsonObject())
	awaitLive(t, ref)
	res, err := ref.Call("addPair", "hi", background)
	must(t, err)
	if res != float64(2) || sawCurrentStateLen != 0 || sawMissingAdd {
		t.Fatalf("res=%v sawCurrentStateLen=%d sawMissingAdd=%v", res, sawCurrentStateLen, sawMissingAdd)
	}
	notesVal, err := ref.Member("notes").Value()
	must(t, err)
	expectEqual(t, "notes", notesVal, []any{"hi-1", "hi-2"})

	// A caller without the "write" tick is refused addPair with forbidden before the replacement runs.
	guestHost := newHost(t, HostOptions{Address: new(Server.Address(nil)), Principal: delta.JsonObjectOf("kind", "guest")})
	defer closeHosts(t, guestHost)
	// Serve the same contract/accepts on guestHost where guest is denied "write".
	mustLoad(t)(guestHost.Load([]HostFacet{{Name: "@test/r1358-guest", Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
		return fh.Serve(v2, func(_ *delta.JsonObject, _ data.Principal, _ AdmittedValue, self Self) (contracts.MembersImplementation, error) {
			return contracts.MembersImplementation{
				State:   map[string]chord.Watchable[delta.JsonValue]{"notes": Expose(state.NewConstant([]any{}))},
				Methods: map[string]contracts.MethodFunction{"add": func(delta.JsonValue, context.Context) (delta.JsonValue, error) { return float64(0), nil }},
			}, nil
		}, ServeOptions{
			Admit: func(_ *delta.JsonObject, _ data.Principal, _ AdmitSelf) (chord.Watchable[delta.JsonValue], error) {
				return Expose(state.NewConstant(Allow(delta.JsonObjectOf("granted", []delta.JsonValue{})))), nil
			},
			Accepts: contracts.AcceptsTable{{Name: "1", Value: contracts.VersionMappings{
				Methods: []contracts.Entry[contracts.MethodMapping]{{
					Name: "addPair",
					Value: contracts.MethodMapping{Call: func(delta.JsonValue, context.Context, contracts.ReplacementMembers) (delta.JsonValue, error) {
						t.Error("replacement must not run for ungranted caller")
						return nil, nil
					}},
				}},
			}}},
		})
	})}}, background))
	guestRef := mustGet(t, guestHost, v1, jsonObject())
	awaitLive(t, guestRef)
	if _, err := guestRef.Call("addPair", "nope", background); err == nil {
		t.Fatalf("guest addPair err = nil, want forbidden")
	} else if _, ok := data.IsChordErrorCode(err, data.CodeForbidden); !ok {
		t.Fatalf("guest addPair err = %v, want forbidden", err)
	}
}
