package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/ops"
)

const initializationPlanKind = "data_initialization"

func (s *Store) SaveInitPlan(ctx context.Context, p datainit.Plan) error {
	if !p.Valid() {
		return ErrInvalid
	}
	body, err := json.Marshal(p)
	if err != nil || len(body) > datainit.PlanLimit {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, p.ID, p.Request.App, p.Database.IncarnationID,
			p.Database.DatabaseID, initializationPlanKind, body, digest(body))
		if err != nil {
			return err
		}
		var saved []byte
		err = tx.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", p.ID, initializationPlanKind).Scan(&saved)
		if err != nil {
			return err
		}
		if !bytes.Equal(body, saved) {
			return ErrConflict
		}
		return nil
	})
}

func (s *Store) SaveInitArtifact(ctx context.Context, p datainit.Plan) error {
	initializer, err := datainit.DecodeArtifact(p.Request.ArtifactBytes, p.Request.Artifact)
	if err != nil || initializer.Validate(ctx) != nil {
		return ErrInvalid
	}
	saved, err := s.LoadInitPlan(ctx, p.ID)
	if err != nil || !bytes.Equal(p.Request.ArtifactBytes, saved.Request.ArtifactBytes) {
		return ErrConflict
	}
	if _, exists, err := s.ReadInitOperation(ctx, p.ID); err != nil || !exists {
		return ErrConflict
	}
	return nil
}

func (s *Store) LoadInitPlan(ctx context.Context, id string) (datainit.Plan, error) {
	return readInitPlan(ctx, s.db, id)
}

func readInitPlan(ctx context.Context, q catalogQuery, id string) (datainit.Plan, error) {
	if !datainit.ValidID(id) {
		return datainit.Plan{}, ErrInvalid
	}
	var p datainit.Plan
	var body []byte
	var hash, app string
	var incarnation data.AppIncarnationID
	var database data.DatabaseID
	err := q.QueryRowContext(ctx, "SELECT app,app_id,database_id,canonical,content_hash FROM plans WHERE id=? AND kind=?",
		id, initializationPlanKind).Scan(&app, &incarnation, &database, &body, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	if len(body) > datainit.PlanLimit || digest(body) != hash || json.Unmarshal(body, &p) != nil || p.ID != id || p.Request.App != app || p.Database.IncarnationID != incarnation || p.Database.DatabaseID != database || !p.Valid() {
		return p, &IntegrityError{}
	}
	canonical, err := json.Marshal(p)
	if err != nil || !bytes.Equal(canonical, body) {
		return p, &IntegrityError{}
	}
	return p, nil
}

func (s *Store) InitializationCandidate(ctx context.Context, app, planID string) (WriterSchema, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WriterSchema{}, err
	}
	defer func() { _ = tx.Rollback() }()
	_, desired, err := loadPlan(ctx, tx, planID)
	if err != nil || string(desired.Name) != app || len(desired.Databases) == 0 {
		return WriterSchema{}, ErrConflict
	}
	var id data.AppIncarnationID
	if err := tx.QueryRowContext(ctx, "SELECT id FROM apps WHERE name=? AND retired_at IS NULL", app).Scan(&id); err != nil {
		return WriterSchema{}, err
	}
	if err := untouchedInitialization(ctx, tx, app, id); err != nil {
		return WriterSchema{}, err
	}
	result, err := candidateSchema(ctx, tx, s, id, desired, true)
	if err != nil {
		return WriterSchema{}, err
	}
	return result, tx.Commit()
}

func untouchedInitialization(ctx context.Context, q catalogQuery, app string, id data.AppIncarnationID) error {
	var blocked bool
	err := q.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM apps WHERE id=? AND name=? AND retired_at IS NULL
		AND current_release_id IS NULL AND writer_start_operation_id IS NULL)
		OR EXISTS (SELECT 1 FROM databases WHERE app_id=? AND writer_attempted)
		OR EXISTS (SELECT 1 FROM operations WHERE (app=? OR app='') AND kind NOT IN ('data_init_apply','restore_test','credential_activation')
		  AND state NOT IN ('succeeded','failed','rolled_back','recovery_required'))`, id, app, id, app).Scan(&blocked)
	if err != nil {
		return err
	}
	if blocked {
		return ErrConflict
	}
	return nil
}

func (s *Store) ReadInitOperation(ctx context.Context, planID string) (datainit.Operation, bool, error) {
	return readInitOperation(ctx, s.db, planID)
}

func readInitOperation(ctx context.Context, q catalogQuery, planID string) (datainit.Operation, bool, error) {
	op := datainit.Operation{PlanID: planID}
	err := q.QueryRowContext(ctx, `SELECT id,effect_fence_id,effect_state FROM operations
		WHERE kind=? AND secret_ref=? AND effect_state IS NOT NULL`, ops.DataInitApply, planID).
		Scan(&op.ID, &op.Fence, &op.State)
	if errors.Is(err, sql.ErrNoRows) {
		return op, false, nil
	}
	return op, err == nil, err
}

func (s *Store) ClaimInitialization(ctx context.Context, p datainit.Plan) (datainit.Operation, error) {
	if !p.Valid() {
		return datainit.Operation{}, ErrInvalid
	}
	var op datainit.Operation
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var err error
		op, err = claimInitializationTx(ctx, tx, p)
		return err
	})
	return op, err
}

func claimInitializationTx(ctx context.Context, tx *sql.Tx, p datainit.Plan) (datainit.Operation, error) {
	var op datainit.Operation
	if _, exists, err := readInitOperation(ctx, tx, p.ID); exists || err != nil {
		return op, errors.Join(ErrConflict, err)
	}
	saved, err := readInitPlan(ctx, tx, p.ID)
	if err != nil || saved.ID != p.ID {
		return op, errors.Join(ErrConflict, err)
	}
	if err := untouchedInitialization(ctx, tx, p.Request.App, p.Database.IncarnationID); err != nil {
		return op, err
	}
	record, err := readSQLiteDatabase(ctx, tx, p.Database.DatabaseID)
	if err != nil || record.database != p.Database || record.replica.EpochID != p.ReplicaEpoch ||
		strings.TrimSuffix(record.replica.RemotePrefix, "/") != p.RemotePrefix || record.fence != nil {
		return op, errors.Join(ErrConflict, err)
	}
	var initialized bool
	if err := tx.QueryRowContext(ctx, "SELECT initialized_by IS NOT NULL FROM databases WHERE id=?", p.Database.DatabaseID).Scan(&initialized); err != nil || initialized {
		return op, errors.Join(ErrConflict, err)
	}
	var count int
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(max(id),''),count(*) FROM operations
		WHERE kind=? AND secret_ref=? AND state=? AND app_id=? AND requester=?`,
		ops.DataInitApply, p.ID, ops.Preflight, p.Database.IncarnationID, p.Requester.String()).Scan(&op.ID, &count)
	if err != nil || count != 1 {
		return op, errors.Join(ErrConflict, err)
	}
	fence, err := holdDataFenceTx(ctx, tx, p.Database.DatabaseID, op.ID)
	if err != nil {
		return op, err
	}
	op.PlanID, op.Fence, op.State = p.ID, fence.ID, "intent"
	if _, err := tx.ExecContext(ctx, "UPDATE operations SET effect_fence_id=?,effect_state=? WHERE id=?", op.Fence, op.State, op.ID); err != nil {
		return op, err
	}
	return op, appendInitStep(ctx, tx, op.ID, op.State)
}

func (s *Store) SetInitState(ctx context.Context, op datainit.Operation, next string) (datainit.Operation, error) {
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		current, exists, err := readInitOperation(ctx, tx, op.PlanID)
		if err != nil || !exists || current.ID != op.ID || current.Fence != op.Fence {
			return errors.Join(ErrConflict, err)
		}
		if current.State == next {
			return nil
		}
		if !validInitTransition(current.State, next) {
			return ErrConflict
		}
		if next == "succeeded" || next == "not_initialized" {
			if err := settleInitialization(ctx, tx, current, next); err != nil {
				return err
			}
		}
		return setInitializationStep(ctx, tx, current.ID, next)
	})
	if err == nil {
		op.State = next
	}
	return op, err
}

func validInitTransition(from, to string) bool {
	if from == "succeeded" || from == "not_initialized" {
		return false
	}
	if to == "not_initialized" {
		return true
	}
	if to == "succeeded" {
		return from == "mutation_intent" || from == "mutation_completed"
	}
	return from == "intent" && to == "quiesced" ||
		from == "quiesced" && to == "restore_point_intent" ||
		from == "restore_point_verified" && to == "mutation_intent" ||
		from == "mutation_intent" && to == "mutation_completed"
}

func settleInitialization(ctx context.Context, tx *sql.Tx, op datainit.Operation, state string) error {
	var initialized any
	if state == "succeeded" {
		if _, err := readInitRestorePoint(ctx, tx, op); err != nil {
			return err
		}
		initialized = op.ID
	}
	result, err := tx.ExecContext(ctx, `UPDATE databases SET initialized_by=?,fence_id=NULL,fence_owner=NULL
		WHERE fence_id=? AND fence_owner=? AND initialized_by IS NULL AND writer_attempted=0`, initialized, op.Fence, op.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func setInitializationStep(ctx context.Context, tx *sql.Tx, id, state string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE operations SET effect_state=? WHERE id=?", state, id); err != nil {
		return err
	}
	return appendInitStep(ctx, tx, id, state)
}

func appendInitStep(ctx context.Context, tx *sql.Tx, id, state string) error {
	body, err := json.Marshal(ops.StepPayload{Step: "init_" + state, Outcome: "completed"})
	if err != nil {
		return err
	}
	_, err = appendEvent(ctx, tx, id, ops.Event{Kind: "step", Payload: body})
	return err
}

func (s *Store) SaveInitRestorePoint(ctx context.Context, op datainit.Operation, point datainit.VerifiedRestorePoint) error {
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return saveInitRestorePoint(ctx, tx, op, point)
	})
}

func saveInitRestorePoint(ctx context.Context, tx *sql.Tx, op datainit.Operation, point datainit.VerifiedRestorePoint) error {
	p, err := readInitPlan(ctx, tx, op.PlanID)
	if err != nil || !point.Admits(p, time.Now().UTC()) || point.Receipt.OperationID != op.ID+"-empty-verify" {
		return errors.Join(ErrInvalid, err)
	}
	current, exists, err := readInitOperation(ctx, tx, op.PlanID)
	if err != nil || !exists || current.ID != op.ID || current.Fence != op.Fence || current.State != "restore_point_intent" {
		return errors.Join(ErrConflict, err)
	}
	source := point.Receipt.Source.Snapshot
	recorded := data.SQLiteRestorePoint{ID: point.PointID, BindingID: p.Database.ReplicaBindingID, EpochID: p.ReplicaEpoch,
		Kind: data.RestorePointSnapshot, RecordedAt: point.Receipt.ObservedAt,
		Schema: data.SQLiteSchemaObservation{State: data.VerifiedEmpty, DatabaseID: p.Database.DatabaseID, ObservedAt: point.Receipt.ObservedAt,
			Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256},
		Snapshot: &data.RestoreSnapshotPoint{ObjectKey: source.ObjectKey, SHA256: source.SHA256, Size: source.Size}}
	if err := saveRestorePointTx(ctx, tx, recorded, &emptyPointAdmission{operation: op.ID, fence: op.Fence}); err != nil {
		return err
	}
	body, err := json.Marshal(point)
	if err != nil || len(body) > 16<<10 {
		return ErrInvalid
	}
	if _, err := tx.ExecContext(ctx, "UPDATE backup_points SET initialization_operation_id=?,initialization_receipt=? WHERE id=?",
		op.ID, body, point.PointID); err != nil {
		return err
	}
	return setInitializationStep(ctx, tx, op.ID, "restore_point_verified")
}

func (s *Store) LoadInitRestorePoint(ctx context.Context, op datainit.Operation) (datainit.VerifiedRestorePoint, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return datainit.VerifiedRestorePoint{}, err
	}
	defer func() { _ = tx.Rollback() }()
	point, err := readInitRestorePoint(ctx, tx, op)
	if err != nil {
		return point, err
	}
	return point, tx.Commit()
}

func readInitRestorePoint(ctx context.Context, tx *sql.Tx, op datainit.Operation) (datainit.VerifiedRestorePoint, error) {
	var point datainit.VerifiedRestorePoint
	var body []byte
	if err := tx.QueryRowContext(ctx, "SELECT initialization_receipt FROM backup_points WHERE initialization_operation_id=?",
		op.ID).Scan(&body); err != nil {
		return point, err
	}
	p, err := readInitPlan(ctx, tx, op.PlanID)
	if err != nil || !decodePointRecord(body, &point) || point.Receipt.OperationID != op.ID+"-empty-verify" || !point.Admits(p, point.Receipt.ObservedAt) {
		return point, &IntegrityError{}
	}
	row, err := readSQLitePointRow(ctx, tx, point.PointID)
	if err != nil || row.database != p.Database.DatabaseID || row.binding != p.Database.ReplicaBindingID || row.epoch != p.ReplicaEpoch {
		return point, &IntegrityError{}
	}
	source, err := decodeSQLiteOrigin(row, p.RemotePrefix)
	if err != nil || !sqliteStatusMatchesPoint(point.Receipt, sqlitePointSelection{point: source}) || !source.RecordedAt.Equal(point.Receipt.ObservedAt) {
		return point, &IntegrityError{}
	}
	return point, nil
}

func (s *Store) InitializationRecoveryJobs(ctx context.Context) ([]ops.Operation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT o.id,COALESCE(o.plan_id,''),o.requester,o.idempotency_key,o.state,
		o.created_at,o.updated_at,o.kind,o.app,o.secret_ref,o.recovery_of
		FROM operations o JOIN databases d ON d.fence_owner=o.id AND d.fence_id=o.effect_fence_id
		WHERE o.kind=? AND o.state IN ('recovery_required','failed') ORDER BY o.id`, ops.DataInitApply)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []ops.Operation{}
	for rows.Next() {
		operation, err := scanOperation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, operation)
	}
	return out, rows.Err()
}
