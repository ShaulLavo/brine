package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
)

// CompleteTask commits the bounded typed outcome, terminal state and state event
// atomically. A concurrent or restarted executor cannot overwrite the winner.
func (s *Store) CompleteTask(ctx context.Context, id string, state ops.State, outcome ops.TaskOutcome) error {
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		if err := refuseGenericSQLiteCompletion(ctx, tx, id, state); err != nil {
			return err
		}
		return completeTaskTx(ctx, tx, id, state, outcome)
	})
}

// refuseGenericSQLiteCompletion keeps SQLite preparation and retirement tasks
// on their joined protected paths. Generic completion may only mark recovery
// for SQLite preparation tasks; SQLite retirement requires MarkSQLiteRetireRecovery
// so effect_state is recorded atomically alongside the terminal outcome.
func refuseGenericSQLiteCompletion(ctx context.Context, tx *sql.Tx, id string, state ops.State) error {
	var kind ops.Kind
	if err := tx.QueryRowContext(ctx, "SELECT kind FROM operations WHERE id=?", id).Scan(&kind); err != nil {
		return err
	}
	if isSQLiteRetireKind(kind) {
		return ErrConflict
	}
	if isSQLiteTaskKind(kind) && state != ops.RecoveryRequired {
		return ErrConflict
	}
	return nil
}

func completeTaskTx(ctx context.Context, tx *sql.Tx, id string, state ops.State, outcome ops.TaskOutcome) error {
	return completeTaskFromStateTx(ctx, tx, id, ops.Preflight, state, outcome)
}

func completeTaskFromStateTx(ctx context.Context, tx *sql.Tx, id string, expected, state ops.State, outcome ops.TaskOutcome) error {
	op, err := scanOperation(tx.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
	if err != nil {
		return err
	}
	if op.State != expected || !ops.CanTransitionFor(op.Kind, op.State, state) {
		return &ops.StateConflictError{Current: op.State}
	}
	op.State = state
	canonical, err := json.Marshal(outcome)
	if err != nil || len(canonical) > ops.MaxTaskOutcomeBytes || !outcome.Valid(op) {
		return ErrInvalid
	}
	updated, err := tx.ExecContext(ctx, "UPDATE operations SET state=?,updated_at=?,outcome=? WHERE id=? AND state=? AND outcome IS NULL",
		state, timestamp(), canonical, id, expected)
	if err != nil {
		return err
	}
	count, err := updated.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrConflict
	}
	if _, err = appendEvent(ctx, tx, id, ops.Event{Kind: "state", State: state}); err != nil {
		return err
	}
	return nil
}

func (s *Store) ReadTaskOutcome(ctx context.Context, id string) (*ops.TaskOutcome, error) {
	// State and outcome belong to the same completion boundary. A read
	// transaction prevents a committed receipt being checked against stale state.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	op, err := scanOperation(tx.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
	if err != nil {
		return nil, err
	}
	if isSQLiteRetireKind(op.Kind) {
		in, err := readSQLiteRetireInput(ctx, tx, op)
		if err != nil {
			return nil, err
		}
		return readSQLiteRetireOutcome(ctx, tx, op, in)
	}
	var canonical []byte
	err = tx.QueryRowContext(ctx, "SELECT outcome FROM operations WHERE id=?", id).Scan(&canonical)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if canonical == nil {
		if op.Kind.IsTask() && op.State == ops.Succeeded {
			return nil, &IntegrityError{}
		}
		return nil, nil
	}
	outcome, err := ops.DecodeTaskOutcome(op, canonical)
	if err != nil {
		return nil, &IntegrityError{}
	}
	return &outcome, nil
}
