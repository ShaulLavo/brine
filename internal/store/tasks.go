package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/nativecapture"
	"github.com/ShaulLavo/brine/internal/ops"
)

// CompleteTask commits the bounded typed outcome, terminal state and state event
// atomically. A concurrent or restarted executor cannot overwrite the winner.
func (s *Store) CompleteTask(ctx context.Context, id string, state ops.State, outcome ops.TaskOutcome) error {
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := refuseGenericSQLiteCompletion(ctx, tx, id, state); err != nil {
		return err
	}
	if err := completeTaskTx(ctx, tx, id, state, outcome); err != nil {
		return err
	}

	return tx.Commit()
}

// refuseGenericSQLiteCompletion keeps SQLite preparation success and failure on
// their joined protected paths. Generic completion may only mark recovery.
func refuseGenericSQLiteCompletion(ctx context.Context, tx *sql.Tx, id string, state ops.State) error {
	var kind ops.Kind
	if err := tx.QueryRowContext(ctx, "SELECT kind FROM operations WHERE id=?", id).Scan(&kind); err != nil {
		return err
	}
	if (isSQLiteTaskKind(kind) || isSQLiteRetireKind(kind) || kind == ops.SQLiteMigrate || kind == ops.SQLiteChangeResolve) && state != ops.RecoveryRequired {
		return ErrConflict
	}
	return nil
}

func completeTaskTx(ctx context.Context, tx *sql.Tx, id string, state ops.State, outcome ops.TaskOutcome) error {
	op, err := scanOperation(tx.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
	if err != nil {
		return err
	}
	if op.Kind == ops.NativeBackupResolve && op.State == ops.Succeeded && state == ops.Succeeded {
		receipt, decodeErr := nativecapture.DecodeBackupResolutionReceipt(outcome.Receipt)
		var stored []byte
		canonical, marshalErr := json.Marshal(outcome)
		readErr := tx.QueryRowContext(ctx, "SELECT canonical FROM operation_outcomes WHERE operation_id=?", op.ID).Scan(&stored)
		if decodeErr == nil && receipt.Outcome == "released" && marshalErr == nil && readErr == nil && bytes.Equal(canonical, stored) {
			return nil
		}
	}
	if op.State != ops.Preflight || !ops.CanTransitionFor(op.Kind, op.State, state) {
		return &ops.StateConflictError{Current: op.State}
	}
	op.State = state
	canonical, err := json.Marshal(outcome)
	if err != nil || len(canonical) > ops.MaxTaskOutcomeBytes || !outcome.Valid(op) {
		return ErrInvalid
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO operation_outcomes VALUES(?,?)", id, canonical); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE operations SET state=?,updated_at=? WHERE id=?", state, timestamp(), id); err != nil {
		return err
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
	if op.Kind == ops.SQLiteMigrate || op.Kind == ops.SQLiteChangeResolve {
		return readSQLiteChangeOutcomeTx(ctx, tx, id)
	}
	if isSQLiteRetireKind(op.Kind) {
		in, err := readSQLiteRetireInput(ctx, tx, op)
		if err != nil {
			return nil, err
		}
		return readSQLiteRetireOutcome(ctx, tx, op, in)
	}
	var canonical []byte
	err = tx.QueryRowContext(ctx, "SELECT canonical FROM operation_outcomes WHERE operation_id=?", id).Scan(&canonical)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	outcome, err := ops.DecodeTaskOutcome(op, canonical)
	if err != nil {
		return nil, &IntegrityError{}
	}
	return &outcome, nil
}
