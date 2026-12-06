package sync

import (
	"context"
	"encoding/json"
	"math"
)

// Ports packages/chord/src/sync/state.ts (ERNDL-1155, Pi 11296003c0).

// FileSyncStateStore is sync state in a directory, one JSON file per session, replaced through a temporary file
// flushed to disk, a rename and a flush of the directory. Losing the directory loses nothing that matters: a copy without commits of its own
// takes the remote's head, and one with commits finds out by uploading. So a file it cannot read (torn by a power
// loss) reads as lost too.
type FileSyncStateStore struct {
	fs        SyncFileSystem
	directory string
}

var _ SyncStateStore = (*FileSyncStateStore)(nil)

// NewFileSyncStateStore is the state in directory of fs.
func NewFileSyncStateStore(fs SyncFileSystem, directory string) *FileSyncStateStore {
	return &FileSyncStateStore{fs: fs, directory: directory}
}

// stateFile is a state as its file holds it.
type stateFile struct {
	SyncedHead *Seq   `json:"syncedHead,omitempty"`
	SyncedHash string `json:"syncedHash,omitempty"`
	Pulling    *Seq   `json:"pulling,omitempty"`
}

func (store *FileSyncStateStore) Get(ctx context.Context, sessionID string) (*SyncState, error) {
	path, err := store.path(ctx, sessionID, ".json")
	if err != nil {
		return nil, err
	}
	text, err := store.fs.ReadTextFile(ctx, path)
	if IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return syncStateOf(text), nil
}

// syncStateOf parses a sync state file, returning nil for torn/malformed/invalid content (trust boundary, Pi 11296003c0).
func syncStateOf(text string) *SyncState {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &obj); err != nil || obj == nil {
		return nil
	}
	syncedHead, ok := seqOrAbsent(obj, "syncedHead")
	if !ok {
		return nil
	}
	pulling, ok := seqOrAbsent(obj, "pulling")
	if !ok {
		return nil
	}
	var syncedHash string
	if rawHash, exists := obj["syncedHash"]; exists {
		if len(rawHash) == 0 || rawHash[0] != '"' {
			return nil
		}
		if err := json.Unmarshal(rawHash, &syncedHash); err != nil {
			return nil
		}
	}
	return &SyncState{SyncedHead: syncedHead, SyncedHash: syncedHash, Pulling: pulling}
}

func seqOrAbsent(obj map[string]json.RawMessage, key string) (*Seq, bool) {
	raw, exists := obj[key]
	if !exists {
		return nil, true
	}
	if len(raw) == 0 || raw[0] == 'n' || raw[0] == '"' || raw[0] == '[' || raw[0] == '{' || raw[0] == 't' || raw[0] == 'f' {
		return nil, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || f < 0 || math.Trunc(f) != f || f > (1<<53-1) {
		return nil, false
	}
	seq := Seq(f) //portlint:allow numbers verified non-negative safe integer above
	return &seq, true
}

func (store *FileSyncStateStore) Set(ctx context.Context, sessionID string, state SyncState) error {
	if err := store.fs.CreateDir(ctx, store.directory, true); err != nil {
		return err
	}
	path, err := store.path(ctx, sessionID, ".json")
	if err != nil {
		return err
	}
	temporary, err := store.path(ctx, sessionID, ".json.tmp")
	if err != nil {
		return err
	}
	text, err := json.Marshal(stateFile(state))
	if err != nil {
		return err
	}
	if err := store.fs.WriteFile(ctx, temporary, text); err != nil {
		return err
	}
	// Renamed before its content reached the disk, a power loss could leave the file empty under its name.
	if err := store.fs.FlushFile(ctx, temporary); err != nil {
		return err
	}
	if err := store.fs.RenameFile(ctx, temporary, path); err != nil {
		return err
	}
	// The new name reaches the disk with its directory: a power loss could undo the rename otherwise.
	return store.fs.FlushDir(ctx, store.directory)
}

// Delete forgets a session, as when its copy is renamed or deleted.
func (store *FileSyncStateStore) Delete(ctx context.Context, sessionID string) error {
	path, err := store.path(ctx, sessionID, ".json")
	if err != nil {
		return err
	}
	return store.fs.Remove(ctx, path, false, true)
}

func (store *FileSyncStateStore) path(ctx context.Context, sessionID, suffix string) (string, error) {
	checked, err := CheckSessionID(sessionID)
	if err != nil {
		return "", err
	}
	return store.fs.JoinPath(ctx, []string{store.directory, checked + suffix})
}
