package host

import (
	"context"
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/chord"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

// TestWholeListERNDL1411 verifies self.List without options (ERNDL-1411):
// reads every row on the first load with moreAfter=false, clears kept end on declaration,
// and refuses invalid options naming both forms.
func TestWholeListERNDL1411(t *testing.T) {
	t.Run("pagesOf allows omitted options and refuses invalid First naming both forms", func(t *testing.T) {
		pages, err := pagesOf("app.v", nil)
		if err != nil || !pages.Whole {
			t.Fatalf("pagesOf(nil) = (%+v, %v), want Whole=true", pages, err)
		}
		pages, err = pagesOf("app.v", []ListOptions{{First: 5}})
		if err != nil || pages.Whole || pages.First != 5 {
			t.Fatalf("pagesOf(5) = (%+v, %v), want First=5", pages, err)
		}
		_, err = pagesOf("app.v", []ListOptions{{First: 0}})
		want := "app.v: self.list: { first: n } is a positive integer; omit the options for a whole list"
		if err == nil || err.Error() != want {
			t.Fatalf("pagesOf(0) err = %v, want %q", err, want)
		}
	})

	t.Run("named-query whole list reads all rows with moreAfter=false and forgets kept end on reload", func(t *testing.T) {
		w := lsHosted(t, 2, 5, nil, nil)
		defer w.close()
		// Initial paged view (First: 2) shows 2 rows with moreAfter=true.
		ids, moreAfter := w.state()
		if len(ids) != 2 || !moreAfter {
			t.Fatalf("paged state = (%v, %v), want 2 rows + moreAfter=true", ids, moreAfter)
		}
		// Load one more page so ListMemory holds a bookmark.
		w.more()
		ids, moreAfter = w.state()
		if len(ids) != 4 || !moreAfter {
			t.Fatalf("after more = (%v, %v), want 4 rows + moreAfter=true", ids, moreAfter)
		}

		// Reload the screen to a whole list (self.List without options): must load all 5 rows with moreAfter=false
		// and clear the kept paged end.
		wholeScreen := HostFacet{
			Name: "@test/screen",
			Facet: DefineFacet(func(h FacetHost, _ FacetSelf) error {
				return h.Serve(lsScreenContract, func(_ *delta.JsonObject, self Self) (contracts.MembersImplementation, error) {
					source := ListSource{Query: self.Get(lsStoreContract, jsonObject()).Queries("rows")["ofGroup"], Args: jsonObject("group", "a")}
					handle := self.List("rows", []ListSource{source})
					return contracts.MembersImplementation{
						State: map[string]chord.Watchable[delta.JsonValue]{"list": handle.Value()},
						Methods: map[string]contracts.MethodFunction{
							"more": func(_ delta.JsonValue, ctx context.Context) (delta.JsonValue, error) { return nil, handle.More(ctx) },
							"show": func(_ delta.JsonValue, _ context.Context) (delta.JsonValue, error) { return nil, nil },
						},
					}, nil
				}, ServeOptions{})
			}),
		}
		w.plugins["screen"] = wholeScreen
		if _, err := w.host.Reload([]HostFacet{w.plugins["store"], wholeScreen}, context.Background(), ReloadOptions{}); err != nil {
			t.Fatalf("reload to whole: %v", err)
		}
		lsSettled(w.host)
		ids, moreAfter = w.state()
		if !slices.Equal(ids, []int{5, 4, 3, 2, 1}) || moreAfter {
			t.Fatalf("whole state = (%v, %v), want ([5 4 3 2 1], false)", ids, moreAfter)
		}

		// Reload back to paged (First: 2): because whole list cleared the kept end, it opens a fresh first page (2 rows).
		pagedScreen := lsScreenPlugin(2, &lsProbe{})
		w.plugins["screen"] = pagedScreen
		if _, err := w.host.Reload([]HostFacet{w.plugins["store"], pagedScreen}, context.Background(), ReloadOptions{}); err != nil {
			t.Fatalf("reload to paged: %v", err)
		}
		lsSettled(w.host)
		ids, moreAfter = w.state()
		if len(ids) != 2 || !moreAfter {
			t.Fatalf("reloaded paged state = (%v, %v), want 2 rows + moreAfter=true", ids, moreAfter)
		}
	})

	t.Run("orderedWindow pageRows returns total for whole list", func(t *testing.T) {
		if got := pageRows(WindowPages{Whole: true}, 1, 42); got != 42 {
			t.Fatalf("pageRows(Whole, 1, 42) = %d, want 42", got)
		}
		if got := pageRows(WindowPages{First: 3}, 2, 42); got != 6 {
			t.Fatalf("pageRows(First=3, 2, 42) = %d, want 6", got)
		}
	})
}
