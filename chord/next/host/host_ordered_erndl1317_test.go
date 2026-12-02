package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/chord"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/state"
)

// Ports ERNDL-1317 tests (sorted-splices, list-ops, ordered-source, ordered-window, ordered-member, ordered-list,
// staging/member checks, and end-to-end host lists over ordered sources).

func ordRowSchema() contracts.Schema {
	return contracts.Obj(
		contracts.Prop("id", contracts.Str()),
		contracts.Prop("name", contracts.Str()),
		contracts.Prop("hidden", contracts.Bool()),
	)
}

func ordMember(t *testing.T) *contracts.OrderedMember {
	t.Helper()
	m, err := contracts.Ordered(ordRowSchema(), contracts.OrderedOptions{
		Key:   []string{"id"},
		Order: []string{"hidden", "name"},
	})
	if err != nil {
		t.Fatalf("Ordered: %v", err)
	}
	return m
}

func ordRow(id string, hidden ...bool) *delta.JsonObject {
	h := false
	if len(hidden) > 0 {
		h = hidden[0]
	}
	return delta.JsonObjectOf("id", id, "name", id, "hidden", h)
}

func ordRowsOf(ids string) []delta.JsonValue {
	out := make([]delta.JsonValue, 0, len(ids))
	for _, r := range ids {
		out = append(out, ordRow(string(r)))
	}
	return out
}

func ordIDs(rows []delta.JsonValue) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.(*delta.JsonObject).Value("id").(string)
	}
	return out
}

func ordSorted(m *contracts.OrderedMember, rows []delta.JsonValue) []delta.JsonValue {
	out := append([]delta.JsonValue(nil), rows...)
	slices.SortFunc(out, m.Compare)
	return out
}

func TestSortedSplicesERNDL1317(t *testing.T) {
	rowsMember := ordMember(t)

	splicesOf := func(t *testing.T, before, after []delta.JsonValue) ([]delta.Op, []delta.JsonValue) {
		t.Helper()
		next := ordSorted(rowsMember, after)
		ops := SortedSplices(before, next, rowsMember)
		applied, err := delta.ApplyImmutable(append([]any(nil), before...), ops)
		if err != nil {
			t.Fatalf("ApplyImmutable: %v", err)
		}
		if !data.SameJson(applied, next, "") {
			t.Fatalf("applied != next: got=%#v want=%#v ops=%#v", applied, next, ops)
		}
		reached, shift := 0, 0
		for _, op := range ops {
			if delta.Verb(op) != "p" || len(delta.PathOf(op)) != 0 {
				t.Fatalf("expected top-level splice, got %#v", op)
			}
			at := op[2].(int)
			removed := op[3].(int)
			inserted := op[4].([]any)
			if at-shift < reached {
				t.Fatalf("non-ascending splice: at=%d shift=%d reached=%d", at, shift, reached)
			}
			reached = at - shift + removed
			shift += len(inserted) - removed
		}
		return ops, next
	}

	t.Run("inserts, removes, moves, in-place edits, preserves equal object identity", func(t *testing.T) {
		before := ordRowsOf("bdf")
		ops, _ := splicesOf(t, before, ordRowsOf("abdf"))
		if len(ops) != 1 || ops[0][2] != 0 || ops[0][3] != 0 {
			t.Fatalf("insert front ops = %#v", ops)
		}
		ops, _ = splicesOf(t, before, ordRowsOf("bf"))
		if len(ops) != 1 || ops[0][2] != 1 || ops[0][3] != 1 {
			t.Fatalf("remove mid ops = %#v", ops)
		}
		ops, _ = splicesOf(t, before, ordRowsOf("abcdf"))
		if len(ops) != 2 {
			t.Fatalf("two separated inserts ops = %#v", ops)
		}
		beforeABC := ordRowsOf("abc")
		freshABC := ordRowsOf("abc")
		ops, next := splicesOf(t, beforeABC, freshABC)
		if len(ops) != 0 {
			t.Fatalf("equal rows should emit 0 ops, got %#v", ops)
		}
		for i := range beforeABC {
			if next[i].(*delta.JsonObject) != beforeABC[i].(*delta.JsonObject) {
				t.Fatalf("index %d did not preserve before pointer", i)
			}
		}
		hiddenA := ordRow("a", true)
		ops, _ = splicesOf(t, ordRowsOf("abc"), []delta.JsonValue{hiddenA, ordRow("b"), ordRow("c")})
		if len(ops) != 2 {
			t.Fatalf("move hidden ops = %#v", ops)
		}
	})

	t.Run("follows a random sequence of changes exactly", func(t *testing.T) {
		var seed uint64 = 7
		nextRand := func() float64 {
			seed = (seed*1103515245 + 12345) % 2147483648
			return float64(seed) / 2147483648.0
		}
		current := ordRowsOf("acegikmoqsuwy")
		for round := range 100 {
			var next []delta.JsonValue
			for _, each := range current {
				if nextRand() > 0.2 {
					if nextRand() < 0.1 {
						o := each.(*delta.JsonObject)
						next = append(next, delta.JsonObjectOf(
							"id", o.Value("id"),
							"name", fmt.Sprintf("%s%d", o.Value("name").(string), round),
							"hidden", o.Value("hidden"),
						))
					} else {
						next = append(next, each)
					}
				}
			}
			for range 3 {
				id := fmt.Sprintf("%c%d", byte(97+int(nextRand()*26)), round)
				next = append(next, ordRow(id))
			}
			_, current = splicesOf(t, current, next)
		}
	})
}

func TestAscendingSplicesERNDL1317(t *testing.T) {
	t.Run("coalesces touching splices, drops no-ops, rejects non-ascending or nested", func(t *testing.T) {
		rows := ordRowsOf("abxyef")
		ops := []delta.Op{
			{"p", delta.Path{}, 2, 1, []any{ordRow("x")}},
			{"p", delta.Path{}, 3, 1, []any{ordRow("y")}},
			{"p", delta.Path{}, 4, 0, []any{}},
		}
		splices, ok := AscendingSplices(ops, rows)
		if !ok {
			t.Fatalf("expected ok=true")
		}
		if len(splices) != 1 || splices[0].At != 2 || splices[0].Removed != 2 || len(splices[0].Inserted) != 2 {
			t.Fatalf("splices = %+v", splices)
		}
		if _, ok := AscendingSplices([]delta.Op{{"s", delta.Path{0, "name"}, "z"}}, rows); ok {
			t.Fatalf("expected ok=false for set op")
		}
		if _, ok := AscendingSplices([]delta.Op{
			{"p", delta.Path{}, 3, 1, []any{}},
			{"p", delta.Path{}, 0, 1, []any{}},
		}, rows); ok {
			t.Fatalf("expected ok=false for descending splices")
		}
	})
}

func TestOrderedWindowERNDL1317(t *testing.T) {
	rowsMember := ordMember(t)
	loop := NewLoop()
	batch := state.NewBatch(func(err state.BatchError) { t.Errorf("batch err: %v", err.Error) }, nil)
	batch.UseMicrotasks(loop.Queue)

	var currentRows []delta.JsonValue
	var obs FollowObserver[any]
	source := newOrderedSource(func(o FollowObserver[any], _ context.Context) (*FollowAttachment[[]delta.JsonValue], error) {
		obs = o
		return &FollowAttachment[[]delta.JsonValue]{Value: currentRows, Detach: func() {}}, nil
	}, orderedOwner{
		label:  "app.src",
		ctx:    context.Background(),
		loop:   loop,
		batch:  batch,
		report: func(error) {},
	}, nil)

	type record struct {
		rows      []string
		moreAfter bool
		kind      orderedChangeKind
		ops       []delta.Op
	}
	var events []record
	owner := &testOrderedWindowOwner{
		onShown: func(w *orderedWindow, ch orderedChange) {
			events = append(events, record{
				rows:      ordIDs(w.rows),
				moreAfter: w.moreAfter,
				kind:      ch.kind,
				ops:       ch.ops,
			})
		},
	}

	currentRows = ordRowsOf("abcdefg")
	read := OrderedRead{Provider: "app.src", Member: "rows", Order: rowsMember.Data}
	win := newOrderedWindow(source, read, WindowPages{First: 3}, orderedFrom{kind: orderedFromFirst}, 0, owner, context.Background())
	loop.Run(func() {
		_ = batch.Within(func() error { win.open(); return nil }, context.Background())
	})
	loop.Wait()
	loop.Run(func() {})

	if len(events) != 1 || !slices.Equal(events[0].rows, []string{"a", "b", "c"}) || !events[0].moreAfter {
		t.Fatalf("initial window = %+v", events)
	}

	// Change outside window: no shown event
	before := currentRows
	after := ordSorted(rowsMember, append(ordRowsOf("abcde"), delta.JsonObjectOf("id", "f", "name", "f2", "hidden", false), ordRow("g"), ordRow("h")))
	ops := SortedSplices(before, after, rowsMember)
	currentRows = after
	obs.Advance(chord.WatchCall[any]{Kind: chord.WatchCallValue, Value: after, Ops: ops}, context.Background())
	loop.Wait()
	loop.Run(func() {})
	if len(events) != 1 {
		t.Fatalf("change outside window emitted event: %+v", events)
	}

	// Change inside window (edit "b" -> name "ba"): emits ops
	before = currentRows
	editedB := delta.JsonObjectOf("id", "b", "name", "ba", "hidden", false)
	after2 := make([]delta.JsonValue, len(before))
	copy(after2, before)
	after2[1] = editedB
	ops2 := SortedSplices(before, after2, rowsMember)
	currentRows = after2
	obs.Advance(chord.WatchCall[any]{Kind: chord.WatchCallValue, Value: after2, Ops: ops2}, context.Background())
	loop.Wait()
	loop.Run(func() {})
	if len(events) != 2 || events[1].kind != orderedChangeOps {
		t.Fatalf("in-place edit event = %+v", events)
	}
	prevVal := delta.JsonObjectOf("rows", append([]any(nil), before[:3]...), "moreAfter", true)
	applied, err := delta.ApplyImmutable(prevVal, events[1].ops)
	if err != nil {
		t.Fatalf("ApplyImmutable on window ops: %v", err)
	}
	gotRows := applied.(*delta.JsonObject).Value("rows").([]any)
	if gotRows[1].(*delta.JsonObject).Value("name") != "ba" {
		t.Fatalf("applied row 1 name = %v, want ba", gotRows[1])
	}

	// Extend with ask() (more)
	loop.Run(func() {
		_ = batch.Within(func() error { win.ask(); return nil }, context.Background())
	})
	if len(events) != 3 || !slices.Equal(events[2].rows, []string{"a", "b", "c", "d", "e", "f"}) || !events[2].moreAfter {
		t.Fatalf("after more = %+v", events)
	}

	// Extend to exhaust all rows -> moreAfter=false, end=nil
	loop.Run(func() {
		_ = batch.Within(func() error { win.ask(); return nil }, context.Background())
	})
	if len(events) != 4 || len(events[3].rows) != 8 || events[3].moreAfter || win.end != nil {
		t.Fatalf("after second more = %+v (end=%v)", events, win.end)
	}

	loop.Run(func() { win.close() })
	loop.Wait()
	loop.Run(func() {})
}

type testOrderedWindowOwner struct {
	onShown   func(w *orderedWindow, ch orderedChange)
	onFailed  func(w *orderedWindow, err error)
	onRetired func(w *orderedWindow)
}

func (o *testOrderedWindowOwner) shown(w *orderedWindow, ch orderedChange) {
	if o.onShown != nil {
		o.onShown(w, ch)
	}
}
func (o *testOrderedWindowOwner) failed(w *orderedWindow, f windowFailure) {
	if o.onFailed != nil {
		o.onFailed(w, f.err)
	}
}
func (o *testOrderedWindowOwner) restarted(*orderedWindow) {}
func (o *testOrderedWindowOwner) retired(w *orderedWindow) {
	if o.onRetired != nil {
		o.onRetired(w)
	}
}

func TestOrderedListEndToEndERNDL1317(t *testing.T) {
	rowsMember := ordMember(t)
	SourceContract := mustContract(contracts.Local("app.source", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{{Name: "rows", Value: rowsMember}},
	}))
	ScreenContract := mustContract(contracts.Local("app.screen", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			{Name: "items", Value: contracts.ListOf(ordRowSchema())},
			{Name: "more", Value: contracts.NewMethod()},
		},
	}))

	var mu sync.Mutex
	currentRows := ordRowsOf("abcdefg")
	var currentObs FollowObserver[any]
	var attachCount atomic.Int32
	var detachCount atomic.Int32
	errs := &hostErrors{}

	h := newHost(t, HostOptions{OnError: errs.push})
	defer closeHosts(t, h)

	plugin := HostFacet{
		Name: "@test/erndl1317",
		Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
			if err := fh.Serve(SourceContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
				orderedSrc := self.Ordered(func(o FollowObserver[any], _ context.Context) (*FollowAttachment[[]delta.JsonValue], error) {
					attachCount.Add(1)
					mu.Lock()
					currentObs = o
					rows := append([]delta.JsonValue(nil), currentRows...)
					mu.Unlock()
					return &FollowAttachment[[]delta.JsonValue]{
						Value:  rows,
						Detach: func() { detachCount.Add(1) },
					}, nil
				})
				return contracts.MembersImplementation{
					Ordered: map[string]any{"rows": orderedSrc},
				}, nil
			}, ServeOptions{}); err != nil {
				return err
			}
			return fh.Serve(ScreenContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
				src := self.Get(SourceContract, jsonObject())
				list := self.ListOrdered("items", src.Ordered("rows"), ListOptions{First: 3})
				return contracts.MembersImplementation{
					State: map[string]chord.Watchable[delta.JsonValue]{"items": list.Value()},
					Methods: map[string]contracts.MethodFunction{
						"more": func(_ delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
							return nil, list.More(ctx)
						},
					},
				}, nil
			}, ServeOptions{})
		}),
	}
	mustLoad(t)(h.Load([]HostFacet{plugin}, background))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ref := mustGet(t, h, ScreenContract, jsonObject())
	defer ref.Release()

	// Demand-driven: before anyone watches `items`, ordered source must not attach.
	waitLive(t, ref)
	if got := attachCount.Load(); got != 0 {
		t.Fatalf("attachCount before watch = %d, want 0", got)
	}

	watch, err := ref.Member("items").Watch(ctx)
	if err != nil {
		t.Fatalf("Watch items: %v", err)
	}
	eventsCh := make(chan chord.WatchCall[delta.JsonValue], 32)
	watch.Start(func(_ context.Context, call chord.WatchCall[delta.JsonValue]) error {
		eventsCh <- call
		return nil
	})
	firstObj := watch.Value().(*delta.JsonObject)
	if got := ordIDs(firstObj.Value("rows").([]any)); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("first rows = %v, want [a b c]", got)
	}
	if firstObj.Value("moreAfter") != true {
		t.Fatalf("first moreAfter = %v, want true", firstObj.Value("moreAfter"))
	}
	if got := attachCount.Load(); got != 1 {
		t.Fatalf("attachCount after watch = %d, want 1", got)
	}

	// Call `more` -> loads next 3 rows (a..f), moreAfter=true
	if _, err := ref.Call("more", nil, ctx); err != nil {
		t.Fatalf("Call more #1: %v", err)
	}
	afterMore := ordNextValue(t, eventsCh, ctx).(*delta.JsonObject)
	if got := ordIDs(afterMore.Value("rows").([]any)); !slices.Equal(got, []string{"a", "b", "c", "d", "e", "f"}) {
		t.Fatalf("after more #1 rows = %v, want [a b c d e f]", got)
	}
	if afterMore.Value("moreAfter") != true {
		t.Fatalf("after more #1 moreAfter = %v, want true", afterMore.Value("moreAfter"))
	}

	// Live update from runtime: insert "aa" at index 1
	mu.Lock()
	before := currentRows
	nextRows := ordSorted(rowsMember, append(append([]delta.JsonValue(nil), before...), ordRow("aa")))
	ops := SortedSplices(before, nextRows, rowsMember)
	currentRows = nextRows
	obs := currentObs
	mu.Unlock()
	obs.Advance(chord.WatchCall[any]{Kind: chord.WatchCallValue, Value: nextRows, Ops: ops}, ctx)
	afterInsert := ordNextValue(t, eventsCh, ctx).(*delta.JsonObject)
	if got := ordIDs(afterInsert.Value("rows").([]any)); !slices.Equal(got, []string{"a", "aa", "b", "c", "d", "e", "f"}) {
		t.Fatalf("after insert rows = %v, want [a aa b c d e f]", got)
	}

	// Call `more` again -> reaches end (g), moreAfter=false
	if _, err := ref.Call("more", nil, ctx); err != nil {
		t.Fatalf("Call more #2: %v", err)
	}
	afterMore2 := ordNextValue(t, eventsCh, ctx).(*delta.JsonObject)
	if got := ordIDs(afterMore2.Value("rows").([]any)); !slices.Equal(got, []string{"a", "aa", "b", "c", "d", "e", "f", "g"}) {
		t.Fatalf("after more #2 rows = %v", got)
	}
	if afterMore2.Value("moreAfter") != false {
		t.Fatalf("after more #2 moreAfter = %v, want false", afterMore2.Value("moreAfter"))
	}

	// Runtime failure call reports follow_failed once and fails list; next value heals it
	obs.Advance(chord.WatchCall[any]{Kind: chord.WatchCallFailed, Error: errors.New("boom")}, ctx)
	ev := ordNextEvent(t, eventsCh, ctx)
	if ev.Kind != chord.WatchCallFailed {
		t.Fatalf("expected WatchCallFailed, got %+v", ev)
	}
	reported := errs.All()
	if len(reported) != 1 || reported[0].Kind != ErrFollowFailed {
		t.Fatalf("hostErrors = %+v, want 1 follow_failed", reported)
	}
	obs.Advance(chord.WatchCall[any]{Kind: chord.WatchCallValue, Value: nextRows, Ops: []delta.Op{{"r", nextRows}}}, ctx)
	healed := ordNextValue(t, eventsCh, ctx).(*delta.JsonObject)
	if len(healed.Value("rows").([]any)) != 8 {
		t.Fatalf("healed rows len = %d, want 8", len(healed.Value("rows").([]any)))
	}

	// Stop watch -> detaches ordered source (ERNDL-1242)
	_, _ = watch.Stop()
	until(t, "ordered source detaches after watch stop", func() bool {
		flushed(h)
		return detachCount.Load() == 1
	})
}

func TestOrderedRefusalsERNDL1317(t *testing.T) {
	rowsMember := ordMember(t)
	SourceContract := mustContract(contracts.Local("app.source", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{{Name: "rows", Value: rowsMember}},
	}))
	FacadeContract := mustContract(contracts.Local("app.facade", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{{Name: "rows", Value: rowsMember}},
	}))
	OwnListContract := mustContract(contracts.Local("app.ownlist", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			{Name: "rows", Value: rowsMember},
			{Name: "items", Value: contracts.ListOf(ordRowSchema())},
		},
	}))
	PlainScreenContract := mustContract(contracts.Local("app.plainscreen", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			{Name: "items", Value: contracts.Obj(contracts.Prop("rows", contracts.Arr(ordRowSchema())), contracts.Prop("moreAfter", contracts.Bool()))},
		},
	}))

	t.Run("refuses re-exposing a reference's ordered member (facade, D232 6a)", func(t *testing.T) {
		h := newHost(t, HostOptions{})
		defer closeHosts(t, h)
		plugin := HostFacet{
			Name: "@test/facade",
			Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
				_ = fh.Serve(SourceContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					return contracts.MembersImplementation{
						Ordered: map[string]any{"rows": self.Ordered(func(FollowObserver[any], context.Context) (*FollowAttachment[[]delta.JsonValue], error) {
							return &FollowAttachment[[]delta.JsonValue]{Value: []delta.JsonValue{}, Detach: func() {}}, nil
						})},
					}, nil
				}, ServeOptions{})
				return fh.Serve(FacadeContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					src := self.Get(SourceContract, jsonObject())
					return contracts.MembersImplementation{
						Ordered: map[string]any{"rows": src.Ordered("rows")},
					}, nil
				}, ServeOptions{})
			}),
		}
		mustLoad(t)(h.Load([]HostFacet{plugin}, background))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ref, err := h.Get(ctx, FacadeContract, jsonObject(), GetOptions{})
		if ref != nil {
			defer ref.Release()
		}
		if err == nil || !strings.Contains(err.Error(), "not a reference's ordered member") {
			t.Fatalf("facade error = %v, want substring %q", err, "not a reference's ordered member")
		}
	})

	t.Run("refuses self.ListOrdered over this object's own self.Ordered source (D232 6c)", func(t *testing.T) {
		h := newHost(t, HostOptions{})
		defer closeHosts(t, h)
		plugin := HostFacet{
			Name: "@test/ownlist",
			Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
				return fh.Serve(OwnListContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					own := self.Ordered(func(FollowObserver[any], context.Context) (*FollowAttachment[[]delta.JsonValue], error) {
						return &FollowAttachment[[]delta.JsonValue]{Value: []delta.JsonValue{}, Detach: func() {}}, nil
					})
					list := self.ListOrdered("items", own, ListOptions{First: 2})
					return contracts.MembersImplementation{
						Ordered: map[string]any{"rows": own},
						State:   map[string]chord.Watchable[delta.JsonValue]{"items": list.Value()},
					}, nil
				}, ServeOptions{})
			}),
		}
		mustLoad(t)(h.Load([]HostFacet{plugin}, background))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ref, err := h.Get(ctx, OwnListContract, jsonObject(), GetOptions{})
		if ref != nil {
			defer ref.Release()
		}
		if err == nil || !strings.Contains(err.Error(), "not this object's own self.ordered source") {
			t.Fatalf("own ordered list error = %v, want substring %q", err, "not this object's own self.ordered source")
		}
	})

	t.Run("refuses a plain state member reading an ordered list (list rule)", func(t *testing.T) {
		h := newHost(t, HostOptions{})
		defer closeHosts(t, h)
		plugin := HostFacet{
			Name: "@test/plainscreen",
			Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
				_ = fh.Serve(SourceContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					return contracts.MembersImplementation{
						Ordered: map[string]any{"rows": self.Ordered(func(FollowObserver[any], context.Context) (*FollowAttachment[[]delta.JsonValue], error) {
							return &FollowAttachment[[]delta.JsonValue]{Value: []delta.JsonValue{}, Detach: func() {}}, nil
						})},
					}, nil
				}, ServeOptions{})
				return fh.Serve(PlainScreenContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					src := self.Get(SourceContract, jsonObject())
					list := self.ListOrdered("items", src.Ordered("rows"), ListOptions{First: 2})
					return contracts.MembersImplementation{
						State: map[string]chord.Watchable[delta.JsonValue]{"items": list.Value()},
					}, nil
				}, ServeOptions{})
			}),
		}
		mustLoad(t)(h.Load([]HostFacet{plugin}, background))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ref, err := h.Get(ctx, PlainScreenContract, jsonObject(), GetOptions{})
		if ref != nil {
			defer ref.Release()
		}
		if err == nil || !strings.Contains(err.Error(), "a plain member may not read a list or a followed member") {
			t.Fatalf("plain member error = %v, want substring %q", err, "a plain member may not read a list or a followed member")
		}
	})
}

func ordNextEvent(t *testing.T, ch <-chan chord.WatchCall[delta.JsonValue], ctx context.Context) chord.WatchCall[delta.JsonValue] {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-ctx.Done():
		t.Fatalf("ordNextEvent timed out: %v", ctx.Err())
		return chord.WatchCall[delta.JsonValue]{}
	}
}

func ordNextValue(t *testing.T, ch <-chan chord.WatchCall[delta.JsonValue], ctx context.Context) delta.JsonValue {
	t.Helper()
	ev := ordNextEvent(t, ch, ctx)
	if ev.Kind == chord.WatchCallValue {
		return ev.Value
	}
	t.Fatalf("expected WatchCallValue, got %+v", ev)
	return nil
}

func TestOrderedSourceProjectionAndFailureERNDL1381(t *testing.T) {
	rowsMember := ordMember(t)
	SourceContract := mustContract(contracts.Local("app.proj_source", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{{Name: "rows", Value: rowsMember}},
	}))
	ScreenContract := mustContract(contracts.Local("app.proj_screen", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			{Name: "items", Value: contracts.ListOf(ordRowSchema())},
			{Name: "more", Value: contracts.NewMethod()},
		},
	}))

	var projections atomic.Int32
	var failID atomic.Value
	failID.Store("")
	var currentObs FollowObserver[any]
	var mu sync.Mutex
	ownerValues := []delta.JsonValue{"a", "b", "c", "d", "e", "f", "g"}
	errs := &hostErrors{}

	h := newHost(t, HostOptions{OnError: errs.push})
	defer closeHosts(t, h)

	plugin := HostFacet{
		Name: "@test/proj-ordered",
		Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
			if err := fh.Serve(SourceContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
				src := self.Ordered(func(obs FollowObserver[any], _ context.Context) (*FollowAttachment[[]delta.JsonValue], error) {
					mu.Lock()
					currentObs = obs
					snap := append([]delta.JsonValue(nil), ownerValues...)
					mu.Unlock()
					return &FollowAttachment[[]delta.JsonValue]{Value: snap, Detach: func() {}}, nil
				}, OrderedSourceOptions{
					Project: func(v any) delta.JsonValue {
						id := v.(string)
						projections.Add(1)
						if failID.Load().(string) == id {
							panic("boom on " + id)
						}
						return ordRow(id)
					},
				})
				return contracts.MembersImplementation{Ordered: map[string]any{"rows": src}}, nil
			}, ServeOptions{}); err != nil {
				return err
			}
			return fh.Serve(ScreenContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
				src := self.Get(SourceContract, jsonObject())
				list := self.ListOrdered("items", src.Ordered("rows"), ListOptions{First: 2})
				return contracts.MembersImplementation{
					State: map[string]chord.Watchable[delta.JsonValue]{"items": list.Value()},
					Methods: map[string]contracts.MethodFunction{
						"more": func(_ delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
							return nil, list.More(ctx)
						},
					},
				}, nil
			}, ServeOptions{})
		}),
	}
	mustLoad(t)(h.Load([]HostFacet{plugin}, background))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ref := mustGet(t, h, ScreenContract, jsonObject())
	defer ref.Release()
	waitLive(t, ref)

	watch, err := ref.Member("items").Watch(ctx)
	if err != nil {
		t.Fatalf("Watch items: %v", err)
	}
	defer func() { _, _ = watch.Stop() }()
	watch.Start(func(context.Context, chord.WatchCall[delta.JsonValue]) error { return nil })

	// First page of 2 out of 7 values: only 2 projected.
	firstObj := watch.Value().(*delta.JsonObject)
	if got := ordIDs(firstObj.Value("rows").([]any)); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("initial rows = %v, want [a b]", got)
	}
	if got := projections.Load(); got != 2 {
		t.Fatalf("initial projections = %d, want 2 (lazy projection)", got)
	}

	// Splice in place past the window end ("z" at index 7): 0 additional projections.
	beforeProj := projections.Load()
	mu.Lock()
	ownerValues = append(ownerValues, "z")
	obs := currentObs
	mu.Unlock()
	obs.Advance(chord.WatchCall[any]{
		Kind:  chord.WatchCallValue,
		Value: ownerValues,
		Ops:   []delta.Op{{"p", delta.Path{}, 7, 0, []any{"z"}}},
	}, ctx)
	if got := projections.Load(); got != beforeProj {
		t.Fatalf("projections after tail insert = %d, want %d", got, beforeProj)
	}

	// Throwing projection on "c" during more() fails the list with query_failed and keeps last rows; next value heals.
	failID.Store("c")
	if _, err := ref.Call("more", nil, ctx); err == nil {
		t.Fatal("expected more() to fail when project panics on 'c'")
	}
	eventually(t, "query_failed reported", func() bool {
		for _, e := range errs.All() {
			if e.Kind == ErrQueryFailed {
				return true
			}
		}
		return false
	})

	// Heal: clear failure and advance; pending more() heals to 4 rows.
	failID.Store("")
	obs.Advance(chord.WatchCall[any]{
		Kind:  chord.WatchCallValue,
		Value: ownerValues,
		Ops:   []delta.Op{{"r", ownerValues}},
	}, ctx)
	eventually(t, "healed to 4 rows", func() bool {
		val, ok := watch.Value().(*delta.JsonObject)
		if !ok {
			return false
		}
		return len(val.Value("rows").([]any)) == 4
	})
}

func TestOrderedOverChangingInputERNDL1399(t *testing.T) {
	rowsMember := ordMember(t)
	SourceContract := mustContract(contracts.Local("app.over_source", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			{Name: "rows", Value: rowsMember},
			{Name: "setFilter", Value: contracts.NewMethod(contracts.Str())},
		},
	}))
	ScreenContract := mustContract(contracts.Local("app.over_screen", contracts.LocalDeclaration{
		Version: 1,
		Params:  contracts.Params{},
		Members: []contracts.LocalEntry{
			{Name: "items", Value: contracts.ListOf(ordRowSchema())},
			{Name: "more", Value: contracts.NewMethod()},
		},
	}))

	var detached atomic.Int32
	var attached []string
	var mu sync.Mutex
	datasets := map[string][]delta.JsonValue{
		"alpha": {"a1", "a2", "a3", "a4"},
		"beta":  {"b1", "b2", "b3", "b4"},
	}

	h := newHost(t, HostOptions{})
	defer closeHosts(t, h)

	plugin := HostFacet{
		Name: "@test/erndl1399",
		Facet: DefineFacet(func(fh FacetHost, _ FacetSelf) error {
			if err := fh.Serve(SourceContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
				filter := self.Writable("alpha")
				src := self.OrderedOver(filter, func(input any, _ FollowObserver[any], _ context.Context) (*FollowAttachment[[]delta.JsonValue], error) {
					key := input.(string)
					mu.Lock()
					attached = append(attached, key)
					snap := append([]delta.JsonValue(nil), datasets[key]...)
					mu.Unlock()
					return &FollowAttachment[[]delta.JsonValue]{
						Value:  snap,
						Detach: func() { detached.Add(1) },
					}, nil
				}, OrderedSourceOptions{
					Project: func(v any) delta.JsonValue { return ordRow(v.(string)) },
				})
				return contracts.MembersImplementation{
					Ordered: map[string]any{"rows": src},
					Methods: map[string]contracts.MethodFunction{
						"setFilter": func(arg delta.JsonValue, _ context.Context) (delta.JsonValue, error) {
							return nil, filter.Set(arg.(string))
						},
					},
				}, nil
			}, ServeOptions{}); err != nil {
				return err
			}
			return fh.Serve(ScreenContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
				src := self.Get(SourceContract, jsonObject())
				list := self.ListOrdered("items", src.Ordered("rows"), ListOptions{First: 2})
				return contracts.MembersImplementation{
					State: map[string]chord.Watchable[delta.JsonValue]{"items": list.Value()},
					Methods: map[string]contracts.MethodFunction{
						"more": func(_ delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
							return nil, list.More(ctx)
						},
					},
				}, nil
			}, ServeOptions{})
		}),
	}
	mustLoad(t)(h.Load([]HostFacet{plugin}, background))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srcRef := mustGet(t, h, SourceContract, jsonObject())
	defer srcRef.Release()
	screenRef := mustGet(t, h, ScreenContract, jsonObject())
	defer screenRef.Release()
	waitLive(t, screenRef)

	watch, err := screenRef.Member("items").Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = watch.Stop() }()
	watch.Start(func(context.Context, chord.WatchCall[delta.JsonValue]) error { return nil })

	// First page of "alpha": [a1, a2], then more -> [a1, a2, a3, a4].
	if got := ordIDs(watch.Value().(*delta.JsonObject).Value("rows").([]any)); !slices.Equal(got, []string{"a1", "a2"}) {
		t.Fatalf("alpha first page = %v, want [a1 a2]", got)
	}
	if _, err := screenRef.Call("more", nil, ctx); err != nil {
		t.Fatal(err)
	}
	if got := ordIDs(watch.Value().(*delta.JsonObject).Value("rows").([]any)); !slices.Equal(got, []string{"a1", "a2", "a3", "a4"}) {
		t.Fatalf("alpha after more = %v, want [a1 a2 a3 a4]", got)
	}

	// Switch writable to "beta": previous attachment detaches, window restarts at first page [b1, b2] (not 4 rows).
	if _, err := srcRef.Call("setFilter", "beta", ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "beta first page", func() bool {
		val, ok := watch.Value().(*delta.JsonObject)
		if !ok {
			return false
		}
		return slices.Equal(ordIDs(val.Value("rows").([]any)), []string{"b1", "b2"})
	})
	if detached.Load() < 1 {
		t.Fatalf("expected alpha attachment to detach, detached=%d", detached.Load())
	}
}
