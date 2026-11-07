package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func (s *Store) ReadSQLiteChangeOutcome(ctx context.Context, id string) (*ops.TaskOutcome, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	outcome, err := readSQLiteChangeOutcomeTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	return outcome, tx.Commit()
}
func readSQLiteChangeOutcomeTx(ctx context.Context, tx *sql.Tx, id string) (*ops.TaskOutcome, error) {
	op, in, err := readSQLiteChangeOperation(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT canonical FROM operation_outcomes WHERE operation_id=?", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		if !op.State.IsTerminal() {
			return nil, nil
		}
		if err = checkSQLiteChangeLaunchFailure(ctx, tx, op); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	outcome, err := ops.DecodeTaskOutcome(op, raw)
	if err != nil {
		return nil, &IntegrityError{}
	}
	if op.State == ops.Succeeded {
		if err = checkSQLiteChangeSuccess(ctx, tx, op, in, outcome); err != nil {
			return nil, err
		}
	} else if err = checkSQLiteChangeSettlement(ctx, tx, op); err != nil {
		return nil, err
	}
	return &outcome, nil
}
func checkSQLiteChangeSuccess(ctx context.Context, q dataQuerier, op ops.Operation, in sqliteswap.Input, outcome ops.TaskOutcome) error {
	attempt := op.ID
	if op.Kind == ops.SQLiteChangeResolve {
		attempt = op.RecoveryOf
	}
	state, err := readSQLiteChangeAttempt(ctx, q, attempt)
	if err != nil || state.Completion == nil {
		return errors.Join(&IntegrityError{}, err)
	}
	receipt, err := sqliteswap.DecodeReceipt(outcome.Receipt)
	if err != nil || receipt.PlanID != in.PlanID || receipt.AttemptOperationID != attempt || receipt.OperationID != op.ID {
		return &IntegrityError{}
	}
	if !receipt.NoEffect && *state.Completion != receipt {
		return &IntegrityError{}
	}
	if receipt.NoEffect {
		if err = checkSQLiteChangeResolver(ctx, q, op, in, attempt); err != nil {
			return err
		}
		if receipt.Outcome != state.Completion.Outcome || receipt.EventSHA256 != state.Completion.EventSHA256 || !receipt.RecoverUntil.Equal(state.Completion.RecoverUntil) {
			return &IntegrityError{}
		}
	}
	return nil
}
func sqliteChangeClaimed(ctx context.Context, q dataQuerier, op ops.Operation) (bool, error) {
	query := "SELECT count(*) FROM data_sqlite_change_attempts WHERE operation_id=?"
	if op.Kind == ops.SQLiteChangeResolve {
		query = "SELECT count(*) FROM data_sqlite_change_resolutions WHERE operation_id=?"
	}
	var count int
	err := q.QueryRowContext(ctx, query, op.ID).Scan(&count)
	return count != 0, err
}
func checkSQLiteChangeSettlement(ctx context.Context, q dataQuerier, op ops.Operation) error {
	var code string
	if err := q.QueryRowContext(ctx, "SELECT code FROM data_sqlite_change_settlements WHERE operation_id=?", op.ID).Scan(&code); err != nil {
		return err
	}
	claimed, err := sqliteChangeClaimed(ctx, q, op)
	if err != nil || code == "" || op.State != ops.Failed && op.State != ops.RecoveryRequired || op.State == ops.Failed && claimed {
		return errors.Join(&IntegrityError{}, err)
	}
	return nil
}
func checkSQLiteChangeLaunchFailure(ctx context.Context, tx *sql.Tx, op ops.Operation) error {
	if op.State != ops.Failed {
		return &IntegrityError{}
	}
	claimed, err := sqliteChangeClaimed(ctx, tx, op)
	if err != nil || claimed {
		return errors.Join(&IntegrityError{}, err)
	}
	return checkSQLiteRetireLaunchEvents(ctx, tx, op)
}
func (s *Store) FailUnclaimedSQLiteChange(ctx context.Context, op ops.Operation, code string) error {
	return s.settleSQLiteChange(ctx, op, ops.Failed, code)
}
func (s *Store) MarkSQLiteChangeRecovery(ctx context.Context, op ops.Operation) error {
	return s.settleSQLiteChange(ctx, op, ops.RecoveryRequired, "effect_unknown")
}
func validSQLiteChangeRefusal(code string) bool {
	switch code {
	case "plan_stale", "prepared_point_expired", "prepared_point_consumed", "stopped_source_changed", "local_uncertainty", "invalid_evidence", "migration_bounds_required", "new_epoch_authorization_required", "insufficient_disk":
		return true
	default:
		return false
	}
}
func (s *Store) settleSQLiteChange(ctx context.Context, expected ops.Operation, state ops.State, code string) error {
	if state == ops.Failed && !validSQLiteChangeRefusal(code) || state != ops.Failed && state != ops.RecoveryRequired {
		return ErrInvalid
	}
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	op, _, err := readSQLiteChangeOperation(ctx, tx, expected.ID)
	if err != nil || op.Kind != expected.Kind || op.App != expected.App || op.SecretRef != expected.SecretRef || op.Requester != expected.Requester || op.RecoveryOf != expected.RecoveryOf || op.IdempotencyKey != expected.IdempotencyKey || op.State != ops.Preflight {
		return errors.Join(ErrConflict, err)
	}
	claimed, err := sqliteChangeClaimed(ctx, tx, op)
	if err != nil || state == ops.Failed && claimed {
		return errors.Join(ErrConflict, err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_settlements VALUES(?,?)", op.ID, code); err != nil {
		return err
	}
	failure := result.RecoveryRequired
	if state == ops.Failed {
		failure = result.Conflict
	}
	if err = completeTaskTx(ctx, tx, op.ID, state, ops.TaskOutcome{Error: failure}); err != nil {
		return err
	}
	return tx.Commit()
}

func findSQLiteChangeAcceptance(ctx context.Context, q dataQuerier, intent ops.Intent, requester string) (ops.Operation, bool, error) {
	prior, err := scanOperation(q.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE kind='sqlite_migrate' AND secret_ref=? AND state<>'failed'", intent.SecretRef))
	if errors.Is(err, ErrNotFound) {
		return ops.Operation{}, false, nil
	}
	if err != nil {
		return prior, false, err
	}
	if prior.Requester != requester || prior.App != intent.App {
		return prior, false, ErrConflict
	}
	_, in, err := readSQLiteChangeOperation(ctx, q, prior.ID)
	if err != nil || in.PlanID == "" {
		return prior, false, errors.Join(ErrConflict, err)
	}
	return prior, true, nil
}
