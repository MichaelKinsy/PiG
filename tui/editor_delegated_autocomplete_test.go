package tui

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
)

// Issue #588: a delegated editor (native-SDK CustomEditor subclass) runs input
// through Editor.AsBase, which schedules FlushAutocomplete on the owner loop
// after AsBase returns. FlushAutocomplete must flush the delegated base
// editor's autocomplete request instead of dropping it under forwards(), and
// publishAutocomplete must notify the delegated remote to re-render when the
// menu opens or updates asynchronously.
func TestDelegatedEditorFlushAutocompleteAndRefreshesRemote(t *testing.T) {
	t.Run("local command provider opens menu on slash and notifies delegated remote", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, flush := completionUpstreamEditor(t)
			e.SetAutocomplete(NewSlashOnlyProvider([]SlashCommand{
				{Name: "hotkeys", Description: "Show keyboard shortcuts"},
				{Name: "model", Description: "Select model"},
			}))
			remote := &recordingRemote{}
			e.SetDelegatedRemote(remote)

			changesBefore := remote.changes
			e.AsBase(func() { e.HandleInput("/") })
			// FlushAutocomplete runs on the owner loop after AsBase returned (inBase=false).
			flush()

			var open bool
			var baseRows []string
			e.AsBase(func() {
				open = e.AutocompleteOpen()
				baseRows = e.Render(60)
			})
			if !open {
				t.Fatal("delegated editor autocomplete menu did not open after FlushAutocomplete")
			}
			if !strings.Contains(strings.Join(baseRows, "\n"), "hotkeys") {
				t.Fatalf("delegated base render missing command menu: %q", baseRows)
			}
			if remote.changes <= changesBefore {
				t.Fatalf("delegated remote was not notified to re-render when menu opened (changes=%d, before=%d)", remote.changes, changesBefore)
			}

			// Tab completes /h -> /hotkeys through AsBase.
			e.AsBase(func() { e.HandleInput("h") })
			flush()
			e.AsBase(func() { e.HandleInput("\t") })
			if got := e.Text(); got != "/hotkeys " {
				t.Fatalf("text after /h + Tab = %q, want %q", got, "/hotkeys ")
			}
		})
	})

	t.Run("wrapped async provider opens menu and refreshes delegated remote on publish and accept", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, flush := completionUpstreamEditor(t)
			release := make(chan struct{})
			provider := &AsyncAutocompleteProvider{
				GetSuggestions: func(_ context.Context, lines []string, _, _ int, _ bool) (*AutocompleteSuggestions, error) {
					<-release
					return &AutocompleteSuggestions{
						Prefix: lines[0],
						Items:  []AutocompleteItem{{Value: "hotkeys", Label: "hotkeys"}},
					}, nil
				},
				ApplyCompletion: func(_ context.Context, _ []string, _, _ int, item AutocompleteItem, _ string) ([]string, int, int, error) {
					return []string{"/" + item.Value + " "}, 0, len(item.Value) + 2, nil
				},
			}
			e.SetAsyncAutocomplete(provider, t.Context(), func(fn func()) { go fn() }, func(work AutocompleteWork) {
				go func() {
					apply, err := work(t.Context())
					if err == nil && apply != nil {
						e.scheduleAsyncApply(apply)
					}
				}()
			}, func(err error) { t.Errorf("autocomplete error: %v", err) })

			remote := &recordingRemote{}
			e.SetDelegatedRemote(remote)

			e.AsBase(func() { e.HandleInput("/") })
			// Flush starts the async provider request after AsBase returned.
			flush()
			changesBefore := remote.changes
			close(release)
			synctest.Wait()
			flush()

			var open bool
			e.AsBase(func() { open = e.AutocompleteOpen() })
			if !open {
				t.Fatal("delegated editor async autocomplete menu did not open")
			}
			if remote.changes <= changesBefore {
				t.Fatalf("delegated remote not refreshed after async publishAutocomplete (changes=%d, before=%d)", remote.changes, changesBefore)
			}

			// Accepting via async provider applies completion and refreshes remote.
			changesBefore = remote.changes
			var accepted bool
			e.AsBase(func() {
				e.AcceptAutocomplete(func(submit bool) { accepted = submit })
			})
			synctest.Wait()
			flush()
			if !accepted || e.Text() != "/hotkeys " {
				t.Fatalf("async accept: submitted=%v text=%q, want true / %q", accepted, e.Text(), "/hotkeys ")
			}
			if remote.changes <= changesBefore {
				t.Fatalf("delegated remote not refreshed after async AcceptAutocomplete (changes=%d, before=%d)", remote.changes, changesBefore)
			}
		})
	})

	t.Run("non-delegated remote editor still drops host autocomplete flushes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, flush := completionUpstreamEditor(t)
			called := false
			e.SetAutocomplete(&completionUpstreamProvider{query: func(string, bool) *AutocompleteSuggestions {
				called = true
				return completionUpstreamItems("/", "/model")
			}})
			e.HandleInput("/")
			e.SetRemote(&recordingRemote{})
			flush()
			if called {
				t.Fatal("non-delegated remote editor ran a host autocomplete flush")
			}
		})
	})
}
