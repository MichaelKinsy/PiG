package host

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MichaelKinsy/PiG/chord"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/documents"
	"github.com/MichaelKinsy/PiG/chord/next/link"
	"github.com/MichaelKinsy/PiG/chord/next/state"
	"github.com/MichaelKinsy/PiG/chord/next/store"
)

func TestFollowedMembersERNDL1242(t *testing.T) {
	noteRow := contracts.Obj(
		contracts.Prop("id", contracts.Int()),
		contracts.Prop("text", contracts.Str()),
	)
	noteTable := mustTableDef("notes", store.TableOptions{
		Version: 1,
		Columns: []store.ColumnProp{
			store.Col("id", store.Int()),
			store.Col("text", store.Str()),
		},
		Key: []string{"id"},
	})
	storeContract := mustContract(contracts.Local("erndl1242.store", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("notes", contracts.Queries(noteRow, []contracts.Property{contracts.Prop("all", contracts.Obj())})),
			contracts.Mem("put", contracts.NewMethod(noteRow)),
		},
	}))
	boardLocal := mustContract(contracts.Local("erndl1242.board", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			contracts.Mem("title", contracts.Str()),
			contracts.Mem("list", contracts.ListOf(noteRow)),
			contracts.Mem("count", contracts.WhileFollowed(contracts.Int())),
			contracts.Mem("more", contracts.NewMethod()),
		},
	}))
	boardRemote := mustContract(contracts.Remote("erndl1242.remote-board", contracts.RemoteDeclaration{
		Version:     1,
		Params:      contracts.Params{},
		HostAddress: func(*delta.JsonObject) (contracts.Address, error) { return Server.Address(nil), nil },
		State: []contracts.RemoteStateEntry{
			contracts.StateEntry("title", contracts.Str()),
			contracts.StateEntry("list", contracts.ListOf(noteRow)),
		},
		Methods: []contracts.RemoteMethodEntry{
			contracts.Meth("more", contracts.NewMethod()),
		},
	}))

	serveStore := func(h FacetHost) error {
		return h.Serve(storeContract, func(_ *delta.JsonObject, plain Self) (contracts.MembersImplementation, error) {
			self := plain.(StoreSelf)
			tbl := self.Table(noteTable)
			queries := self.Queries(tbl, QueriesOptions{
				Map: func(row store.Row, _ PartnerRow) (delta.JsonValue, error) {
					return jsonObject("id", row["id"], "text", row["text"]), nil
				},
				Reads: []string{"id", "text"},
			}, map[string]QueryBuilder{
				"all": {
					Build: func(delta.JsonValue) *store.Query {
						return store.NewQuery(noteTable).OrderBy(func(r, _ store.ColumnRefs) *store.ColumnRef { return r["id"] }, "desc")
					},
				},
			})
			return contracts.MembersImplementation{
				Queries: map[string]map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue]{"notes": queries},
				Methods: map[string]contracts.MethodFunction{
					"put": func(args delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
						row := args.(*delta.JsonObject)
						_, err := self.Tx(func(tx documents.Tx) (any, error) {
							return nil, tx.Put(tbl, store.Row{
								"id":   row.Value("id"),
								"text": row.Value("text"),
							})
						}, ctx)
						return nil, err
					},
				},
			}, nil
		}, ServeOptions{})
	}

	t.Run("list and whileFollowed members stay paused with 0 reads until followed, then pause and reset when unfollowed", func(t *testing.T) {
		st := memoryStore(t)
		errs := &hostErrors{}
		h := newHost(t, HostOptions{Store: st, OnError: errs.push})
		plugin := HostFacet{
			Name: "@test/erndl1242",
			Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
				if err := serveStore(fh); err != nil {
					return err
				}
				return fh.Serve(boardLocal, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					all := self.Get(storeContract, jsonObject()).Queries("notes")["all"]
					lh := self.List("notes", []ListSource{{Query: all, Args: jsonObject()}}, ListOptions{First: 2})
					cnt := self.Count(all, jsonObject())
					return contracts.MembersImplementation{
						State: map[string]chord.Watchable[delta.JsonValue]{
							"title": Expose(state.NewConstant("Board")),
							"list":  lh.Value(),
							"count": cnt,
						},
						Methods: map[string]contracts.MethodFunction{
							"more": func(_ delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
								return nil, lh.More(ctx)
							},
						},
					}, nil
				}, ServeOptions{})
			}),
		}
		mustLoad(t)(h.Load([]HostFacet{plugin}, background))
		defer closeHosts(t, h)

		s := mustGet(t, h, storeContract, jsonObject())
		for i := 1; i <= 4; i++ {
			mustCall(t, s, "put", jsonObject("id", float64(i), "text", "n"))
		}
		board := mustGet(t, h, boardLocal, jsonObject())
		defer board.Release()

		// Plain member is readable immediately; followed members have 0 reads and return not_ready.
		if title, err := board.Member("title").Value(); err != nil || title != "Board" {
			t.Fatalf("title = %v, %v", title, err)
		}
		if reads := len(st.Reads.On("erndl1242.store:notes")); reads != 0 {
			t.Fatalf("reads before follow = %d, want 0", reads)
		}
		if _, err := board.Member("list").Value(); err == nil || !strings.Contains(err.Error(), "only while something follows it") {
			t.Fatalf("unfollowed list.Value err = %v, want not_ready", err)
		}
		if _, err := board.Member("count").Value(); err == nil || !strings.Contains(err.Error(), "only while something follows it") {
			t.Fatalf("unfollowed count.Value err = %v, want not_ready", err)
		}

		// Follow list: opens page 1 (2 rows), more loads page 2 (4 rows).
		wList, err := board.Member("list").Watch(background)
		must(t, err)
		rows, moreAfter := mustListValue(t, board)
		if len(rows) != 2 || !moreAfter {
			t.Fatalf("first page = %d rows, moreAfter=%v; want 2, true", len(rows), moreAfter)
		}
		mustCall(t, board, "more", nil)
		rows, moreAfter = mustListValue(t, board)
		if len(rows) != 4 || moreAfter {
			t.Fatalf("after more = %d rows, moreAfter=%v; want 4, false", len(rows), moreAfter)
		}

		// Follow count: returns 4.
		wCount, err := board.Member("count").Watch(background)
		must(t, err)
		if cnt, err := board.Member("count").Value(); err != nil || cnt != float64(4) {
			t.Fatalf("count = %v, %v; want 4", cnt, err)
		}

		// Stop both watches: reads leave the store index, and list resets to page 1 on next follow.
		_, err = wList.Stop()
		must(t, err)
		_, err = wCount.Stop()
		must(t, err)
		until(t, "reads leave index after unfollow", func() bool {
			flushed(h)
			return len(st.Reads.On("erndl1242.store:notes")) == 0
		})
		wList2, err := board.Member("list").Watch(background)
		must(t, err)
		defer func() { _, _ = wList2.Stop() }()
		rows, moreAfter = mustListValue(t, board)
		if len(rows) != 2 || !moreAfter {
			t.Fatalf("re-followed page = %d rows, moreAfter=%v; want fresh first page (2, true)", len(rows), moreAfter)
		}
	})

	t.Run("list rule refuses plain state member reading a list or a reference followed member", func(t *testing.T) {
		badContract := mustContract(contracts.Local("erndl1242.bad", contracts.LocalDeclaration{
			Version: 1,
			Params:  contracts.Params{},
			Members: []contracts.LocalEntry{
				contracts.Mem("plain", contracts.Obj(contracts.Prop("rows", contracts.Arr(noteRow)), contracts.Prop("moreAfter", contracts.Bool()))),
			},
		}))
		st := memoryStore(t)
		errs := &hostErrors{}
		h := newHost(t, HostOptions{Store: st, OnError: errs.push})
		plugin := HostFacet{
			Name: "@test/bad-list-rule",
			Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
				if err := serveStore(fh); err != nil {
					return err
				}
				return fh.Serve(badContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					all := self.Get(storeContract, jsonObject()).Queries("notes")["all"]
					lh := self.List("notes", []ListSource{{Query: all, Args: jsonObject()}}, ListOptions{First: 2})
					return contracts.MembersImplementation{
						State: map[string]chord.Watchable[delta.JsonValue]{"plain": lh.Value()},
					}, nil
				}, ServeOptions{})
			}),
		}
		mustLoad(t)(h.Load([]HostFacet{plugin}, background))
		defer closeHosts(t, h)
		_, err := h.Get(background, badContract, jsonObject(), GetOptions{})
		if err == nil || !strings.Contains(err.Error(), "a plain member may not read a list or a followed member") {
			t.Fatalf("Get(badContract) = %v, want list-rule error", err)
		}
	})

	t.Run("remote followed member crosses link only while followed and survives unfollow/refollow", func(t *testing.T) {
		st := memoryStore(t)
		serverErrs, clientErrs := &hostErrors{}, &hostErrors{}
		serverAddr := Server.Address(nil)
		server := newHost(t, HostOptions{Store: st, Address: &serverAddr, Principal: serverPrincipal(), OnError: serverErrs.push})
		client := newHost(t, HostOptions{Principal: ownerPrincipal(), OnError: clientErrs.push})
		var factories atomic.Int64
		plugin := HostFacet{
			Name: "@test/remote-followed",
			Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
				if err := serveStore(fh); err != nil {
					return err
				}
				return fh.Serve(boardRemote, func(_ *delta.JsonObject, _ data.Principal, self Self) (contracts.MembersImplementation, error) {
					factories.Add(1)
					all := self.Get(storeContract, jsonObject()).Queries("notes")["all"]
					lh := self.List("notes", []ListSource{{Query: all, Args: jsonObject()}}, ListOptions{First: 2})
					return contracts.MembersImplementation{
						State: map[string]chord.Watchable[delta.JsonValue]{
							"title": Expose(state.NewConstant("Remote")),
							"list":  lh.Value(),
						},
						Methods: map[string]contracts.MethodFunction{
							"more": func(_ delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
								return nil, lh.More(ctx)
							},
						},
					}, nil
				}, ServeOptions{})
			}),
		}
		mustLoad(t)(server.Load([]HostFacet{plugin}, background))
		mustLoad(t)(client.Load(nil, background))
		defer closeHosts(t, client, server)

		s := mustGet(t, server, storeContract, jsonObject())
		for i := 1; i <= 3; i++ {
			mustCall(t, s, "put", jsonObject("id", float64(i), "text", "r"))
		}
		up, down := link.MemoryLinkPair()
		must(t, server.Accept(up, LinkOptions{Principal: ownerPrincipal(), Codec: testCodec()}, background))
		must(t, client.Connect(down, LinkOptions{Principal: serverPrincipal(), Codec: testCodec()}, background))

		ref := mustGet(t, client, boardRemote, jsonObject())
		defer ref.Release()
		transported(up, down)
		if title, err := ref.Member("title").Value(); err != nil || title != "Remote" {
			t.Fatalf("remote title = %v, %v", title, err)
		}
		// Nobody follows list yet: 0 store reads on server.
		if reads := len(st.Reads.On("erndl1242.store:notes")); reads != 0 {
			t.Fatalf("server reads before remote follow = %d, want 0", reads)
		}

		w1, err := ref.Member("list").Watch(background)
		must(t, err)
		rows, moreAfter := mustListValue(t, ref)
		if len(rows) != 2 || !moreAfter {
			t.Fatalf("remote first page = %d, %v; want 2, true", len(rows), moreAfter)
		}
		_, err = w1.Stop()
		must(t, err)
		until(t, "server reads drop to 0 after remote unfollow", func() bool {
			transported(up, down)
			flushed(server)
			return len(st.Reads.On("erndl1242.store:notes")) == 0
		})
		// Re-follow over same hold works cleanly.
		w2, err := ref.Member("list").Watch(background)
		must(t, err)
		defer func() { _, _ = w2.Stop() }()
		rows, moreAfter = mustListValue(t, ref)
		if len(rows) != 2 || !moreAfter {
			t.Fatalf("remote re-follow page = %d, %v; want 2, true", len(rows), moreAfter)
		}
		if serverErrs.Len() != 0 || clientErrs.Len() != 0 {
			t.Fatalf("errors server=%v client=%v", serverErrs.All(), clientErrs.All())
		}
	})
}
