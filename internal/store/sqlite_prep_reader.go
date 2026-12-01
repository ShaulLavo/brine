package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

// SQLiteTask derives a SQLite preparation task and its canonical input from
// the real operation. A request packet never supplies either.
func (s *Store) SQLiteTask(ctx context.Context, operationID string) (sqliteprep.Task, sqliteprep.Input, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return sqliteprep.Task{}, sqliteprep.Input{}, err
	}
	defer func() { _ = tx.Rollback() }()
	op, err := scanOperation(tx.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", operationID))
	if err != nil {
		return sqliteprep.Task{}, sqliteprep.Input{}, err
	}
	task, in, err := readSQLiteTask(ctx, tx, op)
	if err != nil {
		return sqliteprep.Task{}, sqliteprep.Input{}, err
	}
	return task, in, tx.Commit()
}

// SQLitePreparationOwner is the protected app, database and requester of a
// recorded preparation. Admission uses it to select a task input; it grants
// nothing, and the task revalidates every join under the host mutation lock.
type SQLitePreparationOwner struct {
	App       string
	Database  data.DatabaseID
	Requester string
}

func (s *Store) SQLitePreparationOwner(ctx context.Context, id string) (SQLitePreparationOwner, error) {
	if !data.ValidID(id) {
		return SQLitePreparationOwner{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SQLitePreparationOwner{}, err
	}
	defer func() { _ = tx.Rollback() }()
	p, err := readSQLitePreparation(ctx, tx, id)
	if err != nil {
		return SQLitePreparationOwner{}, err
	}
	owner := SQLitePreparationOwner{App: p.intent.Task.App, Database: p.intent.Scope.DatabaseID, Requester: p.intent.Task.Requester}
	return owner, tx.Commit()
}

// SQLitePreparedSource is the retained exact source of one completed
// preparation: its original scope, the origin restore point (for a reverify
// successor, the origin's point and key), its coverage cutoff, the registered
// definition of the recorded schema and the exact delivered credential
// receipt. Reading it changes nothing and authorizes no consumer.
type SQLitePreparedSource struct {
	PreparationID string
	Scope         sqliteprep.Scope
	Point         data.SQLiteRestorePoint
	Cutoff        time.Time
	Definitions   []data.SQLiteSchemaDefinition
	Credential    CredentialRecord
	Replica       data.ReplicaBinding
}

// ReadSQLitePreparedSource admits only a prepared selector in the active incarnation.
func (s *Store) ReadSQLitePreparedSource(ctx context.Context, app, database, id string) (SQLitePreparedSource, error) {
	return s.readSQLitePreparedSelection(ctx, id, sqlitePointScope{app: app, database: data.DatabaseName(database)})
}

func (s *Store) ReadArchivedSQLitePreparedSource(ctx context.Context, archive data.ArchiveID, app, database, id string) (SQLitePreparedSource, error) {
	if !data.ValidID(string(archive)) {
		return SQLitePreparedSource{}, ErrInvalid
	}
	return s.readSQLitePreparedSelection(ctx, id, sqlitePointScope{app: app, database: data.DatabaseName(database), archive: archive})
}

func (s *Store) readSQLitePreparedSelection(ctx context.Context, id string, scope sqlitePointScope) (SQLitePreparedSource, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SQLitePreparedSource{}, err
	}
	defer func() { _ = tx.Rollback() }()
	selected, err := resolveSQLitePoint(ctx, tx, id, scope)
	if err != nil {
		return SQLitePreparedSource{}, err
	}
	if selected.prepared == nil {
		return SQLitePreparedSource{}, ErrNotFound
	}
	out, err := readSQLitePreparedExecution(ctx, tx, selected)
	if err != nil {
		return SQLitePreparedSource{}, err
	}
	return out, tx.Commit()
}

func readSQLitePreparedExecution(ctx context.Context, tx *sql.Tx, selected sqlitePointSelection) (SQLitePreparedSource, error) {
	scope := *selected.prepared
	out := SQLitePreparedSource{
		PreparationID: selected.selector, Scope: scope, Point: selected.point,
		Cutoff: selected.cutoff, Replica: selected.replica,
	}
	var err error
	out.Definitions, err = readSQLiteRetainedDefinition(ctx, tx, scope)
	if err != nil {
		return SQLitePreparedSource{}, err
	}
	out.Credential, err = readSQLiteCredential(ctx, tx, scope.App, out.Replica, scope.CredentialVersion)
	return out, err
}

func readSQLiteRetainedDefinition(ctx context.Context, tx *sql.Tx, scope sqliteprep.Scope) ([]data.SQLiteSchemaDefinition, error) {
	schema := scope.Schema
	if schema.Marker == data.EmptyMarker {
		return []data.SQLiteSchemaDefinition{}, nil
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT definitions FROM databases WHERE id=?", scope.DatabaseID).Scan(&raw); err != nil {
		return nil, err
	}
	definitions, err := decodeSchemaRegistry(raw)
	if err != nil || definitions[schema.Marker] != schema.CatalogSHA256 {
		return nil, ErrConflict
	}
	return []data.SQLiteSchemaDefinition{{Database: scope.DatabaseName, Marker: schema.Marker, CatalogSHA256: schema.CatalogSHA256}}, nil
}
