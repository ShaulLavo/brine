package jobs

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type sqliteChangeStore interface {
	ReadSQLiteChangeOutcome(context.Context, string) (*ops.TaskOutcome, error)
	FailUnclaimedSQLiteChange(context.Context, ops.Operation, string) error
	MarkSQLiteChangeRecovery(context.Context, ops.Operation) error
}

func isSQLiteChangeTask(k ops.Kind) bool {
	return k == ops.SQLiteMigrate || k == ops.SQLiteChangeResolve
}
func (r Runner) readSQLiteChangeResult(ctx context.Context, op ops.Operation) (*ops.TaskOutcome, error) {
	store, ok := r.Store.(sqliteChangeStore)
	if !ok {
		return nil, result.New(result.DependencyMissing, nil)
	}
	return store.ReadSQLiteChangeOutcome(ctx, op.ID)
}
func (r Runner) finishSQLiteChangeTask(ctx context.Context, original ops.Operation, receipt json.RawMessage, runErr error) error {
	journal, cancel := context.WithTimeout(context.WithoutCancel(ctx), JournalTimeout)
	defer cancel()
	store, ok := r.Store.(sqliteChangeStore)
	if !ok {
		return result.New(result.DependencyMissing, nil)
	}
	outcome, err := store.ReadSQLiteChangeOutcome(journal, original.ID)
	if err != nil {
		return errors.Join(runErr, err)
	}
	current, err := r.Store.GetOperation(journal, original.ID)
	if err != nil {
		return errors.Join(runErr, err)
	}
	if current.Kind != original.Kind || current.Requester != original.Requester || current.App != original.App || current.SecretRef != original.SecretRef || current.RecoveryOf != original.RecoveryOf || current.IdempotencyKey != original.IdempotencyKey {
		return result.New(result.Conflict, nil)
	}
	if current.State.IsTerminal() {
		return settledSQLiteTask(current, outcome, receipt, runErr)
	}
	if current.State != ops.Preflight || outcome != nil {
		return errors.Join(runErr, result.New(result.Conflict, nil))
	}
	if runErr == nil {
		runErr = result.New(result.InternalError, nil)
	}
	var refusal *sqliteswap.Refusal
	if errors.As(runErr, &refusal) && store.FailUnclaimedSQLiteChange(journal, current, refusal.Code) == nil {
		return runErr
	}
	return errors.Join(runErr, store.MarkSQLiteChangeRecovery(journal, current))
}
