package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

const credentialRotationPlanKind = "credential_rotation" // #nosec G101 -- Plan kind identifier, not credential material.

func credentialRotationKey(planID string) string { return credentialRotationPlanKind + ":" + planID }

func rotationSlotTerminal(stage data.RotationStage) bool {
	return stage == data.RotationActive || stage == data.RotationVerified || stage == data.RotationSuperseded
}

func (s *Store) ReadCredentialRotation(ctx context.Context, planID string) (data.CredentialRotation, error) {
	return readReplicaCursor(
		s.db.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", credentialRotationKey(planID), credentialRotationPlanKind),
		32<<10,
		func(record data.CredentialRotation) bool { return record.Validate() == nil && record.PlanID == planID },
	)
}

func (s *Store) WriteCredentialRotation(ctx context.Context, previous data.RotationStage, record data.CredentialRotation) error {
	if s.readOnly || record.Validate() != nil || !record.Follows(previous) {
		return ErrInvalid
	}
	raw, err := json.Marshal(record)
	if err != nil || len(raw) > 32<<10 {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return writeCredentialRotationTx(ctx, tx, previous, record, raw)
	})
}

func writeCredentialRotationTx(ctx context.Context, tx *sql.Tx, previous data.RotationStage, record data.CredentialRotation, raw []byte) error {
	dbRecord, err := readSQLiteDatabase(ctx, tx, record.Before.DatabaseID)
	if err != nil || dbRecord.retired || dbRecord.app != record.App || dbRecord.fence != nil {
		return ErrConflict
	}
	if dbRecord.replica != record.Before && dbRecord.replica != record.After {
		return ErrConflict
	}
	if rotationRequiresCommitted(record.Stage) && dbRecord.replica != record.After {
		return ErrConflict
	}
	key := credentialRotationKey(record.PlanID)
	var prior []byte
	err = tx.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", key, credentialRotationPlanKind).Scan(&prior)
	if err == nil {
		return advanceCredentialRotationTx(ctx, tx, key, dbRecord.database.DatabaseID, previous, record, prior, raw)
	}
	if !errors.Is(err, sql.ErrNoRows) || previous != "" || dbRecord.replica != record.Before {
		return ErrConflict
	}
	return startCredentialRotationTx(ctx, tx, key, dbRecord, record, raw)
}

func rotationRequiresCommitted(stage data.RotationStage) bool {
	return stage == data.RotationCommitted || stage == data.RotationStartIssued || stage == data.RotationActive || stage == data.RotationVerified
}

func startCredentialRotationTx(ctx context.Context, tx *sql.Tx, key string, dbRecord sqliteDatabaseRecord, record data.CredentialRotation, raw []byte) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
		VALUES(?,?,?,?,?,?,?)`, key, record.App, dbRecord.database.IncarnationID, dbRecord.database.DatabaseID, credentialRotationPlanKind, raw, digest(raw)); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE databases SET pending_replica_change=?
		WHERE id=? AND fence_id IS NULL AND pending_replica_change IS NULL`, key, dbRecord.database.DatabaseID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return ErrConflict
	}
	return nil
}

func advanceCredentialRotationTx(ctx context.Context, tx *sql.Tx, key string, databaseID data.DatabaseID, previous data.RotationStage, record data.CredentialRotation, prior, raw []byte) error {
	if bytes.Equal(prior, raw) {
		return nil
	}
	var old data.CredentialRotation
	if json.Unmarshal(prior, &old) != nil || old.Stage != previous {
		return ErrConflict
	}
	old.Stage = record.Stage
	expected, err := json.Marshal(old)
	if err != nil || !bytes.Equal(expected, raw) {
		return ErrConflict
	}
	if !rotationSlotTerminal(previous) {
		var pending sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT pending_replica_change FROM databases WHERE id=?", databaseID).Scan(&pending); err != nil || !pending.Valid || pending.String != key {
			return ErrConflict
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE plans SET canonical=?,content_hash=? WHERE id=? AND kind=?", raw, digest(raw), key, credentialRotationPlanKind); err != nil {
		return err
	}
	if !rotationSlotTerminal(previous) && rotationSlotTerminal(record.Stage) {
		res, err := tx.ExecContext(ctx, "UPDATE databases SET pending_replica_change=NULL WHERE id=? AND pending_replica_change=?", databaseID, key)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrConflict
		}
	}
	return nil
}

func (s *Store) PendingCredentialRotation(ctx context.Context, binding data.ReplicaBindingID) (data.CredentialRotation, error) {
	return readReplicaCursor(
		s.db.QueryRowContext(ctx, `SELECT p.canonical FROM databases d
			JOIN plans p ON p.id=d.pending_replica_change
			WHERE d.binding_id=? AND p.kind=?`, binding, credentialRotationPlanKind),
		32<<10,
		func(record data.CredentialRotation) bool {
			return record.Validate() == nil && record.Before.BindingID == binding && !rotationSlotTerminal(record.Stage)
		},
	)
}

// SupersedeCredentialRotation closes an expired cursor and starts its fresh
// replacement in one transaction. Failure cannot leave neither or both pending.
func (s *Store) SupersedeCredentialRotation(ctx context.Context, old, next data.CredentialRotation) error {
	if s.readOnly || old.Validate() != nil || next.Validate() != nil || !old.Expired(time.Now().UTC()) || next.Expired(time.Now().UTC()) || old.Stage == data.RotationSuperseded || next.Stage != data.RotationPrepared || next.App != old.App || next.Before.BindingID != old.Before.BindingID || next.Before.EpochID != old.Before.EpochID || next.After.CredentialVersion <= old.After.CredentialVersion || next.PlanID == old.PlanID {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return supersedeCredentialRotationTx(ctx, tx, old, next)
	})
}

func supersedeCredentialRotationTx(ctx context.Context, tx *sql.Tx, old, next data.CredentialRotation) error {
	oldKey := credentialRotationKey(old.PlanID)
	nextKey := credentialRotationKey(next.PlanID)
	var canonical []byte
	if err := tx.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", oldKey, credentialRotationPlanKind).Scan(&canonical); err != nil {
		return err
	}
	expected, err := json.Marshal(old)
	if err != nil || !bytes.Equal(canonical, expected) {
		return ErrConflict
	}
	dbRecord, err := readSQLiteDatabase(ctx, tx, next.Before.DatabaseID)
	if err != nil || dbRecord.retired || dbRecord.app != next.App || dbRecord.fence != nil {
		return ErrConflict
	}
	if dbRecord.replica != next.Before || (next.Before != old.Before && next.Before != old.After) {
		return ErrConflict
	}
	old.Stage, old.SupersededBy = data.RotationSuperseded, next.PlanID
	closed, err := json.Marshal(old)
	if err != nil || len(closed) > 32<<10 || old.Validate() != nil {
		return ErrInvalid
	}
	fresh, err := json.Marshal(next)
	if err != nil || len(fresh) > 32<<10 {
		return ErrInvalid
	}
	if _, err := tx.ExecContext(ctx, "UPDATE plans SET canonical=?,content_hash=? WHERE id=? AND kind=?", closed, digest(closed), oldKey, credentialRotationPlanKind); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
		VALUES(?,?,?,?,?,?,?)`, nextKey, next.App, dbRecord.database.IncarnationID, dbRecord.database.DatabaseID, credentialRotationPlanKind, fresh, digest(fresh)); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE databases SET pending_replica_change=? WHERE id=? AND fence_id IS NULL AND pending_replica_change=?", nextKey, dbRecord.database.DatabaseID, oldKey)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrConflict
	}
	return nil
}
