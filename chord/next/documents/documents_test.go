package documents

import (
	"testing"

	"github.com/MichaelKinsy/PiG/chord"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/internal/nexttest"
)

// Ports packages/chord/test/documents/documents.test.ts
// pi: packages/chord/src/documents/documents.ts
//
// Pi serves a `local("app.owner")` through a createHost host and reads the handles from `self.state`; the Go harness
// object is that object (label "app.owner(1)"), `reference.release()` is object.End().

func documentsDefinitions(t *testing.T) (list, drafts *DocumentDefinition) {
	t.Helper()
	list, err := DefineDocument("list", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("items", contracts.Arr(contracts.Str()))),
		Version: 1,
		Initial: func() *JsonObject { return obj("items", []any{}) },
	})
	if err != nil {
		t.Fatal(err)
	}
	drafts, err = DefineDocument("drafts", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("body", contracts.Str())),
		Version: 1,
		Initial: func() *JsonObject { return obj("body", "") },
		Keyed:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return list, drafts
}

func documentsSetBody(body string) func(*delta.Object) (any, error) {
	return func(draft *delta.Object) (any, error) { return nil, draft.Set("body", body) }
}

func TestSingletonDocumentsReadInitialUntilWrittenAndAgainAfterARetireWhoseFrameReplacesTheRoot(t *testing.T) {
	listDefinition, draftsDefinition := documentsDefinitions(t)
	var list *Singleton
	o, _ := activated(t, objectOptions{}, func(a *attempt) {
		list = a.Singleton(listDefinition)
		a.Keyed(draftsDefinition)
	})
	initial, err := slotValue(o, list)
	if err != nil {
		t.Fatal(err)
	}
	nexttest.RequireJSONEqual(t, initial, obj("items", []any{}))
	watch, err := list.Watch(background)
	if err != nil {
		t.Fatal(err)
	}
	frames := nexttest.FramesOf(watch)
	if _, err := list.Change(background, slotPush("a")); err != nil {
		t.Fatal(err)
	}
	value, err := slotValue(o, list)
	if err != nil {
		t.Fatal(err)
	}
	nexttest.RequireJSONEqual(t, value, obj("items", []any{"a"}))
	if err := list.Retire(background); err != nil {
		t.Fatal(err)
	}
	again, err := slotValue(o, list)
	if err != nil {
		t.Fatal(err)
	}
	if again != initial {
		t.Fatal("list.value after the retire is not the initial() value itself (toBe)")
	}
	if err := list.Retire(background); err != nil {
		t.Fatal(err)
	}
	o.delivered()
	want := []any{
		[]any{obj("items", []any{"a"}), []any{[]any{"p", []any{"items"}, 0, 0, []any{"a"}}}},
		[]any{initial, []any{[]any{"r", initial}}},
	}
	nexttest.RequireJSONEqual(t, slotFramesJSON(frames.Items()), want)
}

func TestSingletonDocumentsThrowNotReadyWhenReadInTheFactory(t *testing.T) {
	listDefinition, _ := documentsDefinitions(t)
	o := newObject(t, objectOptions{})
	a := o.newAttempt()
	list := a.Singleton(listDefinition)
	_, err := slotValue(o, list)
	chordErr, ok := data.IsChordError(err)
	if !ok || chordErr.Code != data.CodeNotReady || chordErr.Message != "list: read before activation" {
		t.Fatalf("list.Value() in the factory = %v, want not_ready \"list: read before activation\"", err)
	}
}

func TestKeyedDocumentsAreAbsentUntilWrittenGetKeysAndRetireByKey(t *testing.T) {
	_, draftsDefinition := documentsDefinitions(t)
	var drafts *Keyed
	activated(t, objectOptions{}, func(a *attempt) { drafts = a.Keyed(draftsDefinition) })
	got, err := drafts.Get(background, "a")
	if err != nil || got != nil {
		t.Fatalf("Get(a) before a write = %v, %v, want absent", got, err)
	}
	for _, write := range []struct{ key, body string }{{"a", "x"}, {"b", "y"}} {
		if _, err := drafts.Change(background, write.key, documentsSetBody(write.body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := drafts.Change(background, "c", func(*delta.Object) (any, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	got, err = drafts.Get(background, "a")
	if err != nil {
		t.Fatal(err)
	}
	nexttest.RequireJSONEqual(t, got, obj("body", "x"))
	nexttest.RequireJSONEqual(t, slotKeysOf(t, drafts), []any{"a", "b"})
	if err := drafts.Retire(background, "a"); err != nil {
		t.Fatal(err)
	}
	if err := drafts.Retire(background, "missing"); err != nil {
		t.Fatal(err)
	}
	got, err = drafts.Get(background, "a")
	if err != nil || got != nil {
		t.Fatalf("Get(a) after the retire = %v, %v, want absent", got, err)
	}
	nexttest.RequireJSONEqual(t, slotKeysOf(t, drafts), []any{"b"})
}

func TestWhenTheOwnerEndsDocumentsAreDroppedEveryUseThrowsReleasedAndWatchesEnd(t *testing.T) {
	listDefinition, draftsDefinition := documentsDefinitions(t)
	var list *Singleton
	var drafts *Keyed
	o, _ := activated(t, objectOptions{}, func(a *attempt) {
		list = a.Singleton(listDefinition)
		drafts = a.Keyed(draftsDefinition)
	})
	watch, err := list.Watch(background)
	if err != nil {
		t.Fatal(err)
	}
	o.End()
	if end := slotClosed(t, watch); end.Kind != chord.WatchEnded {
		t.Fatalf("watch end = %+v, want ended", end)
	}
	released := obj("code", "released", "reason", "ended", "message", "app.owner(1): ended")
	_, err = slotValue(o, list)
	if err == nil || err.Error() != "app.owner(1): ended" {
		t.Fatalf("list.Value() = %v, want app.owner(1): ended", err)
	}
	_, err = drafts.Get(background, "a")
	nexttest.RequireJSONEqual(t, rejection(t, err), released)
	iterator := drafts.Keys(background)
	_, _, err = iterator.Next(background)
	nexttest.RequireJSONEqual(t, rejection(t, err), released)
	_, err = list.Change(background, func(*delta.Object) (any, error) { return nil, nil })
	nexttest.RequireJSONEqual(t, rejection(t, err), released)
}

func TestDocumentsCheckChecksADeclarationAsDeclareWouldChangingNothing(t *testing.T) {
	listDefinition, draftsDefinition := documentsDefinitions(t)
	keyedList, err := DefineDocument("list", DocumentOptions{
		Schema:  contracts.Obj(contracts.Prop("items", contracts.Arr(contracts.Str()))),
		Version: 1,
		Initial: func() *JsonObject { return obj("items", []any{}) },
		Keyed:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	o, _ := activated(t, objectOptions{}, func(a *attempt) { a.Singleton(listDefinition) })
	var same, other, clash error
	o.Do(func() {
		same = o.documents.Check(listDefinition)
		other = o.documents.Check(draftsDefinition)
		clash = o.documents.Check(keyedList)
	})
	if same != nil || other != nil {
		t.Fatalf("a matching or an undeclared definition: %v, %v", same, other)
	}
	if clash == nil || clash.Error() != "list: declared keyed, its documents are not" {
		t.Fatalf("a keyed declaration of a singleton slot = %v", clash)
	}
}

// Go-only, Pi's `documents.hydrate` after the object ended while its attempt waited for the host data gate: every declared name
// misses its slot, `slots.get(name)!` is undefined and `.hydrate` throws a TypeError, which Pi's `#activate` catches and hands to `#broken`, whose
// result for an ended object is the abandonment. Go returns `released` (the attempt's `broken` makes the same abandonment of it) instead of dereferencing the
// missing slot, and releases the pins the attempt took, which nothing else will; an attempt that declared nothing hydrates.
func TestHydrateOfDocumentsThatEndedWhileTheAttemptWaitedFailsReleasedAndReleasesItsPins(t *testing.T) {
	_, draftsDefinition := documentsDefinitions(t)
	o := newObject(t, objectOptions{})
	a := o.newAttempt()
	drafts := a.Keyed(draftsDefinition)
	pinned, err := drafts.At("a")
	if err != nil {
		t.Fatalf("at: %v", err)
	}
	if pins := pinned.Pins(); pins != 1 {
		t.Fatalf("pins before = %d, want 1", pins)
	}
	o.End()
	released := obj("code", "released", "reason", "ended", "message", "app.owner(1): ended")
	err = a.Activate()
	nexttest.RequireJSONEqual(t, rejection(t, err), released)
	if pins := pinned.Pins(); pins != 0 {
		t.Fatalf("pins after = %d, want 0: the failed hydration released them", pins)
	}
	// Nothing declared: nothing misses its slot (Pi's loop over `declared` does not run).
	if err := o.newAttempt().Activate(); err != nil {
		t.Fatalf("hydrate of nothing on ended documents = %v, want nil", err)
	}
}
