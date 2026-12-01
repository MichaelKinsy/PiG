package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	stdsync "sync"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
)

// Ports the contract of packages/chord/src/sync/state.ts: each file operation of set is awaited in turn, so a failing step (here the
// rename that replaces the state) comes back from the same call and leaves the earlier state in place.

// renameFailing is osFiles whose RenameFile writes nothing and fails, after noting that the temporary file was already written.
type renameFailing struct {
	osFiles
	temporaryWritten *bool
	err              error
}

func (files renameFailing) RenameFile(_ context.Context, source, _ string) error {
	_, statErr := os.Stat(source)
	*files.temporaryWritten = statErr == nil
	return files.err
}

func TestSetOfASyncStateReturnsTheErrorOfAFailedRenameAndKeepsTheEarlierState(t *testing.T) {
	ctx := context.Background()
	directory := filepath.Join(t.TempDir(), "state")
	old := Seq(3)
	if err := NewFileSyncStateStore(osFiles{}, directory).Set(ctx, "s1", SyncState{SyncedHead: &old}); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("rename failed")
	written := false
	next := Seq(9)
	err := NewFileSyncStateStore(renameFailing{temporaryWritten: &written, err: boom}, directory).Set(ctx, "s1", SyncState{SyncedHead: &next})
	if !errors.Is(err, boom) {
		t.Fatalf("Set = %v, want the rename's error", err)
	}
	if !written {
		t.Fatal("the rename ran before the temporary file was written")
	}
	state, err := NewFileSyncStateStore(osFiles{}, directory).Get(ctx, "s1")
	if err != nil || state == nil || state.SyncedHead == nil || *state.SyncedHead != 3 {
		t.Fatalf("Get after the failed Set = %+v, %v; want the earlier head 3", state, err)
	}
}

type recordingSyncFiles struct {
	osFiles
	ops *[]string
}

func (f recordingSyncFiles) FlushFile(ctx context.Context, path string) error {
	*f.ops = append(*f.ops, "flush")
	return f.osFiles.FlushFile(ctx, path)
}

func (f recordingSyncFiles) RenameFile(ctx context.Context, src, dst string) error {
	*f.ops = append(*f.ops, "rename")
	return f.osFiles.RenameFile(ctx, src, dst)
}

func (f recordingSyncFiles) FlushDir(ctx context.Context, path string) error {
	*f.ops = append(*f.ops, "flushDir")
	return f.osFiles.FlushDir(ctx, path)
}

// Ports packages/chord/test/sync/sync.test.ts (Pi 11296003c0, ERNDL-1155):
// torn/malformed state files read as lost, and Set flushes before renaming.
func TestFileSyncStateStoreReadsTornAsLostAndFlushesBeforeRename(t *testing.T) {
	ctx := context.Background()
	directory := filepath.Join(t.TempDir(), "state")
	var ops []string
	store := NewFileSyncStateStore(recordingSyncFiles{ops: &ops}, directory)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, torn := range []string{"", `{"syncedHead":`, "[]", `{"syncedHead":"3"}`, `{"pulling":-1}`} {
		if err := os.WriteFile(filepath.Join(directory, "s1.json"), []byte(torn), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := store.Get(ctx, "s1")
		if err != nil || got != nil {
			t.Fatalf("Get(%q) = %+v, %v; want nil, nil", torn, got, err)
		}
	}
	head := Seq(3)
	if err := store.Set(ctx, "s1", SyncState{SyncedHead: &head}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ops, []string{"flush", "rename", "flushDir"}) {
		t.Fatalf("ops = %v, want [flush rename flushDir]", ops)
	}
	got, err := store.Get(ctx, "s1")
	if err != nil || got == nil || got.SyncedHead == nil || *got.SyncedHead != 3 {
		t.Fatalf("Get = %+v, %v; want head 3", got, err)
	}
}

// Ports packages/chord/test/sync/sync.test.ts (Pi 11296003c0, ERNDL-1155):
// concurrent PutMeta writes for one session are serialized and never corrupt meta.json.
func TestFileSystemSyncRemoteSerializesConcurrentPutMeta(t *testing.T) {
	ctx := context.Background()
	remote := NewFileSystemSyncRemote(osFiles{}, filepath.Join(t.TempDir(), "remote"))
	var wg stdsync.WaitGroup
	errs := make(chan error, 2)
	metaA := delta.JsonObjectOf("title", strings.Repeat("a", 10))
	metaB := delta.JsonObjectOf("title", strings.Repeat("b", 10))
	wg.Go(func() { errs <- remote.PutMeta(ctx, "s1", metaA) })
	wg.Go(func() { errs <- remote.PutMeta(ctx, "s1", metaB) })
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent PutMeta err = %v", err)
		}
	}
	meta, err := remote.GetMeta(ctx, "s1")
	if err != nil || meta == nil {
		t.Fatalf("GetMeta = %+v, %v", meta, err)
	}
	title, _ := meta.Value("title").(string)
	if title != strings.Repeat("a", 10) && title != strings.Repeat("b", 10) {
		t.Fatalf("meta.title = %q, want one intact description", title)
	}
	changes, err := remote.Sessions(ctx, nil)
	if err != nil || len(changes.Sessions) != 1 || changes.Sessions[0].ID != "s1" {
		t.Fatalf("Sessions = %+v, %v", changes, err)
	}
}
