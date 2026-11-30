package plugins

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

// Ports ERNDL-1315 watcher tests: PluginsState.Base names changed base files in sorted order, shares the slice across
// non-base mark changes, clears when restored, and changedBase after close returns what the watcher knew at close.
func TestWatcherBaseNamesChangedFilesERNDL1315(t *testing.T) {
	root := t.TempDir()
	base := t.TempDir()
	aPath := filepath.Join(base, "a.ts")
	bPath := filepath.Join(base, "b.ts")
	mustWriteFile(t, aPath, "export const a = 1;\n")
	mustWriteFile(t, bPath, "export const b = 1;\n")

	f := watcherOn(t, root, base)
	aReal := realOf(t, aPath)
	bReal := realOf(t, bPath)

	// Starts empty.
	if got := f.marks().Base; len(got) != 0 {
		t.Fatalf("initial base = %v, want empty", got)
	}

	// Edit b.ts, then a.ts -> Base lists both in sorted order.
	mustWriteFile(t, bPath, "export const b = 2;\n")
	eventually(t, 5*time.Second, "b.ts named in base", func() bool {
		return slices.Equal(f.marks().Base, []string{bReal})
	})

	mustWriteFile(t, aPath, "export const a = 2;\n")
	eventually(t, 5*time.Second, "a.ts and b.ts named in base", func() bool {
		return slices.Equal(f.marks().Base, []string{aReal, bReal})
	})

	// JSON value has "base": [aReal, bReal].
	var val delta.JsonValue
	f.run(func() { val, _ = f.watcher.Value() })
	gotJSON := stateOf(t, val.(*delta.JsonObject))
	if !slices.Equal(gotJSON.Base, []string{aReal, bReal}) {
		t.Fatalf("json base = %v, want [%s %s]", gotJSON.Base, aReal, bReal)
	}

	// Unrelated plugin mark change keeps the exact same backing slice for Base (ERNDL-1315).
	var beforeMarks, afterMarks PluginsState
	f.run(func() {
		beforeMarks = f.watcher.marks()
		f.watcher.set++
		f.watcher.marksChanged()
		afterMarks = f.watcher.marks()
	})
	if !afterMarks.Set || len(afterMarks.Base) != 2 || &beforeMarks.Base[0] != &afterMarks.Base[0] {
		t.Fatalf("expected Base slice to be reused across non-base mark change")
	}

	// Revert a.ts -> only b.ts remains named.
	mustWriteFile(t, aPath, "export const a = 1;\n")
	eventually(t, 5*time.Second, "only b.ts named after revert of a.ts", func() bool {
		return slices.Equal(f.marks().Base, []string{bReal})
	})

	// Adding a new source file in base dir names it too; removing clears it.
	cPath := filepath.Join(base, "c.ts")
	mustWriteFile(t, cPath, "export const c = 1;\n")
	cReal := realOf(t, cPath)
	eventually(t, 5*time.Second, "b.ts and c.ts named in base", func() bool {
		return slices.Equal(f.marks().Base, []string{bReal, cReal})
	})
	if err := os.Remove(cPath); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "c.ts removed from base", func() bool {
		return slices.Equal(f.marks().Base, []string{bReal})
	})

	// watchBase record mismatch also names its file.
	extraDir := t.TempDir()
	extraPath := filepath.Join(extraDir, "extra.ts")
	mustWriteFile(t, extraPath, "export const x = 2;\n")
	extraReal := realOf(t, extraPath)
	f.recordBase(model.BaseInputs{extraReal: "deadbeef"})
	wantBoth := []string{bReal, extraReal}
	slices.SortFunc(wantBoth, model.CompareUTF16)
	eventually(t, 5*time.Second, "watchBase record named in base", func() bool {
		return slices.Equal(f.marks().Base, wantBoth)
	})

	// Close watcher -> changedBase returns what it knew at close, without re-reading disk.
	f.close()
	mustWriteFile(t, bPath, "export const b = 1;\n")
	gotClosed, err := f.watcher.changedBase(context.Background())
	if err != nil {
		t.Fatalf("changedBase after close: %v", err)
	}
	if !slices.Equal(gotClosed, wantBoth) {
		t.Fatalf("changedBase after close = %v, want %v", gotClosed, wantBoth)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
