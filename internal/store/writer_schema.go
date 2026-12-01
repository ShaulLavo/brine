package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/target"
)

// WriterSchema is declaration evidence from the current committed release, not
// a cached compatibility verdict. The host observes Bindings afresh with data.
// WriterCompatible; no host filesystem access occurs in the store.
type WriterSchema struct {
	ReleaseID   string
	Desired     policy.Desired
	Bindings    []data.SQLiteDatabaseBinding
	Definitions []data.SQLiteSchemaDefinition
	Allocations map[data.DatabaseID]data.AllocationReceipt
	Units       []target.Unit
}

// ReadWriterSchema works through OpenReadOnly and takes no host mutation lock.
// Missing active incarnation, committed release or complete database identity
// evidence refuses. The release and its declarations are read in one transaction.
func (s *Store) ReadWriterSchema(ctx context.Context, id data.AppIncarnationID) (WriterSchema, error) {
	return s.readWriterSchema(ctx, id, "")
}

// ReadArchiveWriterSchema reads declarations under an exact archive-owned fence.
// It never authorizes startup; ordinary ReadWriterSchema still refuses held fences.
func (s *Store) ReadArchiveWriterSchema(ctx context.Context, id data.AppIncarnationID, owner string) (WriterSchema, error) {
	if !data.ValidID(owner) {
		return WriterSchema{}, ErrInvalid
	}
	return s.readWriterSchema(ctx, id, owner)
}
func (s *Store) readWriterSchema(ctx context.Context, id data.AppIncarnationID, owner string) (WriterSchema, error) {
	if !data.ValidID(string(id)) {
		return WriterSchema{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WriterSchema{}, err
	}
	defer tx.Rollback()
	out, err := s.readWriterSchemaTx(ctx, tx, id, owner)
	if err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func (s *Store) readWriterSchemaTx(ctx context.Context, tx *sql.Tx, id data.AppIncarnationID, owner string) (WriterSchema, error) {
	var app, releaseID string
	err := tx.QueryRowContext(ctx, "SELECT name,current_release_id FROM apps WHERE id=? AND retired_at IS NULL AND current_release_id IS NOT NULL", id).Scan(&app, &releaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return WriterSchema{}, ErrNotFound
	}
	if err != nil {
		return WriterSchema{}, err
	}
	release, err := readRelease(ctx, tx, app, releaseID)
	if err != nil {
		return WriterSchema{}, err
	}
	_, desired, err := loadPlan(ctx, tx, release.PlanID)
	if err != nil {
		return WriterSchema{}, err
	}
	if owner != "" {
		if _, err = readArchiveCandidateOwned(ctx, tx, app, owner); err != nil {
			return WriterSchema{}, err
		}
	}
	out, err := candidateSchema(ctx, tx, s, id, desired, owner != "")
	if err != nil {
		return WriterSchema{}, err
	}
	out.ReleaseID = releaseID
	out.Units = release.Units
	return out, nil
}
