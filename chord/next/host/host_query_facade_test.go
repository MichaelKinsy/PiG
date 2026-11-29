package host

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MichaelKinsy/PiG/chord"
	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/documents"
	"github.com/MichaelKinsy/PiG/chord/next/store"
)

// Ports packages/chord/test/host/named-query.test.ts (ERNDL-1290: a facade re-exposes a reference's named queries, D115, D125).
func TestQueryFacadeERNDL1290(t *testing.T) {
	itemSchema := exObj(exProp("id", exStr()), exProp("name", exStr()))
	wrongItemSchema := exObj(exProp("id", exStr()), exProp("title", exStr()))
	byNameArg := exObj(exProp("name", exStr()))
	wrongArg := exObj(exProp("prefix", exStr()))
	allArg := exObj()

	rowsTable := mustTableDef("facade_persons", store.TableOptions{
		Version: 1,
		Columns: []store.ColumnProp{
			store.Col("id", store.Str()),
			store.Col("name", store.Str()),
		},
		Key: []string{"id"},
	})

	ownerContract := mustContract(contracts.Local("app.facade.owner", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("persons", contracts.Queries(itemSchema, []contracts.Property{
				exProp("all", allArg),
				exProp("byName", byNameArg),
			})),
			contracts.Mem("put", contracts.NewMethod(itemSchema)),
		},
	}))

	// Facade exposes a subset (only "all" and "byName") under a different member name "people".
	facadeContract := mustContract(contracts.Local("app.facade.mid", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("people", contracts.Queries(itemSchema, []contracts.Property{
				exProp("all", allArg),
			})),
		},
	}))

	// Second-hop facade chains through facadeContract.
	outerFacadeContract := mustContract(contracts.Local("app.facade.outer", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("everyone", contracts.Queries(itemSchema, []contracts.Property{
				exProp("all", allArg),
			})),
		},
	}))

	readerContract := mustContract(contracts.Local("app.facade.reader", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("rows", contracts.Obj(contracts.Prop("rows", contracts.Arr(itemSchema)), contracts.Prop("moreAfter", contracts.Bool()))),
			contracts.Mem("total", contracts.Int()),
			contracts.Mem("list", contracts.Obj(
				contracts.Prop("rows", contracts.Arr(itemSchema)),
				contracts.Prop("moreAfter", contracts.Bool()),
			)),
			contracts.Mem("more", contracts.NewMethod()),
		},
	}))

	ownerPlugin := func(prefix string, declare func(StoreSelf)) HostFacet {
		return HostFacet{
			Name: "@test/owner",
			Facet: DefineFacet(func(h FacetHost, _ FacetSelf) error {
				return h.Serve(ownerContract, func(_ *delta.JsonObject, plain Self) (contracts.MembersImplementation, error) {
					self := plain.(StoreSelf)
					table := self.Table(rowsTable)
					if declare != nil {
						declare(self)
					}
					persons := self.Queries(table, QueriesOptions{
						Map: func(row store.Row, _ PartnerRow) (delta.JsonValue, error) {
							return jsonObject("id", row["id"], "name", prefix+row["name"].(string)), nil
						},
						Reads: []string{"id", "name"},
					}, map[string]QueryBuilder{
						"all": {Build: func(delta.JsonValue) *store.Query {
							return store.NewQuery(rowsTable).OrderBy(func(r, _ store.ColumnRefs) *store.ColumnRef { return r["id"] }, "asc")
						}},
						"byName": {Build: func(args delta.JsonValue) *store.Query {
							name := args.(*delta.JsonObject).Value("name").(string)
							return store.NewQuery(rowsTable).
								Where(func(r, _ store.ColumnRefs) store.Condition { return store.Eq(r["name"], name) }).
								OrderBy(func(r, _ store.ColumnRefs) *store.ColumnRef { return r["id"] }, "asc")
						}},
					})
					return contracts.MembersImplementation{
						Queries: map[string]map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue]{"persons": persons},
						Methods: map[string]contracts.MethodFunction{
							"put": exMethod(func(args *delta.JsonObject, ctx context.Context) (delta.JsonValue, error) {
								_, err := self.Tx(func(tx documents.Tx) (any, error) {
									return nil, tx.Put(table, store.Row{
										"id":   args.Value("id"),
										"name": args.Value("name"),
									})
								}, ctx)
								return nil, err
							}),
						},
					}, nil
				}, ServeOptions{})
			}),
		}
	}

	facadePlugin := func(declare func(Self)) HostFacet {
		return HostFacet{
			Name: "@test/facade",
			Facet: DefineFacet(func(h FacetHost, _ FacetSelf) error {
				return h.Serve(facadeContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					owner := self.Get(ownerContract, jsonObject())
					if declare != nil {
						declare(self)
					}
					return contracts.MembersImplementation{
						Queries: map[string]map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue]{
							"people": ReexposeQueries(owner, "persons"),
						},
					}, nil
				}, ServeOptions{})
			}),
		}
	}

	outerFacadePlugin := func() HostFacet {
		return HostFacet{
			Name: "@test/outer",
			Facet: DefineFacet(func(h FacetHost, _ FacetSelf) error {
				return h.Serve(outerFacadeContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					mid := self.Get(facadeContract, jsonObject())
					return contracts.MembersImplementation{
						Queries: map[string]map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue]{
							"everyone": ReexposeQueries(mid, "people"),
						},
					}, nil
				}, ServeOptions{})
			}),
		}
	}

	t.Run("member check refuses wrong item schema, missing query, or wrong arg schema", func(t *testing.T) {
		cases := []struct {
			name     string
			contract *contracts.Contract
			wantErr  string
		}{
			{
				name: "wrong item schema",
				contract: mustContract(contracts.Local("app.facade.baditem", contracts.LocalDeclaration{
					Version: 1,
					Params:  contracts.Params{},
					Members: []contracts.LocalEntry{
						contracts.Mem("people", contracts.Queries(wrongItemSchema, []contracts.Property{exProp("all", allArg)})),
					},
				})),
				wantErr: "with another item schema",
			},
			{
				name: "missing query",
				contract: mustContract(contracts.Local("app.facade.missing", contracts.LocalDeclaration{
					Version: 1,
					Params:  contracts.Params{},
					Members: []contracts.LocalEntry{
						contracts.Mem("people", contracts.Queries(itemSchema, []contracts.Property{exProp("unknown", allArg)})),
					},
				})),
				wantErr: `has no query "unknown"`,
			},
			{
				name: "wrong arg schema",
				contract: mustContract(contracts.Local("app.facade.badarg", contracts.LocalDeclaration{
					Version: 1,
					Params:  contracts.Params{},
					Members: []contracts.LocalEntry{
						contracts.Mem("people", contracts.Queries(itemSchema, []contracts.Property{exProp("byName", wrongArg)})),
					},
				})),
				wantErr: `query "byName" has another argument schema`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var errs hostErrors
				h := newHost(t, HostOptions{Store: memoryStore(t), OnError: errs.push})
				badFacet := HostFacet{
					Name: "@test/bad",
					Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
						return fh.Serve(tc.contract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
							owner := self.Get(ownerContract, jsonObject())
							return contracts.MembersImplementation{
								Queries: map[string]map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue]{
									"people": ReexposeQueries(owner, "persons"),
								},
							}, nil
						}, ServeOptions{})
					}),
				}
				mustLoad(t)(h.Load([]HostFacet{ownerPlugin("", nil), badFacet}, background))
				_, err := h.Get(background, tc.contract, jsonObject(), GetOptions{})
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("reads LiveQuery, Count, List, Page across 2-hop chained facades and survives owner + facade restarts", func(t *testing.T) {
		var readerFactories atomic.Int32
		readerPlugin := HostFacet{
			Name: "@test/reader",
			Facet: DefineFacet(func(h FacetHost, _ FacetSelf) error {
				return h.Serve(readerContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					readerFactories.Add(1)
					outer := self.Get(outerFacadeContract, jsonObject())
					q := outer.Queries("everyone")["all"]
					rows := self.LiveQuery(q, jsonObject(), 10)
					total := self.Count(q, jsonObject())
					lst := self.List("people", []ListSource{{Query: q, Args: jsonObject()}}, ListOptions{First: 2})
					return contracts.MembersImplementation{
						State: map[string]chord.Watchable[delta.JsonValue]{
							"rows":  rows,
							"total": total,
							"list":  lst.Value(),
						},
						Methods: map[string]contracts.MethodFunction{
							"more": func(_ delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
								return nil, lst.More(ctx)
							},
						},
					}, nil
				}, ServeOptions{})
			}),
		}

		h := newHost(t, HostOptions{Store: memoryStore(t), OnError: (&hostErrors{}).push})
		mustLoad(t)(h.Load([]HostFacet{ownerPlugin("", nil), facadePlugin(nil), outerFacadePlugin(), readerPlugin}, background))

		owner := mustGet(t, h, ownerContract, jsonObject())
		outer := mustGet(t, h, outerFacadeContract, jsonObject())
		reader := mustGet(t, h, readerContract, jsonObject())
		defer owner.Release()
		defer outer.Release()
		defer reader.Release()

		for _, row := range [][2]string{{"1", "ada"}, {"2", "grace"}, {"3", "linus"}} {
			_, err := owner.Call("put", jsonObject("id", row[0], "name", row[1]), background)
			must(t, err)
		}
		deliveredOn(h)
		lsSettled(h)

		// Page directly through 2-hop facade.
		page, err := outer.Queries("everyone")["all"].Page(jsonObject(), 2, background, contracts.QueryPageOptions{})
		must(t, err)
		if len(page.Items) != 2 || page.Next == nil {
			t.Fatalf("page = %+v, want 2 items + cursor", page)
		}

		// Count and LiveQuery see all 3 rows.
		gotTotal, err := reader.Member("total").Value()
		must(t, err)
		if gotTotal != float64(3) {
			t.Fatalf("total = %v, want 3", gotTotal)
		}

		// Owner restart does NOT restart reader; reader picks up new mapping prefix.
		reloadMust(t)(h.Reload([]HostFacet{ownerPlugin("v2:", nil), facadePlugin(nil), outerFacadePlugin(), readerPlugin}, background, ReloadOptions{}))
		deliveredOn(h)
		lsSettled(h)
		if got := readerFactories.Load(); got != 1 {
			t.Fatalf("reader factories after owner reload = %d, want 1", got)
		}
		gotRows, err := reader.Member("rows").Value()
		must(t, err)
		firstRow := gotRows.(*delta.JsonObject).Value("rows").([]any)[0].(*delta.JsonObject)
		if got := firstRow.Value("name"); got != "v2:ada" {
			t.Fatalf("first row name after owner reload = %v, want v2:ada", got)
		}

		// Facade restart with paused open: reader keeps last value during gap (D115/D125),
		// list.more waits for successor, then completes once facade goes live.
		opening, releaseOpen := make(chan struct{}), make(chan struct{})
		pausedFacade := facadePlugin(func(self Self) {
			self.Open(func(ctx context.Context) (any, error) {
				close(opening)
				_, _ = chordctx.Receive(ctx, releaseOpen)
				return nil, nil
			}, func(any, NativeCloseReason, context.Context) error { return nil })
		})
		reloaded := make(chan error, 1)
		go func() {
			_, err := h.Reload([]HostFacet{ownerPlugin("v2:", nil), pausedFacade, outerFacadePlugin(), readerPlugin}, background, ReloadOptions{})
			reloaded <- err
		}()
		<-opening
		deliveredOn(h)

		// Reader keeps its last rows (no failure) while facade is mid-restart.
		stillTotal, err := reader.Member("total").Value()
		must(t, err)
		if stillTotal != float64(3) {
			t.Fatalf("total during facade gap = %v, want 3", stillTotal)
		}

		moreDone := make(chan error, 1)
		go func() {
			_, err := reader.Call("more", nil, background)
			moreDone <- err
		}()
		deliveredOn(h)
		select {
		case err := <-moreDone:
			t.Fatalf("list.more completed during facade gap: err=%v", err)
		default:
		}

		close(releaseOpen)
		must(t, <-reloaded)
		must(t, <-moreDone)
		deliveredOn(h)
		lsSettled(h)

		listVal, err := reader.Member("list").Value()
		must(t, err)
		listObj := listVal.(*delta.JsonObject)
		if gotLen := len(listObj.Value("rows").([]any)); gotLen != 3 {
			t.Fatalf("list rows after more = %d, want 3", gotLen)
		}
		if gotMore := listObj.Value("moreAfter"); gotMore != false {
			t.Fatalf("list moreAfter = %v, want false", gotMore)
		}
		if got := readerFactories.Load(); got != 1 {
			t.Fatalf("reader factories after facade reload = %d, want 1", got)
		}
	})

	t.Run("failed provider on facade path with Chord own not_ready fails re-read rather than treating as gap (D125)", func(t *testing.T) {
		earlyNativeOwner := ownerPlugin("", func(self StoreSelf) {
			var later Native[any]
			self.Open(func(context.Context) (any, error) {
				return later.Value()
			}, func(any, NativeCloseReason, context.Context) error { return nil })
			later = self.Open(func(context.Context) (any, error) {
				return 1, nil
			}, func(any, NativeCloseReason, context.Context) error { return nil })
		})

		argReaderContract := mustContract(contracts.Local("app.facade.argreader", contracts.LocalDeclaration{
			Version: 1,
			Params:  contracts.Params{},
			Members: []contracts.LocalEntry{
				contracts.Mem("total", contracts.Int()),
				contracts.Mem("show", contracts.NewMethod(exStr())),
			},
		}))
		byNameFacadeContract := mustContract(contracts.Local("app.facade.byname", contracts.LocalDeclaration{
			Version: 1,
			Params:  contracts.Params{},
			Members: []contracts.LocalEntry{
				contracts.Mem("people", contracts.Queries(itemSchema, []contracts.Property{
					exProp("byName", byNameArg),
				})),
			},
		}))
		byNameFacade := HostFacet{
			Name: "@test/byname-facade",
			Facet: DefineFacet(func(h FacetHost, _ FacetSelf) error {
				return h.Serve(byNameFacadeContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					owner := self.Get(ownerContract, jsonObject())
					return contracts.MembersImplementation{
						Queries: map[string]map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue]{
							"people": ReexposeQueries(owner, "persons"),
						},
					}, nil
				}, ServeOptions{})
			}),
		}
		argReader := HostFacet{
			Name: "@test/argreader",
			Facet: DefineFacet(func(h FacetHost, _ FacetSelf) error {
				return h.Serve(argReaderContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					mid := self.Get(byNameFacadeContract, jsonObject())
					name := self.Writable("ada")
					args := self.Derive([]any{name}, func(vals []any) (delta.JsonValue, error) {
						return jsonObject("name", vals[0]), nil
					})
					total := self.Count(mid.Queries("people")["byName"], args)
					return contracts.MembersImplementation{
						State: map[string]chord.Watchable[delta.JsonValue]{"total": total},
						Methods: map[string]contracts.MethodFunction{
							"show": func(v delta.JsonValue, _ context.Context) (delta.JsonValue, error) {
								return nil, name.Set(v.(string))
							},
						},
					}, nil
				}, ServeOptions{})
			}),
		}

		h := newHost(t, HostOptions{Store: memoryStore(t), OnError: (&hostErrors{}).push})
		mustLoad(t)(h.Load([]HostFacet{ownerPlugin("", nil), byNameFacade, argReader}, background))
		source := mustGet(t, h, ownerContract, jsonObject())
		mid := mustGet(t, h, byNameFacadeContract, jsonObject())
		reader := mustGet(t, h, argReaderContract, jsonObject())
		defer source.Release()
		defer mid.Release()
		defer reader.Release()

		_, err := reader.Member("total").Value()
		must(t, err)

		// Reload owner with earlyNative: its activation fails with Chord's own CodeNotReady ("native #2: not open yet").
		_, _ = h.Reload([]HostFacet{earlyNativeOwner, byNameFacade, argReader}, background, ReloadOptions{})
		deliveredOn(h)
		lsSettled(h)

		srcState := rhState(source)
		if srcState.Kind != RefStateFailed || srcState.Cause.Error.Code != data.CodeNotReady {
			t.Fatalf("source state = %+v, want failed not_ready", srcState)
		}
		if !strings.Contains(srcState.Cause.Error.Message, "native #2: not open yet") {
			t.Fatalf("source error = %q, want native #2: not open yet", srcState.Cause.Error.Message)
		}
		if got := rhRefState(mid); got != RefStateLive {
			t.Fatalf("facade state = %v, want live", got)
		}

		// Page through the facade fails immediately with the provider's not_ready failure.
		_, err = mid.Queries("people")["byName"].Page(jsonObject("name", "grace"), 1, background, contracts.QueryPageOptions{})
		if err == nil || !strings.Contains(err.Error(), "native #2: not open yet") {
			t.Fatalf("Page err = %v, want native #2: not open yet", err)
		}

		// Re-read triggered by changing args fails the reader with the provider's error (not treated as a loading gap).
		_, err = reader.Call("show", "grace", background)
		must(t, err)
		deliveredOn(h)
		lsSettled(h)
		_, err = reader.Member("total").Value()
		if err == nil || !strings.Contains(err.Error(), "native #2: not open yet") {
			t.Fatalf("reader total err = %v, want native #2: not open yet", err)
		}
	})
}
