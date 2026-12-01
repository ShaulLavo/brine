package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
)

type SQLiteRetireInput struct {
	Kind                ops.Kind `json:"kind"`
	App                 string   `json:"app"`
	PlanID              string   `json:"plan_id"`
	OriginalOperationID string   `json:"original_operation_id"`
	Disposition         string   `json:"disposition"`
}

func isSQLiteRetireKind(kind ops.Kind) bool {
	return kind == ops.SQLiteRetire || kind == ops.SQLiteRetireResolve
}

func (in SQLiteRetireInput) valid() bool {
	if !validSQLiteTaggedHash(in.PlanID) || !ops.ValidIntent(ops.Intent{Kind: in.Kind, App: in.App, SecretRef: sqliteHash(nil), RecoveryOf: in.OriginalOperationID}) {
		return false
	}
	if in.Kind == ops.SQLiteRetire {
		return in.Disposition == "" && in.OriginalOperationID == ""
	}
	return in.Kind == ops.SQLiteRetireResolve && (in.Disposition == "continue" || in.Disposition == "abandon")
}

func (s *Store) LookupRemovalPlan(ctx context.Context, id string) (archive.Plan, bool, error) {
	p, err := loadArchivePlan(ctx, s.db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return archive.Plan{}, false, nil
	}
	if err != nil {
		return archive.Plan{}, false, err
	}
	return p, p.Removal != nil, nil
}

func (s *Store) SaveSQLiteRetireInput(ctx context.Context, in SQLiteRetireInput) (string, error) {
	if s.readOnly || !in.valid() {
		return "", ErrInvalid
	}
	raw, err := json.Marshal(in)
	if err != nil || len(raw) > sqliteTaskInputLimit {
		return "", ErrInvalid
	}
	id := sqliteHash(raw)
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		p, err := loadArchivePlan(ctx, tx, in.PlanID)
		if err != nil || p.Removal == nil || p.Candidate.App != in.App {
			return errors.Join(ErrConflict, err)
		}
		if in.Kind == ops.SQLiteRetire && !s.removalNow().Before(p.Removal.ExpiresAt) {
			return result.New(result.PlanStale, ErrConflict)
		}
		if in.Kind == ops.SQLiteRetireResolve {
			if _, err = readSQLiteRetireOriginal(ctx, tx, p, in.OriginalOperationID); err != nil {
				return err
			}
		}
		key := sqliteRetireInputKey(id)
		if _, err = tx.ExecContext(ctx, `INSERT INTO plans(id,app,kind,canonical,content_hash)
			VALUES(?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, key, in.App, sqliteRetireInputPlanKind, raw, digest(raw)); err != nil {
			return err
		}
		var stored []byte
		if err = tx.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", key, sqliteRetireInputPlanKind).Scan(&stored); err != nil || !bytes.Equal(stored, raw) {
			return errors.Join(ErrConflict, err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func readSQLiteRetireOperation(ctx context.Context, q dataQuerier, id string) (ops.Operation, SQLiteRetireInput, error) {
	op, err := scanOperation(q.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
	if err != nil {
		return op, SQLiteRetireInput{}, err
	}
	in, err := readSQLiteRetireInput(ctx, q, op)
	return op, in, err
}

func readSQLiteRetireInput(ctx context.Context, q dataQuerier, op ops.Operation) (SQLiteRetireInput, error) {
	var in SQLiteRetireInput
	if !isSQLiteRetireKind(op.Kind) {
		return in, ErrConflict
	}
	var raw []byte
	var inputHash sql.NullString
	err := q.QueryRowContext(ctx, "SELECT input,input_hash FROM operations WHERE id=?", op.ID).Scan(&raw, &inputHash)
	if err != nil {
		return in, err
	}
	if len(raw) == 0 || len(raw) > sqliteTaskInputLimit || !inputHash.Valid || inputHash.String != digest(raw) || json.Unmarshal(raw, &in) != nil || !in.valid() {
		return in, &IntegrityError{}
	}
	canonical, err := json.Marshal(in)
	if err != nil || !bytes.Equal(raw, canonical) || sqliteHash(raw) != op.SecretRef {
		return in, &IntegrityError{}
	}
	if in.Kind != op.Kind || in.App != op.App || in.OriginalOperationID != op.RecoveryOf {
		return in, ErrConflict
	}
	p, err := loadArchivePlan(ctx, q, in.PlanID)
	if err != nil || p.Removal == nil || p.Candidate.App != op.App || p.Requester != op.Requester {
		return in, errors.Join(ErrConflict, err)
	}
	return in, nil
}

func (s *Store) ReadSQLiteRetireInput(ctx context.Context, id string) (SQLiteRetireInput, error) {
	_, in, err := readSQLiteRetireOperation(ctx, s.db, id)
	return in, err
}

func readSQLiteRetireOriginal(ctx context.Context, q dataQuerier, p archive.Plan, id string) (ops.Operation, error) {
	op, in, err := readSQLiteRetireOperation(ctx, q, id)
	if err != nil || op.Kind != ops.SQLiteRetire || op.State != ops.RecoveryRequired || in.PlanID != p.ID || op.App != p.Candidate.App || op.Requester != p.Requester {
		return op, errors.Join(ErrConflict, err)
	}
	attempt, err := readArchiveAttemptByPlan(ctx, q, p.ID)
	if err != nil || attempt.TaskOperationID != id {
		return op, errors.Join(ErrConflict, err)
	}
	return op, nil
}

func (s *Store) ReadSQLiteRetireSuccess(ctx context.Context, task ops.Operation) (archive.RemovalReceipt, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return archive.RemovalReceipt{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	op, in, err := readSQLiteRetireOperation(ctx, tx, task.ID)
	if err != nil || !sameSQLiteRetireTask(op, task) {
		return archive.RemovalReceipt{}, false, errors.Join(ErrConflict, err)
	}
	if op.State != ops.Succeeded {
		return archive.RemovalReceipt{}, false, tx.Commit()
	}
	r, err := readSQLiteRetireSuccess(ctx, tx, op, in)
	if err != nil {
		return r, false, err
	}
	return r, true, tx.Commit()
}

func sameSQLiteRetireTask(a, b ops.Operation) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.App == b.App && a.Requester == b.Requester && a.SecretRef == b.SecretRef && a.RecoveryOf == b.RecoveryOf && a.IdempotencyKey == b.IdempotencyKey && a.PlanID == b.PlanID
}

func readSQLiteRetireSuccess(ctx context.Context, q dataQuerier, op ops.Operation, in SQLiteRetireInput) (archive.RemovalReceipt, error) {
	var raw []byte
	if err := q.QueryRowContext(ctx, "SELECT outcome FROM operations WHERE id=?", op.ID).Scan(&raw); err != nil || len(raw) == 0 {
		return archive.RemovalReceipt{}, errors.Join(&IntegrityError{}, err)
	}
	outcome, err := ops.DecodeTaskOutcome(op, raw)
	if err != nil {
		return archive.RemovalReceipt{}, &IntegrityError{}
	}
	r, err := archive.DecodeRemovalReceipt(outcome.Receipt)
	if err != nil || r.OperationID != op.ID || r.PlanID != in.PlanID || op.Kind == ops.SQLiteRetireResolve && in.Disposition != map[string]string{"retired": "continue", "abandoned": "abandon"}[r.Outcome] {
		return r, &IntegrityError{}
	}
	attempt, err := readArchiveAttemptByArchive(ctx, q, r.ArchiveID)
	if err != nil {
		return r, errors.Join(&IntegrityError{}, err)
	}
	comp, err := readArchiveCompletion(ctx, q, attempt.TaskOperationID)
	if err != nil || comp == nil || comp.AttemptOperationID != r.AttemptOperationID || comp.CompletingOperationID != op.ID || comp.Outcome != r.Outcome || op.Kind == ops.SQLiteRetire && comp.AttemptOperationID != op.ID || op.Kind == ops.SQLiteRetireResolve && comp.AttemptOperationID != op.RecoveryOf {
		return r, errors.Join(&IntegrityError{}, err)
	}
	p, err := loadArchivePlan(ctx, q, in.PlanID)
	if err != nil {
		return r, err
	}
	return r, checkSQLiteRemovalCompletion(ctx, q, p, r)
}

func (s *Store) FailUnclaimedSQLiteRetire(ctx context.Context, task ops.Operation, code string) error {
	return s.settleSQLiteRetire(ctx, task, ops.Preflight, ops.Failed, code)
}

func (s *Store) MarkSQLiteRetireRecovery(ctx context.Context, task ops.Operation, code string) error {
	return s.settleSQLiteRetire(ctx, task, ops.Preflight, ops.RecoveryRequired, code)
}

func (s *Store) ReconcileSQLiteRetire(ctx context.Context, task ops.Operation, expected, state ops.State, code string) error {
	return s.settleSQLiteRetire(ctx, task, expected, state, code)
}

func validSQLiteRetireExpectedState(expected ops.State) bool {
	return expected == ops.Preflight || expected == ops.Queued || expected == ops.LaunchUnknown
}

func (s *Store) settleSQLiteRetire(ctx context.Context, task ops.Operation, expected, state ops.State, code string) error {
	if code == "" || len(code) > 128 || (state != ops.Failed && state != ops.RecoveryRequired) || !validSQLiteRetireExpectedState(expected) {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		op, in, err := readSQLiteRetireOperation(ctx, tx, task.ID)
		if err != nil || !sameSQLiteRetireTask(op, task) || op.State != expected {
			return errors.Join(ErrConflict, err)
		}
		if err := checkSQLiteRetireFailEligibility(ctx, tx, op, in.PlanID, expected, state); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "UPDATE operations SET effect_state=? WHERE id=? AND effect_state IS NULL", code, op.ID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrConflict, err)
		}
		failure := result.RecoveryRequired
		if state == ops.Failed {
			failure = result.Conflict
		}
		return completeTaskFromStateTx(ctx, tx, op.ID, expected, state, ops.TaskOutcome{Error: failure})
	})
}

func checkSQLiteRetireFailEligibility(ctx context.Context, tx *sql.Tx, op ops.Operation, planID string, expected, target ops.State) error {
	if target != ops.Failed {
		return nil
	}
	var ownEffects int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM operations WHERE id=? AND (archive_id IS NOT NULL OR archive_recovery IS NOT NULL)", op.ID).Scan(&ownEffects); err != nil {
		return err
	}
	if ownEffects != 0 {
		return ErrConflict
	}
	if expected == ops.Preflight && op.Kind != ops.SQLiteRetire {
		return ErrConflict
	}
	if op.Kind != ops.SQLiteRetire {
		return nil
	}
	_, err := readArchiveAttemptByPlan(ctx, tx, planID)
	if err == nil {
		return ErrConflict
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

func (s *Store) ReadSQLiteRetireOutcome(ctx context.Context, id string) (*ops.TaskOutcome, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	op, in, err := readSQLiteRetireOperation(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	outcome, err := readSQLiteRetireOutcome(ctx, tx, op, in)
	if err != nil {
		return nil, err
	}
	return outcome, tx.Commit()
}

func readSQLiteRetireOutcome(ctx context.Context, tx *sql.Tx, op ops.Operation, in SQLiteRetireInput) (*ops.TaskOutcome, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT outcome FROM operations WHERE id=?", op.ID).Scan(&raw)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		if !op.State.IsTerminal() {
			return nil, nil
		}
		return nil, checkSQLiteRetireLaunchFailure(ctx, tx, op)
	}
	outcome, err := ops.DecodeTaskOutcome(op, raw)
	if err != nil {
		return nil, &IntegrityError{}
	}
	if op.State == ops.Succeeded {
		if _, err = readSQLiteRetireSuccess(ctx, tx, op, in); err != nil {
			return nil, err
		}
	} else if err = checkSQLiteRetireSettlement(ctx, tx, op); err != nil {
		return nil, err
	}
	return &outcome, nil
}

func checkSQLiteRetireSettlement(ctx context.Context, q dataQuerier, op ops.Operation) error {
	var code sql.NullString
	if err := q.QueryRowContext(ctx, "SELECT effect_state FROM operations WHERE id=?", op.ID).Scan(&code); err != nil {
		return err
	}
	if !code.Valid || code.String == "" || op.State != ops.Failed && op.State != ops.RecoveryRequired {
		return &IntegrityError{}
	}
	if op.State != ops.Failed {
		return nil
	}
	var ownEffects int
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM operations WHERE id=? AND (archive_id IS NOT NULL OR archive_recovery IS NOT NULL)", op.ID).Scan(&ownEffects)
	if err != nil || ownEffects != 0 {
		return errors.Join(&IntegrityError{}, err)
	}
	return nil
}

func (s *Store) removalNow() time.Time {
	if s.removalClock != nil {
		return s.removalClock().UTC()
	}
	return time.Now().UTC()
}
