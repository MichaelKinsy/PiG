package store

// Ports packages/durable/src/storage/store/migrations.ts
//
// Durable's document addresses in Chord's chord_documents brought to this version's layout at open (declared tables
// migrate through EvolveTable in tables.ts). Checked at every open and rewritten without a seq: an import, a backup or
// a synced copy can bring old rows, only the rows say which layout they are in, and a seq the rewrite took would not
// replay on other copies. While the storage is open its claims refuse a batch, so no old rows arrive.

import (
	"context"
	"fmt"

	chordstore "github.com/MichaelKinsy/PiG/chord/next/store"
	"github.com/MichaelKinsy/PiG/chord/sqlite"
	"github.com/MichaelKinsy/PiG/durable"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

const migrationCandidatesSQL = `SELECT id, kind, key, meta FROM chord_documents WHERE id IN (
	SELECT id FROM chord_documents
	WHERE owner = ? AND (namespace = 'session' OR namespace GLOB 'conversation:*' OR namespace GLOB 'task:*')
	AND kind GLOB '"*')`

const migrationRewriteSQL = `UPDATE chord_documents SET kind = ?, key = ? WHERE id = ?`

type addressRewrite struct {
	kind string
	key  string
	id   int64
}

// applyStoreMigrations rewrites the address columns of owner's documents that an older version laid out differently,
// from the Durable record each keeps in meta (AddressOf, what a write gives the engine): one indexed read when none is
// left, and no commit. Rejects, rewriting nothing, when an older version kept an identity this one refuses
// (durable.IdentityProblem): it would name another document.
func applyStoreMigrations(ctx context.Context, chord *chordstore.ChordStore, owner string) error {
	rows, err := chordstore.Read(chord, func(executor sqlite.SqliteExecutor) ([]sqlite.SqliteRow, error) {
		return executor.All(migrationCandidatesSQL, owner)
	}, ctx)
	if err != nil {
		return err
	}
	var rewrites []addressRewrite
	for _, row := range rows {
		id, err := sqlite.RowInt(row, "id")
		if err != nil {
			return err
		}
		rowKind, err := rowString(row, "kind")
		if err != nil {
			return err
		}
		rowKey, err := rowString(row, "key")
		if err != nil {
			return err
		}
		meta, err := rowString(row, "meta")
		if err != nil {
			return err
		}
		var record durable.DocumentRecord
		if err := jsstring.UnmarshalKeepingSurrogates([]byte(meta), &record); err != nil {
			return err
		}
		problem := durable.IdentityProblem(durable.IdentityDocumentKind, record.Kind)
		if problem == "" && record.Key != nil {
			problem = durable.IdentityProblem(durable.IdentityDocumentKey, *record.Key)
		}
		if problem != "" {
			return fmt.Errorf("StoreStorage: document %d cannot be migrated: %s", id, problem)
		}
		address := AddressOf(record.Kind, record.Scope, record.Key, owner)
		key := ""
		if address.Key != nil {
			key = *address.Key
		}
		if address.Kind != rowKind || key != rowKey {
			rewrites = append(rewrites, addressRewrite{kind: address.Kind, key: key, id: id})
		}
	}
	if len(rewrites) == 0 {
		return nil
	}
	// Outside the commit queue: no seq, no outbox commit.
	return chord.Maintain(func(executor sqlite.SqliteExecutor) error {
		for _, rw := range rewrites {
			if err := executor.Run(migrationRewriteSQL, rw.kind, rw.key, rw.id); err != nil {
				return err
			}
		}
		return nil
	})
}

func rowString(row sqlite.SqliteRow, column string) (string, error) {
	value, ok := row[column].(string)
	if !ok {
		return "", fmt.Errorf("StoreStorage: expected string column %q, got %T", column, row[column])
	}
	return value, nil
}
