package jsonl_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	chorddelta "github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/durable"
	durableenv "github.com/MichaelKinsy/PiG/durable/env"
	"github.com/MichaelKinsy/PiG/durable/storage/jsonl"
	jsonlnode "github.com/MichaelKinsy/PiG/durable/storage/jsonl/node"
)

type recordingFlushDirFS struct {
	*jsonlnode.NodeFileSystem
	events      []string
	failNextDir bool
}

func (fs *recordingFlushDirFS) FlushFile(ctx context.Context, path string) error {
	fs.events = append(fs.events, "flushFile:"+filepath.Base(path))
	return fs.NodeFileSystem.FlushFile(ctx, path)
}

func (fs *recordingFlushDirFS) FlushDir(ctx context.Context, path string) error {
	fs.events = append(fs.events, "flushDir:"+filepath.Base(path))
	if fs.failNextDir {
		fs.failNextDir = false
		return durableenv.NewFileError(durableenv.FileErrorUnknown, "injected flushDir failure", path, errors.New("eio"))
	}
	return fs.NodeFileSystem.FlushDir(ctx, path)
}

func (fs *recordingFlushDirFS) AppendFile(ctx context.Context, path string, content any) error {
	fs.events = append(fs.events, "append:"+filepath.Base(path))
	return fs.NodeFileSystem.AppendFile(ctx, path, content)
}

func TestJsonlStorageFlushDirOrderAndPoisoning(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "store")
	rfs := &recordingFlushDirFS{NodeFileSystem: &jsonlnode.NodeFileSystem{Cwd: root}}

	st, err := jsonl.Open(ctx, dir, rfs, jsonl.JsonlStorageOptions{Fsync: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close(ctx) }()

	if !slices.Contains(rfs.events, "flushDir:"+filepath.Base(root)) {
		t.Fatalf("expected parent flushDir during Open, events = %v", rfs.events)
	}
	if !slices.Contains(rfs.events, "flushDir:store") {
		t.Fatalf("expected store flushDir during Open, events = %v", rfs.events)
	}

	doc1 := mint[durable.DocumentId](t, st)
	doc2 := mint[durable.DocumentId](t, st)

	// First commit creating a new sidecar flushes sidecar file, then flushes store dir, then appends main.jsonl.
	rfs.events = nil
	if _, err := st.Commit(ctx, [][]durable.StorageWrite{{
		durable.DocumentCreateWrite{
			Record:  sessionDocument(doc1, "notes"),
			Content: base(chorddelta.JsonObjectOf("x", 1)),
		},
	}}, func(int, durable.Seq) {}); err != nil {
		t.Fatalf("Commit #1: %v", err)
	}
	idxFlushFile := slices.IndexFunc(rfs.events, func(s string) bool { return len(s) > 10 && s[:10] == "flushFile:" })
	idxFlushDir := slices.Index(rfs.events, "flushDir:store")
	idxMainAppend := slices.Index(rfs.events, "append:main.jsonl")
	if idxFlushFile < 0 || idxFlushDir < 0 || idxMainAppend < 0 || idxFlushFile >= idxFlushDir || idxFlushDir >= idxMainAppend {
		t.Fatalf("unexpected flush order on new sidecar commit: %v", rfs.events)
	}

	// Second commit to the same durable sidecar does not need another FlushDir.
	rfs.events = nil
	if _, err := st.Commit(ctx, [][]durable.StorageWrite{{
		durable.DocumentChangeWrite{
			Id:      doc1,
			Content: base(chorddelta.JsonObjectOf("x", 2)),
		},
	}}, func(int, durable.Seq) {}); err != nil {
		t.Fatalf("Commit #2: %v", err)
	}
	if slices.Contains(rfs.events, "flushDir:store") {
		t.Fatalf("expected no FlushDir for already-durable sidecar, events = %v", rfs.events)
	}

	// Failing FlushDir on a new sidecar poisons the storage and writes no main.jsonl marker.
	rfs.events = nil
	rfs.failNextDir = true
	if res, err := st.Commit(ctx, [][]durable.StorageWrite{{
		durable.DocumentCreateWrite{
			Record:  sessionDocument(doc2, "notes-2"),
			Content: base(chorddelta.JsonObjectOf("y", 1)),
		},
	}}, func(int, durable.Seq) {}); err == nil {
		t.Fatalf("expected error from injected FlushDir failure; res=%+v events=%v", res, rfs.events)
	}
	if slices.Contains(rfs.events, "append:main.jsonl") {
		t.Fatalf("marker appended despite FlushDir failure: %v", rfs.events)
	}
}
