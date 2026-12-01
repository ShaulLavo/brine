package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
)

type WriterStartState string

const (
	WriterStartNone    WriterStartState = "none"
	WriterStartPending WriterStartState = "pending"
	WriterStartInvalid WriterStartState = "invalid"
)

type WriterStartIntent struct {
	OperationID   string
	PlanID        PlanID
	IncarnationID data.AppIncarnationID
	DesiredHash   string
	Desired       policy.Desired
}

// WriterStartResolution distinguishes absent, pending and invalid intents.
// Pending is NOT permission. The read-only host adapter must also verify the
// operation's transient unit is active and freshly check the candidate schema.
// Invalid never permits fallback to a committed release.
type WriterStartResolution struct {
	State  WriterStartState
	Intent *WriterStartIntent
}

func (s *Store) BindWriterStart(ctx context.Context, operationID string, planID PlanID, incarnation data.AppIncarnationID, desiredHash string) (resultErr error) {
	if operationID == "" || len(operationID) > 256 || !data.ValidID(string(incarnation)) || !digestPattern.MatchString(desiredHash) {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return s.bindWriterStartTx(ctx, tx, operationID, planID, incarnation, desiredHash)
	})
}

func (s *Store) bindWriterStartTx(ctx context.Context, tx *sql.Tx, operationID string, planID PlanID, incarnation data.AppIncarnationID, desiredHash string) error {
	p, desired, err := loadPlan(ctx, tx, planID)
	if err != nil {
		return err
	}
	if p.Kind == plan.Conflict || p.DesiredHash != desiredHash {
		return ErrConflict
	}
	var operationPlan, state, opApp, appID string
	err = tx.QueryRowContext(ctx, "SELECT COALESCE(plan_id,''),state,app,COALESCE(app_id,'') FROM operations WHERE id=?", operationID).
		Scan(&operationPlan, &state, &opApp, &appID)
	if err != nil {
		return err
	}
	if operationPlan != planID || state != "starting" || opApp != p.App || appID != "" && appID != string(incarnation) {
		return ErrConflict
	}
	if appID == "" {
		bound, err := tx.ExecContext(ctx, "UPDATE operations SET app_id=? WHERE id=? AND app_id IS NULL", incarnation, operationID)
		if err != nil {
			return err
		}
		if n, err := bound.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrConflict, err)
		}
	}
	schema, err := candidateWriterSchema(ctx, tx, s, incarnation, desired)
	if err != nil {
		return err
	}
	if !writerMountsMatch(p.DataMounts, schema.Bindings) {
		return ErrConflict
	}
	var existing sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT writer_start_operation_id FROM apps WHERE id=? AND retired_at IS NULL", incarnation).Scan(&existing); err != nil {
		return err
	}
	if existing.Valid {
		if existing.String != operationID {
			return ErrConflict
		}
		return nil
	}
	_, err = tx.ExecContext(ctx, "UPDATE apps SET writer_start_operation_id=? WHERE id=?", operationID, incarnation)
	return err
}

func writerMountsMatch(mounts []data.Mount, bindings []data.SQLiteDatabaseBinding) bool {
	if len(mounts) != len(bindings) {
		return false
	}
	seen := map[data.DatabaseID]bool{}
	for _, mount := range mounts {
		if seen[mount.Database.DatabaseID] {
			return false
		}
		seen[mount.Database.DatabaseID] = true
		found := false
		for _, binding := range bindings {
			if mount.Database == binding && mount.BindingID == binding.ReplicaBindingID && mount.ContainerPath == binding.MountPath && mount.HostPath == filepath.Join(string(binding.Root), binding.RelativeDirectory) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}
func (s *Store) ClearWriterStart(ctx context.Context, operationID string) error {
	if operationID == "" || len(operationID) > 256 {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE apps SET writer_start_operation_id=NULL WHERE writer_start_operation_id=?", operationID)
		return err
	})
}
func (s *Store) ReadWriterStart(ctx context.Context, incarnation data.AppIncarnationID) (_ WriterStartResolution, resultErr error) {
	if !data.ValidID(string(incarnation)) {
		return WriterStartResolution{State: WriterStartInvalid}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WriterStartResolution{State: WriterStartInvalid}, err
	}
	defer rollbackOnExit(tx, &resultErr)
	intent := WriterStartIntent{IncarnationID: incarnation}
	var state, appID string
	err = tx.QueryRowContext(ctx, `SELECT a.writer_start_operation_id,o.plan_id,o.state,COALESCE(o.app_id,'')
        FROM apps a JOIN operations o ON o.id=a.writer_start_operation_id
        WHERE a.id=? AND a.retired_at IS NULL`, incarnation).
		Scan(&intent.OperationID, &intent.PlanID, &state, &appID)
	if errors.Is(err, sql.ErrNoRows) {
		return WriterStartResolution{State: WriterStartNone}, tx.Commit()
	}
	invalid := WriterStartResolution{State: WriterStartInvalid, Intent: &intent}
	if err != nil {
		return invalid, err
	}
	if appID != string(incarnation) || (state != "starting" && state != "checking") {
		return invalid, tx.Commit()
	}
	p, d, err := loadPlan(ctx, tx, intent.PlanID)
	if err != nil {
		return invalid, err
	}
	if p.Kind == plan.Conflict || !digestPattern.MatchString(p.DesiredHash) {
		return invalid, &IntegrityError{}
	}
	intent.DesiredHash = p.DesiredHash
	schema, err := candidateWriterSchema(ctx, tx, s, incarnation, d)
	if err != nil {
		return invalid, err
	}
	if !writerMountsMatch(p.DataMounts, schema.Bindings) {
		return invalid, &IntegrityError{}
	}
	intent.Desired = d
	return WriterStartResolution{State: WriterStartPending, Intent: &intent}, tx.Commit()
}
