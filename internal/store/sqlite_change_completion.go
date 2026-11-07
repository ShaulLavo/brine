package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

// SQLiteChangeCompletionAccess contains selectors, never authorization values.
type SQLiteChangeCompletionAccess struct {
	EpochAccessID           string
	SourceCredentialVersion uint64
}

func (j *SQLiteChangeJournal) Complete(ctx context.Context, next data.ReplicaBinding, access SQLiteChangeCompletionAccess) (sqliteswap.Receipt, error) {
	return j.finish(ctx, sqliteswap.Completed, next, access)
}
func (j *SQLiteChangeJournal) Abandon(ctx context.Context) (sqliteswap.Receipt, error) {
	return j.finish(ctx, sqliteswap.Abandoned, data.ReplicaBinding{}, SQLiteChangeCompletionAccess{})
}
func (j *SQLiteChangeJournal) finish(ctx context.Context, stage sqliteswap.Stage, next data.ReplicaBinding, access SQLiteChangeCompletionAccess) (sqliteswap.Receipt, error) {
	if !j.held.live(j.store) {
		return sqliteswap.Receipt{}, ErrConflict
	}
	o, err := j.held.check(ctx, stage)
	if err != nil {
		return sqliteswap.Receipt{}, err
	}
	tx, cancel, err := j.store.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return sqliteswap.Receipt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	state, err := j.appendable(ctx, tx, stage)
	if err != nil {
		return sqliteswap.Receipt{}, err
	}
	receipt, err := j.finishTx(ctx, tx, state, o, stage, next, access)
	if err != nil {
		return receipt, err
	}
	return receipt, j.held.commit(ctx, tx, stage, o)
}
func (j *SQLiteChangeJournal) finishTx(ctx context.Context, tx *sql.Tx, state SQLiteChangeState, o SQLiteChangeObservation, stage sqliteswap.Stage, next data.ReplicaBinding, access SQLiteChangeCompletionAccess) (sqliteswap.Receipt, error) {
	a, m := state.Attempt, state.Manifest
	op, _, err := readSQLiteChangeOperation(ctx, tx, j.held.operation)
	if err != nil {
		return sqliteswap.Receipt{}, err
	}
	now := j.store.changeNow()
	authorizationSHA := ""
	recoverUntil := a.ClaimedAt.Add(time.Duration(m.Bounds.RecoveryWindowSeconds) * time.Second)
	if stage == sqliteswap.Completed {
		deadline := now.Add(time.Duration(m.Bounds.RecoveryWindowSeconds) * time.Second)
		if deadline.After(recoverUntil) {
			recoverUntil = deadline
		}
		auth, err := j.admitCompletion(ctx, tx, state, o, next, access, recoverUntil, now)
		if err != nil {
			return sqliteswap.Receipt{}, err
		}
		authorizationSHA, err = insertSQLiteChangeCompletionAuthorization(ctx, tx, auth)
		if err != nil {
			return sqliteswap.Receipt{}, err
		}
	}
	if stage == sqliteswap.Abandoned && (!o.ConstructionAbsent || sqliteswap.Classify(o.Layout, o.Locations) != sqliteswap.OriginalLive) {
		return sqliteswap.Receipt{}, ErrConflict
	}
	e, err := settleSQLiteChangeEvent(ctx, tx, state, o, stage, now)
	if err != nil {
		return sqliteswap.Receipt{}, err
	}
	if err = insertSQLiteChangeEvent(ctx, tx, a, e); err != nil {
		return sqliteswap.Receipt{}, err
	}
	receipt := sqliteswap.Receipt{AuthorizationSHA256: authorizationSHA, AttemptOperationID: a.OperationID, OperationID: op.ID, InputSHA256: op.SecretRef, PlanID: a.PlanID, Outcome: stage, EventSHA256: e.SHA256(), RecoverUntil: recoverUntil, CompletedAt: now}
	raw, err := sqliteswap.EncodeReceipt(receipt)
	if err != nil {
		return receipt, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_completions VALUES(?,?,?,?)", a.OperationID, op.ID, stage, raw); err != nil {
		return receipt, err
	}
	if stage == sqliteswap.Completed {
		if err = j.activateEpoch(ctx, tx, state, o, next, access.EpochAccessID); err != nil {
			return receipt, err
		}
	}
	if err = completeTaskTx(ctx, tx, op.ID, ops.Succeeded, ops.TaskOutcome{Receipt: raw}); err != nil {
		return receipt, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_consumer_completions VALUES(?,?,?)", a.PreparationID, a.OperationID, a.FenceID); err != nil {
		return receipt, err
	}
	released, err := tx.ExecContext(ctx, "UPDATE data_fences SET state='released' WHERE id=? AND operation_id=? AND database_id=? AND state='held'", a.FenceID, a.FenceOwnerOpID, m.Facts.DatabaseID)
	if err != nil {
		return receipt, err
	}
	count, err := released.RowsAffected()
	if err != nil || count != 1 {
		return receipt, errors.Join(ErrConflict, err)
	}
	return receipt, nil
}
func readSQLiteChangeCompletion(ctx context.Context, q dataQuerier, state *SQLiteChangeState) error {
	if err := readSQLiteChangeCompletionEvidence(ctx, q, state); err != nil {
		return err
	}
	if state.Completion != nil && state.Completion.Outcome == sqliteswap.Completed {
		return checkSQLiteChangeActivation(ctx, q, *state)
	}
	return nil
}
func readSQLiteChangeCompletionEvidence(ctx context.Context, q dataQuerier, state *SQLiteChangeState) error {
	var operation string
	var outcome sqliteswap.Stage
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT completing_operation_id,outcome,canonical FROM data_sqlite_change_completions WHERE attempt_operation_id=?", state.Attempt.OperationID).Scan(&operation, &outcome, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		if state.Events[len(state.Events)-1].Terminal() {
			return &IntegrityError{}
		}
		return nil
	}
	if err != nil {
		return err
	}
	r, err := sqliteswap.DecodeReceipt(raw)
	last := state.Events[len(state.Events)-1]
	if err != nil || r.AttemptOperationID != state.Attempt.OperationID || r.OperationID != operation || r.Outcome != outcome || r.PlanID != state.Attempt.PlanID || r.EventSHA256 != last.SHA256() || r.Outcome != last.Stage() || r.NoEffect {
		return &IntegrityError{}
	}
	op, in, err := readSQLiteChangeOperation(ctx, q, operation)
	if err != nil || op.State != ops.Succeeded || r.InputSHA256 != op.SecretRef || in.PlanID != r.PlanID {
		return errors.Join(&IntegrityError{}, err)
	}
	if op.ID != state.Attempt.OperationID {
		if err = checkSQLiteChangeResolver(ctx, q, op, in, state.Attempt.OperationID); err != nil {
			return err
		}
	}
	var stored []byte
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM operation_outcomes WHERE operation_id=?", op.ID).Scan(&stored); err != nil {
		return err
	}
	result, err := ops.DecodeTaskOutcome(op, stored)
	if err != nil || !bytes.Equal(result.Receipt, raw) {
		return &IntegrityError{}
	}
	var done int
	err = q.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_consumer_completions WHERE preparation_id=? AND operation_id=? AND fence_id=?", state.Attempt.PreparationID, state.Attempt.OperationID, state.Attempt.FenceID).Scan(&done)
	if err != nil || done != 1 {
		return errors.Join(&IntegrityError{}, err)
	}
	if outcome == sqliteswap.Completed {
		if err = checkSQLiteChangeCompletionAuthorization(ctx, q, *state, r); err != nil {
			return err
		}
	}
	state.Completion = &r
	return nil
}

func checkSQLiteChangeResolver(ctx context.Context, q dataQuerier, op ops.Operation, in sqliteswap.Input, original string) error {
	previous, prior, err := readSQLiteChangeOperation(ctx, q, original)
	if err != nil || previous.State != ops.RecoveryRequired || previous.Kind != ops.SQLiteMigrate || op.Kind != ops.SQLiteChangeResolve || op.Requester != previous.Requester || op.App != previous.App || op.RecoveryOf != previous.ID || in.OriginalOperationID != previous.ID || in.PlanID != prior.PlanID {
		return errors.Join(ErrConflict, err)
	}
	var count int
	err = q.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_change_resolutions WHERE operation_id=? AND original_operation_id=? AND disposition=? AND input_id=?", op.ID, original, in.Disposition, op.SecretRef).Scan(&count)
	if err != nil || count != 1 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func (j *SQLiteChangeJournal) ClaimResolution(ctx context.Context) error {
	g := j.held
	if !g.live(j.store) || g.operation == g.attempt {
		return ErrConflict
	}
	observation, err := g.check(ctx, sqliteswap.Claimed)
	if err != nil {
		return err
	}
	tx, cancel, err := j.store.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	op, in, err := readSQLiteChangeOperation(ctx, tx, g.operation)
	if err != nil || op.State != ops.Preflight || op.Kind != ops.SQLiteChangeResolve {
		return errors.Join(ErrConflict, err)
	}
	original, prior, err := readSQLiteChangeOperation(ctx, tx, g.attempt)
	if err != nil || original.State != ops.RecoveryRequired || original.Requester != op.Requester || original.App != op.App || prior.PlanID != in.PlanID || op.RecoveryOf != original.ID {
		return errors.Join(ErrConflict, err)
	}
	state, readErr := readSQLiteChangeAttempt(ctx, tx, g.attempt)
	if readErr != nil || state.Source != observation.Source || state.Candidate != nil && !sameChangeCandidate(state.Candidate, observation.Candidate) {
		return errors.Join(ErrConflict, readErr)
	}
	if observation.Construction != nil && joinSQLiteConstruction(state, *observation.Construction, g.filename) != nil {
		return ErrConflict
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_resolutions VALUES(?,?,?,?) ON CONFLICT(operation_id) DO NOTHING", op.ID, original.ID, in.Disposition, op.SecretRef); err != nil {
		return err
	}
	if err = checkSQLiteChangeResolver(ctx, tx, op, in, g.attempt); err != nil {
		return err
	}
	return g.commit(ctx, tx, sqliteswap.Claimed, observation)
}

func (j *SQLiteChangeJournal) ResolveSettled(ctx context.Context) (sqliteswap.Receipt, error) {
	g := j.held
	if !g.live(j.store) || g.operation == g.attempt {
		return sqliteswap.Receipt{}, ErrConflict
	}
	observation, err := g.check(ctx, sqliteswap.Claimed)
	if err != nil {
		return sqliteswap.Receipt{}, err
	}
	tx, cancel, err := j.store.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return sqliteswap.Receipt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	op, in, err := readSQLiteChangeOperation(ctx, tx, g.operation)
	if err != nil || op.State != ops.Preflight {
		return sqliteswap.Receipt{}, errors.Join(ErrConflict, err)
	}
	if err = checkSQLiteChangeResolver(ctx, tx, op, in, g.attempt); err != nil {
		return sqliteswap.Receipt{}, err
	}
	state, err := readSQLiteChangeAttempt(ctx, tx, g.attempt)
	if err != nil || state.Completion == nil {
		return sqliteswap.Receipt{}, errors.Join(ErrConflict, err)
	}
	receipt := *state.Completion
	receipt.OperationID, receipt.InputSHA256, receipt.CompletedAt, receipt.NoEffect = op.ID, op.SecretRef, j.store.changeNow(), true
	raw, err := sqliteswap.EncodeReceipt(receipt)
	if err != nil {
		return receipt, err
	}
	if err = completeTaskTx(ctx, tx, op.ID, ops.Succeeded, ops.TaskOutcome{Receipt: raw}); err != nil {
		return receipt, err
	}
	return receipt, g.commit(ctx, tx, sqliteswap.Claimed, observation)
}
