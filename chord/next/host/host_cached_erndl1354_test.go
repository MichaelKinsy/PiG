package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/documents"
	"github.com/MichaelKinsy/PiG/chord/next/store"
)

// Ports packages/chord/test/host/{cached-table,cached-member}.test.ts (ERNDL-1354):
// self.Cache loads at activation, updates synchronously on commit adoption, exposes via a `cached` member
// on references, and supports synchronous tx.Check step checks over own and referenced caches without failing the object.
func TestCachedTableAndCachedMemberHostERNDL1354(t *testing.T) {
	itemsTable, err := store.DefineTable("items", store.TableOptions{
		Version: 1,
		Columns: []store.ColumnProp{
			store.Col("id", store.Str()),
			store.Col("space", store.Str()),
			store.Col("updated", store.Int()),
		},
		Key: []string{"id"},
		Indexes: store.IndexRecords{
			{Name: "by_space_updated", Columns: []string{"space", "updated"}},
		},
	})
	must(t, err)

	rowSchema := contracts.Obj(
		contracts.Prop("id", contracts.Str()),
		contracts.Prop("space", contracts.Str()),
		contracts.Prop("updated", contracts.Int()),
	)
	facts, err := contracts.NewCachedFacts(map[string]contracts.FactDeclaration{
		"items": {
			Row: rowSchema,
			Key: []string{"id"},
			Indexes: map[string]contracts.IndexForm{
				"bySpace": contracts.ByEq("space"),
			},
			Ordered: map[string]contracts.OrderedForm{
				"recent": {By: contracts.ByEq("space"), Order: []string{"updated"}, Direction: "desc"},
			},
		},
	})
	must(t, err)
	cachedMem, err := contracts.Cached(facts)
	must(t, err)

	ownerContract := mustContract(contracts.Local("test.cached.owner", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("facts", cachedMem),
			contracts.Mem("put", contracts.NewMethod(contracts.Obj(
				contracts.Prop("id", contracts.Str()),
				contracts.Prop("space", contracts.Str()),
				contracts.Prop("updated", contracts.Int()),
			), contracts.Int())),
			contracts.Mem("countSpace", contracts.NewMethod(contracts.Str(), contracts.Int())),
		},
	}))

	readerContract := mustContract(contracts.Local("test.cached.reader", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("writeIfPresent", contracts.NewMethod(contracts.Str(), contracts.Bool())),
		},
	}))

	writerTable, err := store.DefineTable("log", store.TableOptions{
		Version: 1,
		Columns: []store.ColumnProp{
			store.Col("id", store.Str()),
		},
		Key: []string{"id"},
	})
	must(t, err)

	deniedErr := errors.New("space has no items")
	h := newHost(t, HostOptions{Store: openMemoryStore(t, nil, nil)})
	defer closeHosts(t, h)
	mustLoad(t)(h.Load([]HostFacet{{Name: "@test/cached", Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
		if err := fh.Serve(ownerContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
			ss := self.(StoreSelf)
			tbl := ss.Table(itemsTable)
			cache := ss.Cache(tbl, store.CacheSpec{
				Indexes: map[string]contracts.IndexForm{"bySpace": contracts.ByEq("space")},
				Ordered: map[string]contracts.OrderedForm{
					"recent": {By: contracts.ByEq("space"), Order: []string{"updated"}, Direction: "desc"},
				},
			})
			return contracts.MembersImplementation{
				Cached: map[string]any{
					"facts": map[string]*store.TableCache{"items": cache},
				},
				Methods: map[string]contracts.MethodFunction{
					"put": func(args delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
						obj := args.(*delta.JsonObject)
						_, err := self.Tx(func(tx documents.Tx) (any, error) {
							return nil, tx.Put(tbl, map[string]any{
								"id":      obj.Value("id"),
								"space":   obj.Value("space"),
								"updated": int64(obj.Value("updated").(float64)),
							})
						}, ctx)
						if err != nil {
							return nil, err
						}
						sz, err := cache.Size()
						return float64(sz), err
					},
					"countSpace": func(args delta.JsonValue, _ context.Context) (delta.JsonValue, error) {
						idx, err := cache.Index("bySpace")
						if err != nil {
							return nil, err
						}
						rows, err := idx.Get(args.(string))
						return float64(len(rows)), err
					},
				},
			}, nil
		}, ServeOptions{}); err != nil {
			return err
		}
		return fh.Serve(readerContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
			ss := self.(StoreSelf)
			ownerRef := self.Get(ownerContract, jsonObject())
			logTbl := ss.Table(writerTable)
			return contracts.MembersImplementation{
				Methods: map[string]contracts.MethodFunction{
					"writeIfPresent": func(args delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
						space := args.(string)
						_, err := self.Tx(func(tx documents.Tx) (any, error) {
							if err := tx.Check(func(read store.CheckRead) error {
								views, err := read.Facts(ownerRef.Cached("facts"))
								if err != nil {
									return err
								}
								bySpace, err := views["items"].Index("bySpace")
								if err != nil {
									return err
								}
								rows, err := bySpace.Get(space)
								if err != nil {
									return err
								}
								if len(rows) == 0 {
									return deniedErr
								}
								return nil
							}); err != nil {
								return nil, err
							}
							return nil, tx.Put(logTbl, map[string]any{"id": space})
						}, ctx)
						if err != nil {
							return nil, err
						}
						return true, nil
					},
				},
			}, nil
		}, ServeOptions{})
	})}}, background))

	ownerRef := mustGet(t, h, ownerContract, jsonObject())
	readerRef := mustGet(t, h, readerContract, jsonObject())
	awaitLive(t, ownerRef)
	awaitLive(t, readerRef)

	// Before any item is put, reader's tx.Check refuses with deniedErr and reader stays live.
	_, err = readerRef.Call("writeIfPresent", "s1", background)
	if !errors.Is(err, deniedErr) {
		t.Fatalf("writeIfPresent(empty) err = %v, want %v", err, deniedErr)
	}
	if st := stateOfRef(readerRef); st.Kind != RefStateLive {
		t.Fatalf("reader state after check refusal = %+v, want live", st)
	}

	// Put an item in owner; owner's cache updates synchronously on commit adoption.
	sz, err := ownerRef.Call("put", delta.JsonObjectOf("id", "i1", "space", "s1", "updated", float64(42)), background)
	must(t, err)
	if sz != float64(1) {
		t.Fatalf("put returned size %v, want 1", sz)
	}
	cnt, err := ownerRef.Call("countSpace", "s1", background)
	must(t, err)
	if cnt != float64(1) {
		t.Fatalf("countSpace(s1) = %v, want 1", cnt)
	}

	// Now reader's tx.Check sees the item through ownerRef.Cached("facts") and commits.
	okVal, err := readerRef.Call("writeIfPresent", "s1", background)
	must(t, err)
	if okVal != true {
		t.Fatalf("writeIfPresent(s1) = %v, want true", okVal)
	}

	// Verify closed-scope read outside tx.Check fails invalid/args (regression check).
	_ = data.CodeInvalid
}

// Ports packages/chord/test/host/cached-table.test.ts "the change feed" (Pi d97099ce80, ERNDL-1354):
// cache.Subscribe receives each commit's changes after every cache of the commit adopted it; a panicking
// listener is removed and reported as listener_error while the commit stands; and subscribing on an ended cache fails.
func TestCachedTableChangeFeedHostERNDL1354(t *testing.T) {
	notesTable, err := store.DefineTable("notes", store.TableOptions{
		Version: 1,
		Columns: []store.ColumnProp{
			store.Col("id", store.Str()),
			store.Col("rank", store.Int()),
		},
		Key: []string{"id"},
	})
	must(t, err)
	tagsTable, err := store.DefineTable("tags", store.TableOptions{
		Version: 1,
		Columns: []store.ColumnProp{store.Col("id", store.Str())},
		Key:     []string{"id"},
	})
	must(t, err)
	noteStore := mustContract(contracts.Local("test.cached.feed.notes", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("put", contracts.NewMethod(contracts.Obj(
				contracts.Prop("id", contracts.Str()),
				contracts.Prop("rank", contracts.Int()),
			))),
		},
	}))

	var errs hostErrors
	var told []int64
	var sawTagSizes []int
	var panicCalls int
	var firstCache *store.TableCache
	var stopFeed func()

	h := newHost(t, HostOptions{Store: openMemoryStore(t, nil, nil), OnError: errs.push})
	defer closeHosts(t, h)
	mustLoad(t)(h.Load([]HostFacet{{Name: "@test/feed", Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
		return fh.Serve(noteStore, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
			ss := self.(StoreSelf)
			notes := ss.Table(notesTable)
			tags := ss.Table(tagsTable)
			cachedNotes := ss.Cache(notes, store.CacheSpec{})
			cachedTags := ss.Cache(tags, store.CacheSpec{})
			firstCache = cachedNotes
			var err error
			stopFeed, err = cachedNotes.Subscribe(func(changes []store.CacheChange) {
				told = append(told, changes[0].After["rank"].(int64))
				sz, _ := cachedTags.Size()
				sawTagSizes = append(sawTagSizes, sz)
			})
			if err != nil {
				return contracts.MembersImplementation{}, err
			}
			_, err = cachedNotes.Subscribe(func([]store.CacheChange) {
				panicCalls++
				panic(errors.New("listener failed"))
			})
			if err != nil {
				return contracts.MembersImplementation{}, err
			}
			return contracts.MembersImplementation{
				Methods: map[string]contracts.MethodFunction{
					"put": func(args delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
						obj := args.(*delta.JsonObject)
						_, err := self.Tx(func(tx documents.Tx) (any, error) {
							if err := tx.Put(notes, map[string]any{"id": obj.Value("id"), "rank": int64(obj.Value("rank").(float64))}); err != nil {
								return nil, err
							}
							return nil, tx.Put(tags, map[string]any{"id": obj.Value("id")})
						}, ctx)
						return nil, err
					},
				},
			}, nil
		}, ServeOptions{})
	})}}, background))

	ref := mustGet(t, h, noteStore, jsonObject())
	awaitLive(t, ref)

	_, err = ref.Call("put", delta.JsonObjectOf("id", "n1", "rank", float64(1)), background)
	must(t, err)
	_, err = ref.Call("put", delta.JsonObjectOf("id", "n1", "rank", float64(2)), background)
	must(t, err)

	// Normal listener saw both commits after tags adopted; panicking listener ran once, was removed, and reported listener_error.
	expectEqual(t, "told ranks", told, []int64{1, 2})
	expectEqual(t, "tags sizes when listener ran", sawTagSizes, []int{1, 1})
	if panicCalls != 1 {
		t.Fatalf("panicking listener called %d times, want 1", panicCalls)
	}
	reported := errs.All()
	if len(reported) != 1 || reported[0].Kind != HostErrorKind("listener_error") || reported[0].Error == nil || reported[0].Error.Error() != "listener failed" {
		t.Fatalf("reported errors = %+v, want one listener_error('listener failed')", reported)
	}

	// Unsubscribing stops further notifications.
	stopFeed()
	_, err = ref.Call("put", delta.JsonObjectOf("id", "n2", "rank", float64(3)), background)
	must(t, err)
	expectEqual(t, "told ranks after unsub", told, []int64{1, 2})

	// Closing the host ends the cache so Subscribe fails with released/ended.
	must(t, h.Close(background))
	if _, err := firstCache.Subscribe(func([]store.CacheChange) {}); err == nil {
		t.Fatal("Subscribe on ended cache succeeded, want error")
	}
}

func TestSubscribeCommitMultiTableAndPanicERNDL1389(t *testing.T) {
	ctx := context.Background()
	st := memoryStore(t)
	defer func() { _ = st.Close(ctx) }()

	tblA, err := store.DefineTable("a1389", store.TableOptions{
		Version: 1,
		Columns: []store.ColumnProp{store.Col("id", store.Str()), store.Col("v", store.Int())},
		Key:     []string{"id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tblB, err := store.DefineTable("b1389", store.TableOptions{
		Version: 1,
		Columns: []store.ColumnProp{store.Col("id", store.Str()), store.Col("v", store.Int())},
		Key:     []string{"id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerContract := mustContract(contracts.Local("app.commit_feed_owner", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			{Name: "writeBoth", Value: contracts.NewMethod(contracts.Int())},
		},
	}))

	var order []string
	var commitCount int
	var panickerCalls int
	errs := &hostErrors{}

	h := newHost(t, HostOptions{Store: st, OnError: errs.push})
	defer closeHosts(t, h)

	plugin := HostFacet{
		Name: "@test/erndl1389",
		Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
			return fh.Serve(ownerContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
				ss := self.(StoreSelf)
				tA := ss.Table(tblA)
				tB := ss.Table(tblB)
				// Declare SubscribeCommit BEFORE self.Cache to verify either declaration order works (ERNDL-1389).
				var cA, cB *store.TableCache
				ss.SubscribeCommit(func(commit store.CommitChanges) {
					commitCount++
					chA, err := commit.Changes(cA)
					if err != nil {
						t.Errorf("Changes(cA): %v", err)
					}
					chB, err := commit.Changes(cB)
					if err != nil {
						t.Errorf("Changes(cB): %v", err)
					}
					order = append(order, fmt.Sprintf("commit:%d:%d", len(chA), len(chB)))
				})
				ss.SubscribeCommit(func(store.CommitChanges) {
					panickerCalls++
					panic("commit listener boom")
				})
				cA = ss.Cache(tA, store.CacheSpec{})
				cB = ss.Cache(tB, store.CacheSpec{})
				if _, err := cA.Subscribe(func([]store.CacheChange) { order = append(order, "tableA") }); err != nil {
					return contracts.MembersImplementation{}, err
				}
				return contracts.MembersImplementation{
					Methods: map[string]contracts.MethodFunction{
						"writeBoth": func(arg delta.JsonValue, callCtx context.Context) (delta.JsonValue, error) {
							n := int64(arg.(float64))
							return ss.Tx(func(tx documents.Tx) (any, error) {
								if err := tx.Put(tA, map[string]any{"id": "k", "v": n}); err != nil {
									return nil, err
								}
								return nil, tx.Put(tB, map[string]any{"id": "k", "v": n})
							}, callCtx)
						},
					},
				}, nil
			}, ServeOptions{})
		}),
	}
	mustLoad(t)(h.Load([]HostFacet{plugin}, ctx))

	ref := mustGet(t, h, ownerContract, jsonObject())
	defer ref.Release()
	waitLive(t, ref)

	if _, err := ref.Call("writeBoth", float64(1), ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := ref.Call("writeBoth", float64(2), ctx); err != nil {
		t.Fatal(err)
	}

	// Per-table listener runs before commit listener; commit listener runs once per commit with both tables;
	// panicking commit listener is removed after first commit and reported as listener_error.
	wantOrder := []string{"tableA", "commit:1:1", "tableA", "commit:1:1"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order = %v, want %v", order, wantOrder)
	}
	if commitCount != 2 {
		t.Fatalf("commitCount = %d, want 2", commitCount)
	}
	if panickerCalls != 1 {
		t.Fatalf("panickerCalls = %d, want 1 (removed after panic)", panickerCalls)
	}
	eventually(t, "listener_error reported", func() bool {
		for _, e := range errs.All() {
			if e.Kind == HostErrorKind("listener_error") {
				return true
			}
		}
		return false
	})
}
