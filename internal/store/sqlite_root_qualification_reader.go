package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
)

// ReadSQLiteRootQualification resolves exactly one producing operation/database.
// It never probes, selects the newest row, or grants current startup authority.
// Recovery may read this history, but cannot produce under the old source owner.
func (s *Store) ReadSQLiteRootQualification(ctx context.Context, operation string, database data.DatabaseID) (data.SQLiteRootQualification, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data.SQLiteRootQualification{}, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := readSQLiteRootQualification(ctx, tx, operation, database)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}
func readSQLiteRootQualification(ctx context.Context, q dataQuerier, operation string, database data.DatabaseID) (data.SQLiteRootQualification, error) {
	var raw []byte
	var planID, allocation, hash string
	var source sql.NullString
	err := q.QueryRowContext(ctx, "SELECT plan_id,allocation_sha256,sha256,canonical,source_operation_id FROM data_sqlite_root_qualifications WHERE operation_id=? AND database_id=?", operation, database).Scan(&planID, &allocation, &hash, &raw, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return data.SQLiteRootQualification{}, ErrNotFound
	}
	if err != nil {
		return data.SQLiteRootQualification{}, err
	}
	result, err := data.DecodeSQLiteRootQualification(raw)
	if err != nil || source.Valid != (result.SourceOperationID != "") || source.String != result.SourceOperationID || sqliteHash(raw) != hash || result.PlanID != planID || result.AllocationSHA256 != allocation || result.OperationID != operation || result.DatabaseID != database {
		return result, &IntegrityError{}
	}
	execution := data.PersistentExecution{ExecutingOperationID: operation, SourceOperationID: operation}
	if result.SourceOperationID != "" {
		execution.SourceOperationID = result.SourceOperationID
	}
	derived, err := deriveSQLiteRootQualification(ctx, q, execution, database, result.Observation, result.Origin)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, &IntegrityError{}
	}
	canonical, err := derived.CanonicalBytes()
	if err != nil || !bytes.Equal(canonical, raw) {
		return result, &IntegrityError{}
	}
	return result, nil
}

// ReadSQLiteAllocationQualification selects the exact initial allocation row.
// An old allocation cannot acquire an original generation through a later probe.
func (s *Store) ReadSQLiteAllocationQualification(ctx context.Context, database data.DatabaseID) (data.SQLiteRootQualification, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data.SQLiteRootQualification{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var operation string
	err = tx.QueryRowContext(ctx, `SELECT operation_id FROM data_sqlite_root_qualifications WHERE database_id=? AND json_extract(canonical,'$.origin')='allocation'`, database).Scan(&operation)
	if errors.Is(err, sql.ErrNoRows) {
		return data.SQLiteRootQualification{}, ErrNotFound
	}
	if err != nil {
		return data.SQLiteRootQualification{}, err
	}
	result, err := readSQLiteRootQualification(ctx, tx, operation, database)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

// ReadSQLiteReleaseRootQualification requires the exact genuine release commit,
// not task success, a release head, a caller's plan ID, or the latest observation.
func (s *Store) ReadSQLiteReleaseRootQualification(ctx context.Context, app, releaseID string, database data.DatabaseID) (data.SQLiteRootQualification, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data.SQLiteRootQualification{}, err
	}
	defer func() { _ = tx.Rollback() }()
	release, err := readRelease(ctx, tx, app, releaseID)
	if err != nil {
		return data.SQLiteRootQualification{}, err
	}
	result, err := readSQLiteRootQualification(ctx, tx, release.ID, database)
	if err != nil {
		return result, err
	}
	if result.App != app || result.PlanID != release.PlanID || result.Origin != "release_baseline" {
		return result, ErrConflict
	}
	if err = sqliteReleasedQualification(ctx, tx, release, result); err != nil {
		return result, err
	}

	return result, tx.Commit()
}
