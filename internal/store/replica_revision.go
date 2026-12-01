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

const replicaRevisionPlanKind = "replica_revision"

func replicaRevisionKey(id string) string { return replicaRevisionPlanKind + ":" + id }

func revisionSlotTerminal(stage data.RotationStage) bool {
	return stage == data.RotationActive || stage == data.RevisionCancelled
}

func (s *Store) ReadReplicaRevision(ctx context.Context, id string) (data.ReplicaRevision, error) {
	return readReplicaCursor(
		s.db.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", replicaRevisionKey(id), replicaRevisionPlanKind),
		256<<10,
		func(record data.ReplicaRevision) bool { return record.Validate() == nil && record.ID == id },
	)
}

// WriteReplicaRevision permits storage under a held fence, never activation.
func (s *Store) WriteReplicaRevision(ctx context.Context, previous data.RotationStage, record data.ReplicaRevision) error {
	if s.readOnly || record.Validate() != nil || !record.Follows(previous) {
		return ErrInvalid
	}
	raw, err := json.Marshal(record)
	if err != nil || len(raw) > 256<<10 {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return s.writeReplicaRevisionTx(ctx, tx, previous, record, raw)
	})
}

func (s *Store) writeReplicaRevisionTx(ctx context.Context, tx *sql.Tx, previous data.RotationStage, record data.ReplicaRevision, raw []byte) error {
	dbRecord, err := readSQLiteDatabase(ctx, tx, record.Before.DatabaseID)
	if err != nil || dbRecord.retired || dbRecord.app != record.App {
		return ErrConflict
	}
	if dbRecord.replica != record.Before && dbRecord.replica != record.After {
		return ErrConflict
	}
	candidate := dbRecord.permit()
	candidate.Replica = record.After
	if err := s.validateReplicaPermit(ctx, tx, candidate); err != nil {
		return err
	}
	if revisionRequiresCommitted(record.Stage) && dbRecord.replica != record.After {
		return ErrConflict
	}
	if record.Stage != data.RevisionStored && dbRecord.fence != nil {
		return ErrConflict
	}
	key := replicaRevisionKey(record.ID)
	var prior []byte
	err = tx.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", key, replicaRevisionPlanKind).Scan(&prior)
	if err == nil {
		return advanceReplicaRevisionTx(ctx, tx, key, dbRecord.database.DatabaseID, previous, record, prior, raw)
	}
	if !errors.Is(err, sql.ErrNoRows) || previous != "" || dbRecord.replica != record.Before {
		return ErrConflict
	}
	return startReplicaRevisionTx(ctx, tx, key, dbRecord, record, raw)
}

func revisionRequiresCommitted(stage data.RotationStage) bool {
	return stage == data.RotationCommitted || stage == data.RotationStartIssued || stage == data.RotationActive
}

func startReplicaRevisionTx(ctx context.Context, tx *sql.Tx, key string, dbRecord sqliteDatabaseRecord, record data.ReplicaRevision, raw []byte) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
		VALUES(?,?,?,?,?,?,?)`, key, record.App, dbRecord.database.IncarnationID, dbRecord.database.DatabaseID, replicaRevisionPlanKind, raw, digest(raw)); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE databases SET pending_replica_change=? WHERE id=? AND pending_replica_change IS NULL", key, dbRecord.database.DatabaseID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrConflict
	}
	return nil
}

func advanceReplicaRevisionTx(ctx context.Context, tx *sql.Tx, key string, databaseID data.DatabaseID, previous data.RotationStage, record data.ReplicaRevision, prior, raw []byte) error {
	if bytes.Equal(prior, raw) {
		return nil
	}
	var old data.ReplicaRevision
	if json.Unmarshal(prior, &old) != nil || old.Validate() != nil || old.Stage != previous {
		return ErrConflict
	}
	old.Stage = record.Stage
	expected, err := json.Marshal(old)
	if err != nil || !bytes.Equal(expected, raw) {
		return ErrConflict
	}
	var pending sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT pending_replica_change FROM databases WHERE id=?", databaseID).Scan(&pending); err != nil || !pending.Valid || pending.String != key {
		return ErrConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE plans SET canonical=?,content_hash=? WHERE id=? AND kind=?", raw, digest(raw), key, replicaRevisionPlanKind); err != nil {
		return err
	}
	if revisionSlotTerminal(record.Stage) {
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

// PendingReplicaRevision is read-only; terminal revisions cannot block renewal.
func (s *Store) PendingReplicaRevision(ctx context.Context, binding data.ReplicaBindingID) (data.ReplicaRevision, error) {
	return readReplicaCursor(
		s.db.QueryRowContext(ctx, `SELECT p.canonical FROM databases d
			JOIN plans p ON p.id=d.pending_replica_change
			WHERE d.binding_id=? AND p.kind=?`, binding, replicaRevisionPlanKind),
		256<<10,
		func(record data.ReplicaRevision) bool {
			return record.Validate() == nil && record.Before.BindingID == binding && !revisionSlotTerminal(record.Stage)
		},
	)
}

// CancelReplicaRevision records host-proven settlement under the mutation lock.
// It grants no stop/start authority. The replacement receipt must already exist.
func (s *Store) CancelReplicaRevision(ctx context.Context, record data.ReplicaRevision, version uint64) error {
	if s.readOnly || record.Validate() != nil || revisionSlotTerminal(record.Stage) || version <= record.Before.CredentialVersion {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return cancelReplicaRevisionTx(ctx, tx, record, version)
	})
}

func cancelReplicaRevisionTx(ctx context.Context, tx *sql.Tx, record data.ReplicaRevision, version uint64) error {
	fresh, err := readCredentialReceipt(ctx, tx, record.Before.BindingID, version)
	if err != nil || fresh.EpochID != record.Before.EpochID || fresh.Destination != record.Before.Destination.Reference || fresh.CredentialRef != record.Before.Destination.CredentialRef || fresh.ExpiresAt != nil && !time.Now().UTC().Add(time.Minute).Before(*fresh.ExpiresAt) {
		return ErrConflict
	}
	dbRecord, err := readSQLiteDatabase(ctx, tx, record.Before.DatabaseID)
	if err != nil || dbRecord.retired || dbRecord.fence != nil || dbRecord.replica != record.Before && dbRecord.replica != record.After {
		return ErrConflict
	}
	key := replicaRevisionKey(record.ID)
	var prior []byte
	if err := tx.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", key, replicaRevisionPlanKind).Scan(&prior); err != nil {
		return err
	}
	expected, err := json.Marshal(record)
	if err != nil || !bytes.Equal(prior, expected) {
		return ErrConflict
	}
	record.Stage, record.ReplacementCredential = data.RevisionCancelled, version
	if record.Validate() != nil {
		return ErrInvalid
	}
	raw, err := json.Marshal(record)
	if err != nil || len(raw) > 256<<10 {
		return ErrInvalid
	}
	if _, err := tx.ExecContext(ctx, "UPDATE plans SET canonical=?,content_hash=? WHERE id=? AND kind=?", raw, digest(raw), key, replicaRevisionPlanKind); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE databases SET pending_replica_change=NULL WHERE id=? AND pending_replica_change=?", dbRecord.database.DatabaseID, key)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrConflict
	}
	return nil
}
