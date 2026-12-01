package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

const sqliteAbandonStopPlanKind = "sqlite_abandon_stop"

func sqliteAbandonStopKey(opID string) string { return sqliteAbandonStopPlanKind + ":" + opID }

// ClaimAbandon records an abandonment's stop intent before any stop. It joins
// the real preflight task and input, the terminal unconsumed predecessor
// without a stopped baseline, the current policy and the original held fence
// under this store's live guard. A replica stop needs its lifetime lock held.
func (j *SQLitePreparationJournal) ClaimAbandon(ctx context.Context, stop sqliteprep.AbandonStop, observation sqliteprep.HostObservation) error {
	guard := sqliteGuardOf(observation)
	if stop.Validate() != nil || !guard.live(j.store, stop.Input.DatabaseID) {
		return ErrConflict
	}
	if stop.StopReplica {
		if err := guard.requireRunningReplica(ctx); err != nil {
			return err
		}
	}
	err := j.store.withWrite(ctx, func(tx *sql.Tx) error {
		if err := claimSQLiteAbandonTx(ctx, tx, stop, guard); err != nil {
			return err
		}
		if !guard.live(j.store, stop.Input.DatabaseID) {
			return ErrConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	j.guard = guard
	return nil
}

func claimSQLiteAbandonTx(ctx context.Context, tx *sql.Tx, stop sqliteprep.AbandonStop, guard *SQLiteMutationGuard) error {
	now := sqliteNow()
	if stop.ClaimedAt.After(now) || now.Sub(stop.ClaimedAt) > claimWindow {
		return ErrConflict
	}
	op, in, err := readSQLiteOperation(ctx, tx, stop.Task)
	if err != nil || op.State != ops.Preflight || in != stop.Input {
		return errors.Join(ErrConflict, err)
	}
	if claimed, err := sqliteClaimed(ctx, tx, op); err != nil || claimed {
		return errors.Join(ErrConflict, err)
	}
	if pending, err := hasPendingSQLiteAbandonStop(ctx, tx, stop.Fence.ID, op.ID); err != nil || pending {
		return errors.Join(ErrConflict, err)
	}
	lineage, prev, err := readSQLiteLineage(ctx, tx, in.PreparationID)
	if err != nil {
		return errors.Join(ErrConflict, err)
	}
	intentDigest, err := sqliteprep.Fingerprint(prev.intent)
	if err != nil || intentDigest != stop.IntentSHA256 || !lineage.Terminal || !lineage.Unconsumed || prev.intent.Task.Requester != stop.Task.Requester || prev.intent.Fence != stop.Fence || prev.intent.Scope.DatabaseID != in.DatabaseID {
		return errors.Join(ErrConflict, err)
	}
	origins, err := sqliteprep.ResolveOrigins(lineage)
	if err != nil || origins.Baseline != nil {
		return errors.Join(sqliteRefuse(sqliteprep.StoppedSourceChanged), err)
	}
	c, err := readSQLiteCurrent(ctx, tx, in, now)
	if err != nil {
		return err
	}
	if err = guard.admitUnreleased(c, stop.Task.Kind); err != nil {
		return err
	}
	if c.scope.EmptyAllocation != nil {
		c.scope.EmptyAllocation.Location = prev.intent.Location
	}
	scope, err := sqliteTaskScope(c, stop.Task.Kind, &prev.intent.Scope, nil, now)
	if err != nil || !sqliteprep.SameSourceScope(prev.intent.Scope, scope) || c.held == nil || *c.held != stop.Fence || scope.PolicySHA256 != stop.PolicySHA256 {
		return errors.Join(ErrConflict, err)
	}
	raw, err := sqliteprep.Encode(stop)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
		VALUES(?,?,?,?,?,?,?)`, sqliteAbandonStopKey(op.ID), in.App, prev.intent.Scope.IncarnationID, in.DatabaseID, sqliteAbandonStopPlanKind, raw, digest(raw)); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE operations SET effect_state='abandon_stop',effect_fence_id=? WHERE id=? AND effect_state IS NULL", stop.Fence.ID, op.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func hasPendingSQLiteAbandonStop(ctx context.Context, q dataQuerier, fenceID data.FenceID, excludeOp string) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM operations
		WHERE kind=? AND effect_state='abandon_stop' AND effect_fence_id=? AND id<>? AND state NOT IN (?,?,?))`,
		ops.SQLitePrepareAbandon, fenceID, excludeOp, ops.Succeeded, ops.Failed, ops.RecoveryRequired).Scan(&pending)
	return pending, err
}

func sqliteAbandonStopped(ctx context.Context, q dataQuerier, op ops.Operation) (bool, error) {
	task, in, err := readSQLiteTask(ctx, q, op)
	if err != nil {
		return false, err
	}
	stop, err := readSQLiteAbandonStop(ctx, q, task, in)
	return stop != nil, err
}

// readSQLiteAbandonStop returns the task's stop intent, if any, revalidated
// against its columns, real task, input, predecessor intent and fence.
func readSQLiteAbandonStop(ctx context.Context, q dataQuerier, task sqliteprep.Task, in sqliteprep.Input) (*sqliteprep.AbandonStop, error) {
	var raw []byte
	var hash string
	err := q.QueryRowContext(ctx, "SELECT canonical,content_hash FROM plans WHERE id=? AND kind=?", sqliteAbandonStopKey(task.OperationID), sqliteAbandonStopPlanKind).Scan(&raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if digest(raw) != hash {
		return nil, &IntegrityError{}
	}
	stop, err := sqliteprep.DecodeAbandonStop(raw)
	if err != nil || stop.Task != task || stop.Input != in {
		return nil, &IntegrityError{}
	}
	rec, _, databaseID, err := readSQLitePrepRecord(ctx, q, in.PreparationID)
	if err != nil || databaseID != in.DatabaseID || rec.Intent.Fence != stop.Fence || rec.Intent.Task.Requester != task.Requester {
		return nil, errors.Join(&IntegrityError{}, err)
	}
	intentDigest, err := sqliteprep.Fingerprint(rec.Intent)
	if err != nil || intentDigest != stop.IntentSHA256 {
		return nil, &IntegrityError{}
	}
	return &stop, nil
}

// checkSQLiteAbandonStop joins completion with the task's own stop intent:
// both absent, or the identical record under an unchanged current policy.
func checkSQLiteAbandonStop(ctx context.Context, tx *sql.Tx, task sqliteprep.Task, in sqliteprep.Input, observed *sqliteprep.AbandonStop, policy string) error {
	stop, err := readSQLiteAbandonStop(ctx, tx, task, in)
	if err != nil {
		return errors.Join(sqliteRefuse(sqliteprep.InvalidEvidence), err)
	}
	if stop == nil || observed == nil {
		if stop != nil || observed != nil {
			return sqliteRefuse(sqliteprep.InvalidEvidence)
		}
		return nil
	}
	if !sqliteSameJSON(*stop, *observed) || stop.PolicySHA256 != policy {
		return sqliteRefuse(sqliteprep.InvalidEvidence)
	}
	return nil
}
