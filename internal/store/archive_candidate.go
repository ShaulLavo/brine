package store

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
)

func (s *Store) ArchiveCandidate(ctx context.Context, app string) (archive.Candidate, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return archive.Candidate{}, err
	}
	defer func() { _ = tx.Rollback() }()
	candidate, err := readArchiveCandidate(ctx, tx, app)
	if err != nil {
		return candidate, err
	}
	return candidate, tx.Commit()
}

func readArchiveCandidate(ctx context.Context, tx *sql.Tx, app string) (archive.Candidate, error) {
	return readArchiveCandidateOwned(ctx, tx, app, "")
}

func readArchiveCandidateOwned(ctx context.Context, q dataQuerier, app, owner string) (archive.Candidate, error) {
	return readArchiveCandidateFor(ctx, q, app, owner, false)
}

func readArchiveCandidateFor(ctx context.Context, q dataQuerier, app, owner string, removal bool) (archive.Candidate, error) {
	c := archive.Candidate{App: app, Databases: []archive.Database{}}
	if app == "" {
		return c, ErrInvalid
	}
	if err := q.QueryRowContext(ctx, "SELECT id,COALESCE(current_release_id,'') FROM apps WHERE name=? AND retired_at IS NULL", app).Scan(&c.Incarnation, &c.ReleaseID); err != nil {
		return c, err
	}
	var pending int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM operations
		WHERE kind=? AND app_id=? AND effect_state IS NOT NULL AND effect_state NOT IN ('succeeded','not_initialized')`,
		ops.DataInitApply, c.Incarnation).Scan(&pending)
	if err != nil || pending != 0 {
		return c, ErrConflict
	}
	var invariants []data.RestoreInvariant
	if c.ReleaseID != "" {
		release, err := readRelease(ctx, q, app, c.ReleaseID)
		if err != nil {
			return c, err
		}
		_, desired, err := loadPlan(ctx, q, release.PlanID)
		if err != nil {
			return c, err
		}
		invariants = desired.RestoreInvariants
	}
	definitions, err := readSchemaDefinitions(ctx, q, c.Incarnation)
	if err != nil {
		return c, err
	}
	rows, err := q.QueryContext(ctx, "SELECT id FROM databases WHERE app_id=? ORDER BY id", c.Incarnation)
	if err != nil {
		return c, err
	}
	ids, err := scanDatabaseIDs(rows)
	if err != nil {
		return c, err
	}
	if len(ids) == 0 || len(ids) > 16 {
		return c, ErrConflict
	}
	for _, id := range ids {
		database, err := readArchiveCandidateDatabase(ctx, q, c.Incarnation, id, owner, removal, definitions, invariants)
		if err != nil {
			return c, err
		}
		c.Databases = append(c.Databases, database)
	}
	return c, nil
}

func readArchiveCandidateDatabase(ctx context.Context, q dataQuerier, incarnation data.AppIncarnationID, id data.DatabaseID, owner string, removal bool, definitions []data.SQLiteSchemaDefinition, invariants []data.RestoreInvariant) (archive.Database, error) {
	permit, err := readReplicaPermit(ctx, q, id)
	if err != nil || permit.Database.IncarnationID != incarnation {
		return archive.Database{}, ErrConflict
	}
	if owner != "" && permit.FenceState != "held" {
		return archive.Database{}, ErrConflict
	}
	for _, fence := range permit.Fences {
		if fence.State == data.FenceHeld && (owner == "" || fence.OperationID != owner) && !sqliteArchiveFenceAllowed(ctx, q, fence, owner, removal) {
			return archive.Database{}, archiveFenceConflict(removal)
		}
	}
	allocation, err := readPreparationEvidence(ctx, q, id)
	if err != nil {
		return archive.Database{}, err
	}
	if allocation == nil || allocation.IncarnationID != incarnation {
		return archive.Database{}, sql.ErrNoRows
	}
	database := archive.SQLiteDatabase{
		Binding:     permit.Database,
		Allocation:  allocation,
		Definitions: []data.SQLiteSchemaDefinition{},
		Invariants:  []data.RestoreInvariant{},
		Epochs:      []data.ReplicaBinding{permit.Replica},
		Retention:   []data.RetentionEvidence{},
	}
	var written bool
	if err = q.QueryRowContext(ctx, `SELECT (d.writer_attempted!=0 OR d.initialized_by IS NOT NULL OR a.writer_start_operation_id IS NOT NULL)
		FROM databases d JOIN apps a ON a.id=d.app_id WHERE d.id=?`, id).Scan(&written); err != nil {
		return archive.Database{}, err
	}
	database.Written = written
	for _, definition := range definitions {
		if definition.Database == permit.Database.Name {
			database.Definitions = append(database.Definitions, definition)
		}
	}
	for _, invariant := range invariants {
		if invariant.Database == permit.Database.Name {
			database.Invariants = append(database.Invariants, invariant)
		}
	}
	return archive.SQLiteDatabaseVariant(database), nil
}

func archiveCandidatesMatch(current, wanted archive.Candidate) bool {
	if len(current.Databases) != len(wanted.Databases) {
		return false
	}
	for i := range current.Databases {
		current.Databases[i] = current.Databases[i].WithRetention(wanted.Databases[i].Retention())
	}
	return reflect.DeepEqual(current, wanted)
}

func archiveFenceConflict(removal bool) error {
	if removal {
		return result.New(result.RemovalPreparationRequired, ErrConflict)
	}
	return ErrConflict
}
