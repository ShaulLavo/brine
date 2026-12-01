package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

// abandonObservationAge bounds the final local source observation of abandon.
const abandonObservationAge = time.Minute

// CompletePrepare commits the verified point, prepared event, canonical
// receipt, succeeded task and state event in one transaction while the
// store-minted guard and source hold from this task remain live.
func (j *SQLitePreparationJournal) CompletePrepare(ctx context.Context, h sqliteprep.History, p sqliteprep.PreparedPoint, held sqliteprep.StoppedSource) (sqliteprep.Receipt, error) {
	database := h.Intent.Scope.DatabaseID
	hold := sqliteHoldOf(held)
	if !hold.live(j.store, database) || hold.guard != j.guard || sqliteprep.ValidatePrepared(h, p) != nil {
		return sqliteprep.Receipt{}, ErrConflict
	}
	if err := j.checkHeldSource(ctx, held, database, p.Stopped); err != nil {
		return sqliteprep.Receipt{}, err
	}
	var receipt sqliteprep.Receipt
	err := j.store.withWrite(ctx, func(tx *sql.Tx) error {
		var err error
		receipt, err = completeSQLitePrepareTx(ctx, tx, h, p, j.guard)
		if err != nil {
			return err
		}
		return j.checkHeldSource(ctx, held, database, p.Stopped)
	})
	if err != nil {
		return sqliteprep.Receipt{}, err
	}
	return receipt, nil
}

func completeSQLitePrepareTx(ctx context.Context, tx *sql.Tx, h sqliteprep.History, p sqliteprep.PreparedPoint, guard *SQLiteMutationGuard) (sqliteprep.Receipt, error) {
	i := h.Intent
	prev, err := readSQLiteAppendable(ctx, tx, i)
	if err != nil {
		return sqliteprep.Receipt{}, err
	}
	if !sqliteSameJSON(prev.events, h.Events) {
		return sqliteprep.Receipt{}, ErrConflict
	}
	now := sqliteNow()
	if p.PreparedAt.After(now) || now.Sub(p.PreparedAt) > claimWindow {
		return sqliteprep.Receipt{}, ErrConflict
	}
	c, err := readSQLiteCurrent(ctx, tx, i.Input, now)
	if err != nil {
		return sqliteprep.Receipt{}, err
	}
	if err = guard.admitUnreleased(c, i.Task.Kind); err != nil {
		return sqliteprep.Receipt{}, err
	}
	if c.scope.EmptyAllocation != nil {
		c.scope.EmptyAllocation.Location = p.Stopped.Location
	}
	scope, err := sqliteTaskScope(c, i.Task.Kind, &i.Scope, nil, now)
	if err != nil || !sameSQLiteCurrent(i.Scope, scope) || c.held == nil || *c.held != i.Fence {
		return sqliteprep.Receipt{}, errors.Join(ErrConflict, err)
	}
	if err = admitSQLitePreparedPointTx(ctx, tx, c, i, p); err != nil {
		return sqliteprep.Receipt{}, err
	}
	preparedHash, err := sqliteprep.Fingerprint(p)
	if err != nil {
		return sqliteprep.Receipt{}, err
	}
	prepared := sqliteprep.Event{PreparationID: p.PreparationID, Sequence: len(h.Events) + 1, Stage: sqliteprep.Prepared, At: now, PreparedSHA256: preparedHash}
	if err = insertSQLiteEvent(ctx, tx, prepared); err != nil {
		return sqliteprep.Receipt{}, err
	}
	receipt := sqliteprep.Receipt{Task: i.Task, PreparationID: p.PreparationID, PreparedSHA256: preparedHash, Fence: i.Fence, SourcePointID: p.Source.Point.ID, Outcome: sqliteprep.PreparedOutcome, CompletedAt: now}
	full := sqliteprep.History{Intent: h.Intent, Events: slices.Concat(h.Events, []sqliteprep.Event{prepared})}
	if err = sqliteprep.ValidateCompletion(full, p, receipt); err != nil {
		return sqliteprep.Receipt{}, err
	}
	return receipt, completeSQLiteTaskTx(ctx, tx, i.Task.OperationID, receipt)
}

func admitSQLitePreparedPointTx(ctx context.Context, tx *sql.Tx, c sqliteCurrent, i sqliteprep.Intent, p sqliteprep.PreparedPoint) error {
	point := p.Source.Point
	raw, err := json.Marshal(point)
	if err != nil || point.Validate() != nil || len(raw) > 16<<10 || point.BindingID != c.scope.BindingID || point.EpochID != c.scope.EpochID || point.Schema.DatabaseID != c.scope.DatabaseID {
		return ErrConflict
	}
	if point.Snapshot != nil && point.Snapshot.ObjectKey != strings.TrimSuffix(c.permit.Replica.RemotePrefix, "/")+"/restore-points/"+point.ID+"/snapshot.sqlite" {
		return ErrConflict
	}
	scopeRaw, err := json.Marshal(preparedPointRecord{Scope: i.Scope, Point: p})
	if err != nil || len(scopeRaw) > 65536 {
		return ErrInvalid
	}
	cutoff := p.Source.Cutoff.UTC().Format(time.RFC3339Nano)
	if point.ID == p.PreparationID {
		return admitSQLiteOriginPreparedRow(ctx, tx, c, i.Task.OperationID, point.ID, raw, scopeRaw, cutoff)
	}
	var originBody []byte
	err = tx.QueryRowContext(ctx, `SELECT source FROM backup_points
		WHERE id=? AND database_id=? AND binding_id=? AND epoch_id=? AND origin_id IS NULL`,
		point.ID, c.scope.DatabaseID, c.scope.BindingID, c.scope.EpochID).Scan(&originBody)
	if err != nil || !bytes.Equal(originBody, raw) {
		return errors.Join(ErrConflict, err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO backup_points
		(id,database_id,binding_id,epoch_id,origin_id,prepared,prepared_scope,cutoff,producing_operation_id)
		VALUES(?,?,?,?,?,1,?,?,?)`,
		p.PreparationID, c.scope.DatabaseID, c.scope.BindingID, c.scope.EpochID, point.ID, scopeRaw, cutoff, i.Task.OperationID)
	return err
}

func admitSQLiteOriginPreparedRow(ctx context.Context, tx *sql.Tx, c sqliteCurrent, operationID, id string, sourceRaw, scopeRaw []byte, cutoff string) error {
	var oldSource []byte
	var oldOrigin sql.NullString
	var oldPrepared bool
	err := tx.QueryRowContext(ctx, `SELECT origin_id,source,prepared FROM backup_points
		WHERE id=? AND database_id=? AND binding_id=? AND epoch_id=?`,
		id, c.scope.DatabaseID, c.scope.BindingID, c.scope.EpochID).Scan(&oldOrigin, &oldSource, &oldPrepared)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `INSERT INTO backup_points
			(id,database_id,binding_id,epoch_id,source,prepared,prepared_scope,cutoff,producing_operation_id)
			VALUES(?,?,?,?,?,1,?,?,?)`,
			id, c.scope.DatabaseID, c.scope.BindingID, c.scope.EpochID, sourceRaw, scopeRaw, cutoff, operationID)
		return err
	}
	if err != nil || oldOrigin.Valid || oldPrepared || !bytes.Equal(oldSource, sourceRaw) {
		return errors.Join(ErrConflict, err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE backup_points SET prepared=1,prepared_scope=?,cutoff=?,producing_operation_id=?
		WHERE id=? AND prepared=0`, scopeRaw, cutoff, operationID, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func completeSQLiteTaskTx(ctx context.Context, tx *sql.Tx, id string, receipt sqliteprep.Receipt) error {
	raw, err := sqliteprep.Encode(receipt)
	if err != nil {
		return err
	}
	return completeTaskTx(ctx, tx, id, ops.Succeeded, ops.TaskOutcome{Receipt: raw})
}

// CompleteAbandon validates local settlement and the task's own stop intent,
// records its consumer and exact completion, releases only the original fence
// and completes the task in one transaction. A failed local predicate is a
// typed refusal; after a recorded stop intent it still settles as claimed.
func (j *SQLitePreparationJournal) CompleteAbandon(ctx context.Context, task sqliteprep.Task, in sqliteprep.Input, a sqliteprep.Abandonment, held sqliteprep.StoppedSource) (sqliteprep.Receipt, error) {
	hold := sqliteHoldOf(held)
	now := sqliteNow()
	if !hold.live(j.store, in.DatabaseID) || task.Kind != sqliteprep.AbandonTask || a.Stopped.Validate() != nil || !a.ObservedAt.Equal(a.ObservedAt.UTC()) || a.ObservedAt.After(now) || now.Sub(a.ObservedAt) > abandonObservationAge {
		return sqliteprep.Receipt{}, sqliteRefuse(sqliteprep.LocalUncertain)
	}
	if a.OldObject != sqliteprep.ObjectUnknown && a.OldObject != sqliteprep.ObjectAbsent && a.OldObject != sqliteprep.ObjectPresent {
		return sqliteprep.Receipt{}, sqliteRefuse(sqliteprep.InvalidEvidence)
	}
	if err := j.checkHeldSource(ctx, held, in.DatabaseID, a.Stopped); err != nil {
		return sqliteprep.Receipt{}, errors.Join(sqliteRefuse(sqliteprep.LocalUncertain), err)
	}
	var receipt sqliteprep.Receipt
	err := j.store.withWrite(ctx, func(tx *sql.Tx) error {
		prev, err := admitSQLiteAbandonTx(ctx, tx, task, in, a, now, hold.guard)
		if err != nil {
			return err
		}
		receipt, err = commitSQLiteAbandonTx(ctx, tx, task, prev, a.OldObject, now)
		if err != nil {
			return err
		}
		if err = j.checkHeldSource(ctx, held, in.DatabaseID, a.Stopped); err != nil {
			return errors.Join(sqliteRefuse(sqliteprep.LocalUncertain), err)
		}
		return nil
	})
	if err != nil {
		return sqliteprep.Receipt{}, err
	}
	return receipt, nil
}

// checkHeldSource is a physical-handle check, not a replacement for the
// protected task and scope joins. The port performs no store or lock acquisition.
func (j *SQLitePreparationJournal) checkHeldSource(ctx context.Context, held sqliteprep.StoppedSource, database data.DatabaseID, expected sqliteprep.StoppedBundle) error {
	hold := sqliteHoldOf(held)
	if !hold.live(j.store, database) {
		return ErrConflict
	}
	observed, err := held.Recheck(ctx)
	if err != nil || !expected.Matches(observed) || !hold.live(j.store, database) {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func admitSQLiteAbandonTx(ctx context.Context, tx *sql.Tx, task sqliteprep.Task, in sqliteprep.Input, a sqliteprep.Abandonment, now time.Time, guard *SQLiteMutationGuard) (sqlitePreparation, error) {
	op, stored, err := readSQLiteOperation(ctx, tx, task)
	if err != nil || op.State != ops.Preflight || stored != in {
		return sqlitePreparation{}, errors.Join(sqliteRefuse(sqliteprep.InvalidEvidence), err)
	}
	lineage, prev, err := readSQLiteLineage(ctx, tx, in.PreparationID)
	if err != nil {
		return prev, errors.Join(sqliteRefuse(sqliteprep.InvalidEvidence), err)
	}
	raw, err := sqliteprep.Encode(a.Intent)
	if err != nil || !bytes.Equal(raw, prev.raw) || !lineage.Terminal || !lineage.Unconsumed || prev.intent.Task.Requester != task.Requester || prev.intent.Scope.DatabaseID != in.DatabaseID || !sameSQLitePoint(prev.point, a.Point) {
		return prev, errors.Join(sqliteRefuse(sqliteprep.InvalidEvidence), err)
	}
	c, err := readSQLiteCurrent(ctx, tx, in, now)
	if err != nil {
		return prev, errors.Join(sqliteRefuse(sqliteprep.InvalidEvidence), err)
	}
	if err = guard.admitUnreleased(c, task.Kind); err != nil {
		return prev, err
	}
	if c.scope.EmptyAllocation != nil {
		c.scope.EmptyAllocation.Location = a.Stopped.Location
	}
	scope, err := sqliteTaskScope(c, task.Kind, &prev.intent.Scope, nil, now)
	if err != nil || !sqliteprep.SameSourceScope(prev.intent.Scope, scope) || c.held == nil || *c.held != prev.intent.Fence {
		return prev, errors.Join(sqliteRefuse(sqliteprep.InvalidEvidence), err)
	}
	if err = checkSQLiteAbandonStop(ctx, tx, task, in, a.Stop, scope.PolicySHA256); err != nil {
		return prev, err
	}
	if pending, err := hasPendingSQLiteAbandonStop(ctx, tx, prev.intent.Fence.ID, task.OperationID); err != nil || pending {
		return prev, errors.Join(ErrConflict, err)
	}
	origins, err := sqliteprep.ResolveOrigins(lineage)
	if err != nil || a.Stopped.Location != prev.intent.Location || origins.Baseline != nil && !origins.Baseline.Matches(a.Stopped) {
		return prev, errors.Join(sqliteRefuse(sqliteprep.StoppedSourceChanged), err)
	}
	return prev, nil
}

func sameSQLitePoint(stored, observed *sqliteprep.PreparedPoint) bool {
	if stored == nil || observed == nil {
		return stored == nil && observed == nil
	}
	return sqliteSameJSON(*stored, *observed)
}

func commitSQLiteAbandonTx(ctx context.Context, tx *sql.Tx, task sqliteprep.Task, prev sqlitePreparation, old sqliteprep.ObjectState, now time.Time) (sqliteprep.Receipt, error) {
	f := prev.intent.Fence
	receipt := sqliteprep.Receipt{OldObject: old, Task: task, PreparationID: prev.intent.Input.PreparationID, Fence: f, Outcome: sqliteprep.AbandonedOutcome, CompletedAt: now}
	receipt.Fence.State = data.FenceReleased
	policyHash, err := readSQLitePolicy(ctx, tx, f.DatabaseID)
	if err != nil {
		return receipt, err
	}
	consumer := sqliteprep.Consumer{PreparationID: receipt.PreparationID, OperationID: task.OperationID, Requester: task.Requester, App: task.App, InputSHA256: task.InputSHA256, Kind: sqliteprep.AbandonConsumer, PolicySHA256: policyHash, ClaimedAt: now}
	if prev.point != nil {
		pointHash, err := sqliteprep.Fingerprint(*prev.point)
		if err != nil {
			return receipt, err
		}
		receipt.PreparedSHA256, receipt.SourcePointID, consumer.PreparedSHA256 = pointHash, prev.point.Source.Point.ID, pointHash
	}
	if err := consumeSQLitePreparationTx(ctx, tx, prev.intent.Input.PreparationID, consumer); err != nil {
		return receipt, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE operations SET effect_state='abandoned',effect_fence_id=? WHERE id=?", f.ID, task.OperationID); err != nil {
		return receipt, err
	}
	if err = completeSQLiteTaskTx(ctx, tx, task.OperationID, receipt); err != nil {
		return receipt, err
	}
	released, err := tx.ExecContext(ctx, "UPDATE databases SET fence_id=NULL,fence_owner=NULL WHERE id=? AND app_id=? AND fence_id=? AND fence_owner=?", f.DatabaseID, f.IncarnationID, f.ID, f.OperationID)
	if err != nil {
		return receipt, err
	}
	if changed, err := released.RowsAffected(); err != nil || changed != 1 {
		return receipt, errors.Join(ErrConflict, err)
	}
	return receipt, nil
}

// FailUnclaimed settles failed only after confirming in the same transaction
// that no preparation or consumer claim exists for the task.
func (j *SQLitePreparationJournal) FailUnclaimed(ctx context.Context, task sqliteprep.Task, code sqliteprep.Code) error {
	return j.store.settleSQLiteTask(ctx, task.OperationID, &task, ops.Failed, code)
}

// MarkRecovery records unknown claimed work. It never overwrites an outcome.
func (j *SQLitePreparationJournal) MarkRecovery(ctx context.Context, task sqliteprep.Task, code sqliteprep.Code) error {
	return j.store.settleSQLiteTask(ctx, task.OperationID, &task, ops.RecoveryRequired, code)
}

// FailUnclaimedSQLiteTask is the runner's settlement of a typed refusal whose
// handler could not record it; a claimed task refuses with a conflict.
func (s *Store) FailUnclaimedSQLiteTask(ctx context.Context, id string, code sqliteprep.Code) error {
	return s.settleSQLiteTask(ctx, id, nil, ops.Failed, code)
}

// MarkSQLiteTaskRecovery is the runner's settlement of uncertain work.
func (s *Store) MarkSQLiteTaskRecovery(ctx context.Context, id string, code sqliteprep.Code) error {
	return s.settleSQLiteTask(ctx, id, nil, ops.RecoveryRequired, code)
}

func sqliteFailureCode(code sqliteprep.Code) (result.Code, bool) {
	switch code {
	case sqliteprep.LocalUncertain, sqliteprep.StoppedSourceChanged, sqliteprep.InvalidEvidence:
		return result.Conflict, true
	case sqliteprep.CoverageUnavailable, sqliteprep.CredentialsExpired:
		return result.PolicyRefused, true
	default:
		return "", false
	}
}

func (s *Store) settleSQLiteTask(ctx context.Context, id string, task *sqliteprep.Task, state ops.State, code sqliteprep.Code) error {
	outcome := ops.TaskOutcome{Error: result.RecoveryRequired}
	if state == ops.Failed {
		failure, ok := sqliteFailureCode(code)
		if !ok {
			return ErrInvalid
		}
		outcome.Error = failure
	} else if _, ok := sqliteFailureCode(code); !ok && code != sqliteprep.EffectUnknown {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		op, err := scanOperation(tx.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
		if err != nil {
			return err
		}
		joined, _, err := readSQLiteTask(ctx, tx, op)
		if err != nil || task != nil && joined != *task {
			return errors.Join(ErrConflict, err)
		}
		claimed, err := sqliteClaimed(ctx, tx, op)
		if err != nil || state == ops.Failed && claimed {
			return errors.Join(ErrConflict, err)
		}
		if !claimed {
			if _, err = tx.ExecContext(ctx, "UPDATE operations SET effect_state=? WHERE id=? AND effect_state IS NULL", "settled:"+string(code), op.ID); err != nil {
				return err
			}
		}
		return completeTaskTx(ctx, tx, op.ID, state, outcome)
	})
}

// ReadSQLiteTaskOutcome is the runner's kind-specific committed-completion
// readback. Success requires the complete joined result; failure requires a
// protected no-claim settlement. A preflight task without outcome returns nil.
func (s *Store) ReadSQLiteTaskOutcome(ctx context.Context, id string) (*ops.TaskOutcome, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	op, err := scanOperation(tx.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
	if err != nil {
		return nil, err
	}
	task, _, err := readSQLiteTask(ctx, tx, op)
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT outcome FROM operations WHERE id=?", id).Scan(&raw)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		if !op.State.IsTerminal() {
			return nil, tx.Commit()
		}
		return nil, &IntegrityError{}
	}
	outcome, err := ops.DecodeTaskOutcome(op, raw)
	if err != nil {
		return nil, &IntegrityError{}
	}
	if err = checkSQLiteSettlement(ctx, tx, op, task); err != nil {
		return nil, err
	}
	return &outcome, tx.Commit()
}

func checkSQLiteSettlement(ctx context.Context, tx *sql.Tx, op ops.Operation, task sqliteprep.Task) error {
	switch op.State {
	case ops.Succeeded:
		_, err := readSQLiteSuccess(ctx, tx, op, task)
		return err
	case ops.Failed:
		claimed, err := sqliteClaimed(ctx, tx, op)
		if err != nil || claimed {
			return errors.Join(&IntegrityError{}, err)
		}
		var effect sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT effect_state FROM operations WHERE id=?", op.ID).Scan(&effect); err != nil {
			return err
		}
		if !effect.Valid || !strings.HasPrefix(effect.String, "settled:") {
			return &IntegrityError{}
		}
		return nil
	case ops.RecoveryRequired:
		_, err := sqliteClaimed(ctx, tx, op)
		return err
	default:
		return ErrConflict
	}
}

// readSQLiteSuccess validates the immutable historical completion. Later
// legitimate consumption or fence release does not invalidate it.
func readSQLiteSuccess(ctx context.Context, tx *sql.Tx, op ops.Operation, task sqliteprep.Task) (sqliteprep.Receipt, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT outcome FROM operations WHERE id=?", op.ID).Scan(&raw); err != nil || raw == nil {
		return sqliteprep.Receipt{}, errors.Join(&IntegrityError{}, err)
	}
	outcome, err := ops.DecodeTaskOutcome(op, raw)
	if err != nil {
		return sqliteprep.Receipt{}, &IntegrityError{}
	}
	receipt, err := sqliteprep.DecodeReceipt(outcome.Receipt)
	if err != nil || receipt.Task != task {
		return sqliteprep.Receipt{}, &IntegrityError{}
	}
	_, input, err := readSQLiteOperation(ctx, tx, task)
	if err != nil || receipt.PreparationID != input.PreparationID {
		return sqliteprep.Receipt{}, errors.Join(&IntegrityError{}, err)
	}
	prev, err := readSQLitePreparation(ctx, tx, receipt.PreparationID)
	if err != nil {
		return sqliteprep.Receipt{}, errors.Join(&IntegrityError{}, err)
	}
	if task.Kind == sqliteprep.PrepareTask {
		return receipt, checkSQLitePrepared(ctx, tx, prev, receipt)
	}
	if _, err = readSQLiteAbandonStop(ctx, tx, task, input); err != nil {
		return sqliteprep.Receipt{}, err
	}
	return receipt, checkSQLiteAbandoned(ctx, tx, prev, receipt)
}

func checkSQLitePrepared(ctx context.Context, tx *sql.Tx, prev sqlitePreparation, r sqliteprep.Receipt) error {
	if prev.point == nil || prev.intent.Task != r.Task || sqliteprep.ValidateCompletion(prev.history(), *prev.point, r) != nil {
		return &IntegrityError{}
	}
	var stored []byte
	raw, err := json.Marshal(prev.point.Source.Point)
	if err != nil {
		return &IntegrityError{}
	}
	if err = tx.QueryRowContext(ctx, `SELECT source FROM backup_points
		WHERE id=? AND database_id=? AND binding_id=? AND epoch_id=? AND origin_id IS NULL`,
		r.SourcePointID, prev.intent.Scope.DatabaseID, prev.intent.Scope.BindingID, prev.intent.Scope.EpochID).Scan(&stored); err != nil || !bytes.Equal(stored, raw) {
		return errors.Join(&IntegrityError{}, err)
	}
	return checkSQLiteFenceIdentity(ctx, tx, r.Fence)
}

func checkSQLiteAbandoned(ctx context.Context, tx *sql.Tx, prev sqlitePreparation, r sqliteprep.Receipt) error {
	expected := prev.intent.Fence
	expected.State = data.FenceReleased
	if r.Outcome != sqliteprep.AbandonedOutcome || r.Fence != expected || !prev.consumed || prev.consumer == nil {
		return &IntegrityError{}
	}
	if prev.consumer.Kind != sqliteprep.AbandonConsumer || prev.consumer.OperationID != r.Task.OperationID {
		return &IntegrityError{}
	}
	if prev.point == nil && (r.PreparedSHA256 != "" || r.SourcePointID != "") {
		return &IntegrityError{}
	}
	if prev.point != nil {
		pointHash, err := sqliteprep.Fingerprint(*prev.point)
		if err != nil || r.PreparedSHA256 != pointHash || r.SourcePointID != prev.point.Source.Point.ID {
			return &IntegrityError{}
		}
	}
	var effectState, effectFence sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT effect_state,effect_fence_id FROM operations WHERE id=?", r.Task.OperationID).Scan(&effectState, &effectFence); err != nil {
		return errors.Join(&IntegrityError{}, err)
	}
	if !effectState.Valid || effectState.String != "abandoned" || !effectFence.Valid || effectFence.String != string(r.Fence.ID) {
		return &IntegrityError{}
	}
	var stillHeld bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM databases WHERE id=? AND fence_id=?)", r.Fence.DatabaseID, r.Fence.ID).Scan(&stillHeld); err != nil || stillHeld {
		return errors.Join(&IntegrityError{}, err)
	}
	return checkSQLiteFenceIdentity(ctx, tx, r.Fence)
}

func checkSQLiteFenceIdentity(ctx context.Context, tx *sql.Tx, f data.QuiescenceFence) error {
	var recorded sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT effect_fence_id FROM operations WHERE id=?", f.OperationID).Scan(&recorded)
	if err != nil || !recorded.Valid || recorded.String != string(f.ID) {
		return errors.Join(&IntegrityError{}, err)
	}
	return nil
}
