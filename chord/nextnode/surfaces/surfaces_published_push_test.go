package surfaces

import (
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins"
)

// Ports ERNDL-1294 published.ts: unchanged script & stylesheet skips making a new set, and a changed script reports
// changed plugins and updates the followed ScriptsSource.
func TestPublishedScriptsSkipsUnchangedSetAndPublishesChanges(t *testing.T) {
	f := newPublishedFixture(t)
	initial := []plugins.PluginScript{built("notes", "d1", "function(){}")}
	pub1 := f.published.Publish(initial)
	if len(pub1.Failed) != 0 || !slices.Equal(pub1.Plugins.Added, []string{"notes"}) {
		t.Fatalf("initial publish = %+v", pub1)
	}
	f.source.Show(f.published.Set())
	firstSet := f.published.Set()

	// Same digest and stylesheet: keeps the current set and reports no changes.
	pub2 := f.published.Publish(initial)
	if len(pub2.Plugins.Changed) != 0 || len(pub2.Plugins.Added) != 0 || len(pub2.Plugins.Removed) != 0 {
		t.Fatalf("unchanged publish reported changes: %+v", pub2.Plugins)
	}
	if f.published.Set().Combined != firstSet.Combined {
		t.Fatalf("combined changed on identical script: %q vs %q", f.published.Set().Combined, firstSet.Combined)
	}

	// Changed script produces a new set and shows it to holders via ScriptsSource.
	updated := []plugins.PluginScript{built("notes", "d2", "function(){return 2}")}
	pub3 := f.published.Publish(updated)
	if !slices.Equal(pub3.Plugins.Changed, []string{"notes"}) {
		t.Fatalf("changed = %v, want [notes]", pub3.Plugins.Changed)
	}
	f.source.Show(f.published.Set())
	if shown := f.shown(); shown.Combined == firstSet.Combined {
		t.Fatalf("server set did not update after Show")
	}
}
