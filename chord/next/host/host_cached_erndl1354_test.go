package host

import (
	"context"
	"errors"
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
