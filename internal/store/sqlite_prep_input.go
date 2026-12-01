package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

const sqliteTaskInputLimit = 4096
const sqliteTaskInputPlanKind = "sqlite_task_input"
const sqliteRetireInputPlanKind = "sqlite_retire_input"

func sqliteTaskInputKey(hash string) string   { return sqliteTaskInputPlanKind + ":" + hash }
func sqliteRetireInputKey(hash string) string { return sqliteRetireInputPlanKind + ":" + hash }

func loadSavedTaskInput(ctx context.Context, q dataQuerier, intent ops.Intent) ([]byte, error) {
	kind, key := sqliteTaskInputPlanKind, sqliteTaskInputKey(intent.SecretRef)
	if isSQLiteRetireKind(intent.Kind) {
		kind, key = sqliteRetireInputPlanKind, sqliteRetireInputKey(intent.SecretRef)
	}
	var app, hash string
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT app,canonical,content_hash FROM plans WHERE id=? AND kind=?", key, kind).Scan(&app, &raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if app != intent.App || digest(raw) != hash || sqliteHash(raw) != intent.SecretRef {
		return nil, &IntegrityError{}
	}
	return raw, nil
}

// SaveSQLiteTaskInput records the canonical reference-only input of a SQLite
// preparation task before its operation exists. Its ID is the canonical SHA-256
// the operation references. It selects a database; it authorizes nothing.
func (s *Store) SaveSQLiteTaskInput(ctx context.Context, in sqliteprep.Input) (string, error) {
	if s.readOnly || in.Validate() != nil {
		return "", ErrInvalid
	}
	raw, err := sqliteprep.Encode(in)
	if err != nil || len(raw) > sqliteTaskInputLimit {
		return "", ErrInvalid
	}
	id, err := sqliteprep.Fingerprint(in)
	if err != nil {
		return "", ErrInvalid
	}
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		incarnation, err := checkSQLiteTaskDatabase(ctx, tx, in.App, in.DatabaseID)
		if err != nil {
			return err
		}
		key := sqliteTaskInputKey(id)
		if _, err = tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, key, in.App, incarnation, in.DatabaseID, sqliteTaskInputPlanKind, raw, digest(raw)); err != nil {
			return err
		}
		var stored []byte
		if err = tx.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", key, sqliteTaskInputPlanKind).Scan(&stored); err != nil {
			return err
		}
		if !bytes.Equal(stored, raw) {
			return ErrConflict
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// checkSQLiteTaskDatabase requires a SQLite database of the app's active incarnation.
func checkSQLiteTaskDatabase(ctx context.Context, q dataQuerier, app string, database data.DatabaseID) (data.AppIncarnationID, error) {
	var incarnation data.AppIncarnationID
	err := q.QueryRowContext(ctx, `SELECT d.app_id FROM databases d
		JOIN apps a ON a.id=d.app_id WHERE d.id=? AND a.name=? AND a.retired_at IS NULL`, database, app).Scan(&incarnation)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return incarnation, nil
}

func isSQLiteTaskKind(kind ops.Kind) bool {
	return kind == ops.SQLitePrepare || kind == ops.SQLitePrepareAbandon
}

// readSQLiteTask joins a real operation with its canonical input record. The
// task identity is derived from the operation, never from a request packet.
func readSQLiteTask(ctx context.Context, q dataQuerier, op ops.Operation) (sqliteprep.Task, sqliteprep.Input, error) {
	if !isSQLiteTaskKind(op.Kind) {
		return sqliteprep.Task{}, sqliteprep.Input{}, ErrConflict
	}
	var raw []byte
	var hash sql.NullString
	err := q.QueryRowContext(ctx, "SELECT input,input_hash FROM operations WHERE id=?", op.ID).Scan(&raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return sqliteprep.Task{}, sqliteprep.Input{}, ErrNotFound
	}
	if err != nil {
		return sqliteprep.Task{}, sqliteprep.Input{}, err
	}
	if raw == nil || !hash.Valid {
		return sqliteprep.Task{}, sqliteprep.Input{}, ErrNotFound
	}
	if len(raw) > sqliteTaskInputLimit || digest(raw) != hash.String {
		return sqliteprep.Task{}, sqliteprep.Input{}, &IntegrityError{}
	}
	in, err := sqliteprep.DecodeInput(raw)
	if err != nil {
		return sqliteprep.Task{}, sqliteprep.Input{}, &IntegrityError{}
	}
	task := sqliteprep.Task{OperationID: op.ID, Kind: sqliteprep.TaskKind(op.Kind), Requester: op.Requester, App: op.App, InputSHA256: op.SecretRef}
	if !in.Matches(task) {
		return sqliteprep.Task{}, sqliteprep.Input{}, ErrConflict
	}
	return task, in, nil
}

// readSQLiteOperation reads the exact task operation and its input in tx.
func readSQLiteOperation(ctx context.Context, q dataQuerier, task sqliteprep.Task) (ops.Operation, sqliteprep.Input, error) {
	op, err := scanOperation(q.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", task.OperationID))
	if err != nil {
		return ops.Operation{}, sqliteprep.Input{}, err
	}
	joined, in, err := readSQLiteTask(ctx, q, op)
	if err != nil {
		return ops.Operation{}, sqliteprep.Input{}, err
	}
	if joined != task {
		return ops.Operation{}, sqliteprep.Input{}, ErrConflict
	}
	return op, in, nil
}
