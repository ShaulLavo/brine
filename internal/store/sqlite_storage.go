package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
)

// ErrSQLiteStorageUnqualified marks a placement this consumer cannot qualify.
// It is not absent history and must not trigger legacy evidence substitution.
var ErrSQLiteStorageUnqualified = errors.New("SQLite storage placement is unqualified")

// ReadSQLiteStorageHistory selects one consistent protected current release,
// active database/binding and original allocation. It never observes the host.
func (s *Store) ReadSQLiteStorageHistory(ctx context.Context, database data.DatabaseID) (data.SQLiteStorageHistory, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data.SQLiteStorageHistory{}, err
	}
	defer func() { _ = tx.Rollback() }()
	history, err := s.readSQLiteStorageHistory(ctx, tx, database)
	if err != nil {
		return data.SQLiteStorageHistory{}, err
	}
	return history, tx.Commit()
}

func (s *Store) readSQLiteStorageHistory(ctx context.Context, q dataQuerier, database data.DatabaseID) (data.SQLiteStorageHistory, error) {
	var history data.SQLiteStorageHistory
	app, releaseID, err := sqliteStorageCurrentReleaseID(ctx, q, database)
	if err != nil {
		return history, err
	}
	release, err := readRelease(ctx, q, app, releaseID)
	if errors.Is(err, ErrNotFound) {
		return history, &IntegrityError{}
	}
	if err != nil {
		return history, err
	}
	// The bounded consumer supports only ordinary pre-activation sources.
	if err = sqliteRootNoActivation(ctx, q, database); err != nil {
		return history, errors.Join(ErrSQLiteStorageUnqualified, err)
	}
	qualification, err := sqliteStorageQualification(ctx, q, release.ID, database)
	if err != nil {
		return history, err
	}
	if qualification.App != app || qualification.PlanID != release.PlanID || qualification.Origin != "release_baseline" {
		return history, ErrConflict
	}
	if err = sqliteReleasedQualification(ctx, q, release, qualification); err != nil {
		return history, err
	}

	history, err = s.sqliteStorageHistoryRecords(ctx, q, database, qualification, release)
	if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return data.SQLiteStorageHistory{}, &IntegrityError{}
	}
	return history, err
}

func (s *Store) sqliteStorageHistoryRecords(ctx context.Context, q dataQuerier, database data.DatabaseID, qualification data.SQLiteRootQualification, release Release) (data.SQLiteStorageHistory, error) {
	var history data.SQLiteStorageHistory
	binding, err := sqliteRootBinding(ctx, q, database, qualification.App)
	if err != nil {
		return history, err
	}
	permit, err := readReplicaPermit(ctx, q, database)
	if err != nil {
		return history, err
	}
	if err = s.validateReplicaPermit(ctx, q, permit); err != nil {
		return history, err
	}
	original, err := sqliteRootOriginalReplica(ctx, q, binding)
	if err != nil {
		return history, err
	}
	if permit.Database != binding || !permit.Replica.Committed || permit.Replica.BindingID != original.BindingID || permit.Replica.EpochID != original.EpochID || permit.Replica.Destination != original.Destination || permit.Replica.RemotePrefix != original.RemotePrefix {
		return history, ErrSQLiteStorageUnqualified
	}
	allocation, err := sqliteRootOriginalAllocation(ctx, q, database)
	if err != nil {
		return history, err
	}
	if allocation == nil {
		return history, &IntegrityError{}
	}
	raw, err := qualification.CanonicalBytes()
	if err != nil {
		return history, err
	}
	_, releaseRaw, err := normalizeRelease(release)
	if err != nil {
		return history, err
	}
	allocationRaw, err := json.Marshal(allocation)
	if err != nil {
		return history, err
	}
	o := qualification.Observation
	history = data.SQLiteStorageHistory{Database: binding, OriginalAllocation: *allocation, AllocationSHA256: sqliteHash(allocationRaw), RootQualification: qualification, QualificationSHA256: sqliteHash(raw), Placement: data.SQLiteStoragePlacement{BindingID: binding.ReplicaBindingID, EpochID: permit.Replica.EpochID, ReleaseID: release.ID, ReleaseSHA256: sqliteHash(releaseRaw), Origin: data.SQLiteStorageReleaseBaseline, OriginSHA256: sqliteHash(raw), BasisSHA256: sqliteHash(allocationRaw), Directory: o.Directory, Key: o.DirectoryKey, BootID: o.BootID}}
	if history.Validate() != nil {
		return data.SQLiteStorageHistory{}, &IntegrityError{}
	}
	return history, nil
}

func sqliteStorageQualification(ctx context.Context, q dataQuerier, releaseID string, database data.DatabaseID) (data.SQLiteRootQualification, error) {
	var count int
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_root_qualifications WHERE operation_id=? AND database_id=?", releaseID, database).Scan(&count)
	if err != nil {
		return data.SQLiteRootQualification{}, err
	}
	if count == 0 {
		return data.SQLiteRootQualification{}, sqliteStorageMissingQualification(ctx, q, releaseID)
	}
	qualification, err := readSQLiteRootQualification(ctx, q, releaseID, database)
	if err != nil {
		if ctx.Err() != nil {
			return data.SQLiteRootQualification{}, ctx.Err()
		}
		// A row exists. Missing/crossed dependencies are corruption, not absence.
		return data.SQLiteRootQualification{}, &IntegrityError{}
	}
	return qualification, nil
}

func sqliteStorageMissingQualification(ctx context.Context, q dataQuerier, releaseID string) error {
	op, err := sqliteRootOperation(ctx, q, releaseID)
	if errors.Is(err, ErrNotFound) {
		return ErrNotFound // Legacy release with no producing record.
	}
	if err != nil {
		return err
	}
	if op.Kind != ops.Deploy || op.RecoveryOf != "" {
		return ErrSQLiteStorageUnqualified
	}
	return ErrNotFound
}

func sqliteStorageCurrentReleaseID(ctx context.Context, q dataQuerier, database data.DatabaseID) (string, string, error) {
	var storedApp sql.NullString
	var incarnation data.AppIncarnationID
	err := q.QueryRowContext(ctx, `SELECT i.app,d.incarnation_id FROM data_databases d LEFT JOIN data_incarnations i ON i.id=d.incarnation_id WHERE d.id=?`, database).Scan(&storedApp, &incarnation)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	if !storedApp.Valid || storedApp.String == "" {
		return "", "", &IntegrityError{}
	}
	app := storedApp.String
	var active data.AppIncarnationID
	err = q.QueryRowContext(ctx, "SELECT incarnation_id FROM data_active_incarnations WHERE app=?", app).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) || err == nil && active != incarnation {
		return "", "", ErrSQLiteStorageUnqualified
	}
	if err != nil {
		return "", "", err
	}
	var releaseID string
	err = q.QueryRowContext(ctx, "SELECT current_id FROM release_heads WHERE app=?", app).Scan(&releaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return app, releaseID, err
}
