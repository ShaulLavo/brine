package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/target"
)

// ReviewCursor captures the committed generation and monotonic store revision
// observed in one read-only transaction so a second transaction can reject
// intervening store writes without taking host or launch locks.
type ReviewCursor struct {
	Generation uint64
	Revision   uint64
}

type DeploymentDatabaseReview struct {
	Found    bool
	Reserved ReservedDatabase
	Proof    *data.AllocationReceipt
}

type DeploymentStateReview struct {
	Cursor    ReviewCursor
	Databases []DeploymentDatabaseReview
}

type DeploymentCheckpointQuery struct {
	App      string
	Step     string
	PlanID   string
	Database string
}

type DeploymentCheckpointReview struct {
	Cursor           ReviewCursor
	Plan             *plan.Plan
	Desired          *policy.Desired
	InitPlan         *datainit.Plan
	CredentialRecord *CredentialRecord
	CredentialScopes []CredentialScope
}

func (s *Store) BeginDeploymentStateReview(ctx context.Context, app string, reservations []DataReservation) (_ DeploymentStateReview, retErr error) {
	out := DeploymentStateReview{Databases: make([]DeploymentDatabaseReview, 0, len(reservations))}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer rollbackOnExit(tx, &retErr)
	cursor, err := readReviewCursor(ctx, tx)
	if err != nil {
		return out, err
	}
	if err := checkReviewScopeQuiet(ctx, tx, app); err != nil {
		return out, err
	}
	out.Cursor = cursor
	for _, req := range reservations {
		item, err := s.readDeploymentDatabaseReview(ctx, tx, req)
		if err != nil {
			return out, err
		}
		out.Databases = append(out.Databases, item)
	}
	return out, tx.Commit()
}

func (s *Store) readDeploymentDatabaseReview(ctx context.Context, tx *sql.Tx, req DataReservation) (DeploymentDatabaseReview, error) {
	reserved, err := s.existingDatabaseTx(ctx, tx, req)
	if errors.Is(err, ErrNotFound) {
		return DeploymentDatabaseReview{}, nil
	}
	if err != nil {
		return DeploymentDatabaseReview{}, err
	}
	proof, err := readPreparationEvidence(ctx, tx, reserved.Database.DatabaseID)
	if err != nil {
		return DeploymentDatabaseReview{}, err
	}
	return DeploymentDatabaseReview{Found: true, Reserved: reserved, Proof: proof}, nil
}

func (s *Store) BeginDeploymentCheckpointReview(ctx context.Context, q DeploymentCheckpointQuery) (_ DeploymentCheckpointReview, retErr error) {
	var out DeploymentCheckpointReview
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer rollbackOnExit(tx, &retErr)
	cursor, err := readReviewCursor(ctx, tx)
	if err != nil {
		return out, err
	}
	if err := checkReviewScopeQuiet(ctx, tx, q.App); err != nil {
		return out, err
	}
	out.Cursor = cursor
	if err := loadCheckpointReviewInputs(ctx, tx, q, &out); err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func loadCheckpointReviewInputs(ctx context.Context, tx *sql.Tx, q DeploymentCheckpointQuery, out *DeploymentCheckpointReview) error {
	switch q.Step {
	case "preparation", "release":
		p, d, err := loadPlan(ctx, tx, q.PlanID)
		if err != nil {
			return err
		}
		out.Plan, out.Desired = &p, &d
		return nil
	case "initialization":
		initPlan, err := readInitPlan(ctx, tx, q.PlanID)
		if err != nil {
			return err
		}
		p, d, err := loadPlan(ctx, tx, initPlan.Request.FirstReleasePlan)
		if err != nil {
			return err
		}
		out.InitPlan, out.Plan, out.Desired = &initPlan, &p, &d
		return nil
	case "credentials":
		sum := sha256.Sum256([]byte("plan\x00" + q.PlanID))
		record, err := readCredentialRecord(ctx, tx, hex.EncodeToString(sum[:16]))
		if err != nil {
			return err
		}
		scopes, err := readCredentialScopes(ctx, tx, q.App)
		if err != nil {
			return err
		}
		out.CredentialRecord, out.CredentialScopes = &record, scopes
		return nil
	default:
		return ErrInvalid
	}
}

func (s *Store) FinishDeploymentReview(ctx context.Context, app string, expected ReviewCursor, identity target.Identity) (_ plan.BrineState, retErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return plan.BrineState{}, err
	}
	defer rollbackOnExit(tx, &retErr)
	cursor, err := readReviewCursor(ctx, tx)
	if err != nil {
		return plan.BrineState{}, err
	}
	if cursor != expected {
		return plan.BrineState{}, ErrConflict
	}
	if err := checkReviewScopeQuiet(ctx, tx, app); err != nil {
		return plan.BrineState{}, err
	}
	state, err := loadBrineStateTx(ctx, tx, identity, expected.Generation)
	if err != nil {
		return plan.BrineState{}, err
	}
	return state, tx.Commit()
}

func readReviewCursor(ctx context.Context, q catalogQuery) (ReviewCursor, error) {
	var cursor ReviewCursor
	err := q.QueryRowContext(ctx, "SELECT generation,store_revision FROM target WHERE singleton=1").
		Scan(&cursor.Generation, &cursor.Revision)
	return cursor, err
}

const recoveryCandidatePageSize = 64

type recoveryCandidate struct {
	op          Operation
	effectState string
}

func checkReviewScopeQuiet(ctx context.Context, tx *sql.Tx, app string) error {
	if !validAppName(app) {
		return ErrInvalid
	}
	var blocked bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM operations
		WHERE (app=? OR app='')
		  AND state NOT IN ('succeeded','failed','rolled_back','recovery_required')
	) OR EXISTS (
		SELECT 1 FROM apps
		WHERE name=? AND retired_at IS NULL AND writer_start_operation_id IS NOT NULL
	)`, app, app).Scan(&blocked)
	if err != nil {
		return err
	}
	if blocked {
		return ErrConflict
	}
	return checkRecoveryQuiet(ctx, tx, app, nil)
}

// checkRecoveryQuiet refuses while a recovery_required receipt outside own has
// no settled successor. The receipt itself never changes.
func checkRecoveryQuiet(ctx context.Context, tx *sql.Tx, app string, own map[string]bool) error {
	settledRoots := map[string]bool{}
	settledPreps := map[string]bool{}
	afterID := ""
	for {
		page, err := readRecoveryCandidatePage(ctx, tx, app, afterID, recoveryCandidatePageSize)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		if err := checkRecoveryCandidatePage(ctx, tx, page, own, settledRoots, settledPreps); err != nil {
			return err
		}
		if len(page) < recoveryCandidatePageSize {
			return nil
		}
		afterID = page[len(page)-1].op.ID
	}
}

func checkRecoveryCandidatePage(ctx context.Context, tx *sql.Tx, page []recoveryCandidate, own, settledRoots, settledPreps map[string]bool) error {
	for _, candidate := range page {
		if own[candidate.op.ID] {
			continue
		}
		resolved, err := recoveryCandidateResolved(ctx, tx, candidate, settledRoots, settledPreps)
		if err != nil {
			return err
		}
		if !resolved {
			return ErrConflict
		}
	}
	return nil
}

func readRecoveryCandidatePage(ctx context.Context, tx *sql.Tx, app, afterID string, limit int) ([]recoveryCandidate, error) {
	// Active global reconcile is fenced above. Once a global reconcile reaches a
	// terminal receipt, unresolved effects are represented by the affected app
	// operations themselves rather than the historical reconcile receipt.
	rows, err := tx.QueryContext(ctx, `SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,kind,app,secret_ref,COALESCE(recovery_of,''),COALESCE(effect_state,'')
		FROM operations
		WHERE (app=? OR app='') AND kind<>'reconcile' AND state='recovery_required' AND id>?
		ORDER BY id LIMIT ?`, app, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	candidates := make([]recoveryCandidate, 0, limit)
	for rows.Next() {
		var item recoveryCandidate
		if err := rows.Scan(
			&item.op.ID, &item.op.PlanID, &item.op.Requester, &item.op.IdempotencyKey,
			&item.op.State, &item.op.Kind, &item.op.App, &item.op.SecretRef, &item.op.RecoveryOf,
			&item.effectState,
		); err != nil {
			return nil, err
		}
		candidates = append(candidates, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return candidates, nil
}

func recoveryCandidateResolved(ctx context.Context, tx *sql.Tx, item recoveryCandidate, settledRoots, settledPreps map[string]bool) (bool, error) {
	switch item.op.Kind {
	case ops.RestoreTest:
		// A restore drill only writes to its private workspace. Preserve the old
		// receipt without treating it as unresolved deployment state.
		return true, nil
	case ops.DataInitApply:
		if item.effectState != "succeeded" && item.effectState != "not_initialized" {
			return false, nil
		}
		return checkFenceOwnerCleared(ctx, tx, item.op.ID)
	case ops.SQLitePrepare, ops.SQLitePrepareAbandon:
		return sqlitePreparationResolved(ctx, tx, item.op, settledPreps)
	case ops.Deploy, ops.Resolve, ops.SecretSet:
		return resolveOperationFamilySettled(ctx, tx, item.op, settledRoots)
	case ops.SQLiteRetire, ops.SQLiteRetireResolve:
		return sqliteRetireFamilySettled(ctx, tx, item.op, settledRoots)
	default:
		return false, nil
	}
}

func resolveOperationFamilySettled(ctx context.Context, tx *sql.Tx, op Operation, settledRoots map[string]bool) (bool, error) {
	root, err := resolveFamilyRoot(ctx, tx, op)
	if errors.Is(err, ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if settledRoots[root.ID] {
		return true, nil
	}
	var settled bool
	err = tx.QueryRowContext(ctx, `WITH RECURSIVE family(id,state,depth) AS (
		SELECT id,state,0 FROM operations
		WHERE recovery_of=? AND kind='resolve' AND app=? AND COALESCE(plan_id,'')=? AND secret_ref=?
		UNION ALL
		SELECT o.id,o.state,f.depth+1 FROM operations o JOIN family f ON o.recovery_of=f.id
		WHERE f.depth<64 AND o.kind='resolve' AND o.app=? AND COALESCE(o.plan_id,'')=? AND o.secret_ref=?
	) SELECT EXISTS (SELECT 1 FROM family WHERE state IN ('succeeded','rolled_back'))`,
		root.ID, root.App, root.PlanID, root.SecretRef,
		root.App, root.PlanID, root.SecretRef).Scan(&settled)
	if err != nil || !settled {
		return false, err
	}
	settledRoots[root.ID] = true
	return true, nil
}

func sqliteRetireFamilySettled(ctx context.Context, tx *sql.Tx, op Operation, settledRoots map[string]bool) (bool, error) {
	rootID, ok, err := sqliteRetireRootID(ctx, tx, op)
	if err != nil || !ok {
		return false, err
	}
	if settledRoots[rootID] {
		return true, nil
	}
	var settled bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM operations
		WHERE recovery_of=? AND kind='sqlite_retire_resolve' AND app=?
		  AND state IN ('succeeded','rolled_back')
	)`, rootID, op.App).Scan(&settled)
	if err != nil || !settled {
		return false, err
	}
	settledRoots[rootID] = true
	return true, nil
}

func sqliteRetireRootID(ctx context.Context, tx *sql.Tx, op Operation) (string, bool, error) {
	if op.Kind == ops.SQLiteRetire {
		return op.ID, op.RecoveryOf == "", nil
	}
	if op.RecoveryOf == "" || op.PlanID != "" {
		return "", false, nil
	}
	parent, err := scanOperation(tx.QueryRowContext(ctx,
		"SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?",
		op.RecoveryOf))
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	valid := parent.Kind == ops.SQLiteRetire && parent.RecoveryOf == "" && parent.App == op.App && parent.State == ops.RecoveryRequired && parent.PlanID == ""
	return parent.ID, valid, nil
}

func sqlitePreparationResolved(ctx context.Context, tx *sql.Tx, op Operation, settledPreps map[string]bool) (bool, error) {
	_, in, err := readSQLiteTask(ctx, tx, op)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if settledPreps[in.PreparationID] {
		return true, nil
	}
	settled, err := sqlitePreparationChainSettled(ctx, tx, in.PreparationID, op.ID)
	if err != nil || !settled {
		return false, err
	}
	settledPreps[in.PreparationID] = true
	return true, nil
}

func sqlitePreparationChainSettled(ctx context.Context, tx *sql.Tx, startPrepID, opID string) (bool, error) {
	prepID := startPrepID
	seen := map[string]bool{}
	for range 64 {
		if seen[prepID] {
			return false, nil
		}
		seen[prepID] = true
		prep, err := readSQLitePreparation(ctx, tx, prepID)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		nextPrepID, settled, err := sqlitePreparationStep(ctx, tx, prep, opID)
		if err != nil || nextPrepID == "" {
			return settled, err
		}
		prepID = nextPrepID
	}
	return false, nil
}

func sqlitePreparationStep(ctx context.Context, tx *sql.Tx, prep sqlitePreparation, opID string) (string, bool, error) {
	if prep.consumer == nil {
		return "", prep.state == ops.Succeeded, nil
	}
	switch prep.consumer.Kind {
	case sqliteprep.SupersedeConsumer:
		return prep.consumer.SuccessorID, false, nil
	case sqliteprep.AbandonConsumer:
		settled, err := checkSQLiteFenceReleased(ctx, tx, prep.intent.Scope.DatabaseID, prep.intent.Fence.ID, opID)
		return "", settled, err
	case sqliteprep.ReviewedConsumer:
		settled, err := sqliteReviewedConsumerSettled(ctx, tx, prep, opID)
		return "", settled, err
	default:
		return "", false, nil
	}
}

func sqliteReviewedConsumerSettled(ctx context.Context, tx *sql.Tx, prep sqlitePreparation, opID string) (bool, error) {
	completion, err := readArchiveCompletion(ctx, tx, prep.consumer.OperationID)
	if err != nil {
		return false, err
	}
	if completion == nil {
		return false, nil
	}
	switch completion.Outcome {
	case string(archive.Retired):
		// Retired incarnations keep their maintenance fence by contract;
		// readSQLitePreparation already validated the completion and fence.
		return true, nil
	case string(archive.Abandoned):
		return checkSQLiteFenceReleased(ctx, tx, prep.intent.Scope.DatabaseID, prep.intent.Fence.ID, opID)
	default:
		return false, nil
	}
}

func checkFenceOwnerCleared(ctx context.Context, tx *sql.Tx, opID string) (bool, error) {
	var fenced bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM databases WHERE fence_owner=?)", opID).Scan(&fenced)
	return !fenced, err
}

func checkSQLiteFenceReleased(ctx context.Context, tx *sql.Tx, dbID data.DatabaseID, fenceID data.FenceID, opID string) (bool, error) {
	var fenced bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM databases WHERE (id=? AND fence_id=?) OR fence_owner=?)", dbID, fenceID, opID).Scan(&fenced)
	return !fenced, err
}
