package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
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

type recoveryCandidate struct {
	id          string
	kind        ops.Kind
	state       ops.State
	app         string
	planID      string
	secretRef   string
	recoveryOf  string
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
	candidates, err := readRecoveryCandidates(ctx, tx, app)
	if err != nil {
		return err
	}
	for _, candidate := range candidates {
		resolved, err := recoveryCandidateResolved(ctx, tx, candidate)
		if err != nil {
			return err
		}
		if !resolved {
			return ErrConflict
		}
	}
	return nil
}

func readRecoveryCandidates(ctx context.Context, tx *sql.Tx, app string) ([]recoveryCandidate, error) {
	// Active global reconcile is fenced above. Once a global reconcile reaches a
	// terminal receipt, unresolved effects are represented by the affected app
	// operations themselves rather than the historical reconcile receipt.
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,state,app,COALESCE(plan_id,''),secret_ref,COALESCE(recovery_of,''),COALESCE(effect_state,'')
		FROM operations
		WHERE (app=? OR app='') AND kind<>'reconcile' AND state='recovery_required'
		ORDER BY id LIMIT 65`, app)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	candidates := []recoveryCandidate{}
	for rows.Next() {
		var item recoveryCandidate
		if err := rows.Scan(&item.id, &item.kind, &item.state, &item.app, &item.planID, &item.secretRef, &item.recoveryOf, &item.effectState); err != nil {
			return nil, err
		}
		candidates = append(candidates, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(candidates) > 64 {
		return nil, ErrConflict
	}
	return candidates, nil
}

func recoveryCandidateResolved(ctx context.Context, tx *sql.Tx, item recoveryCandidate) (bool, error) {
	switch item.kind {
	case ops.DataInitApply:
		if item.effectState != "succeeded" && item.effectState != "not_initialized" {
			return false, nil
		}
		var fenced bool
		err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM databases WHERE fence_owner=?)", item.id).Scan(&fenced)
		return !fenced, err
	case ops.Deploy, ops.Resolve, ops.SecretSet, ops.SQLiteRetire, ops.SQLiteRetireResolve:
		root, ok, err := recoveryFamilyRoot(ctx, tx, item)
		if err != nil || !ok {
			return false, err
		}
		return recoveryFamilySettled(ctx, tx, root)
	default:
		return false, nil
	}
}

func recoveryFamilyRoot(ctx context.Context, tx *sql.Tx, item recoveryCandidate) (recoveryCandidate, bool, error) {
	current := item
	seen := map[string]bool{}
	for range 64 {
		if seen[current.id] {
			return recoveryCandidate{}, false, nil
		}
		seen[current.id] = true
		if isRecoveryFamilyRoot(current) {
			return current, true, nil
		}
		if !isRecoveryFamilyResolver(current) || current.recoveryOf == "" {
			return recoveryCandidate{}, false, nil
		}
		parent, err := readRecoveryNode(ctx, tx, current.recoveryOf)
		if errors.Is(err, sql.ErrNoRows) {
			return recoveryCandidate{}, false, nil
		}
		if err != nil {
			return recoveryCandidate{}, false, err
		}
		if !sameRecoveryFamily(current, parent) {
			return recoveryCandidate{}, false, nil
		}
		current = parent
	}
	return recoveryCandidate{}, false, nil
}

func readRecoveryNode(ctx context.Context, tx *sql.Tx, id string) (recoveryCandidate, error) {
	var node recoveryCandidate
	err := tx.QueryRowContext(ctx, `SELECT id,kind,state,app,COALESCE(plan_id,''),secret_ref,COALESCE(recovery_of,''),COALESCE(effect_state,'')
		FROM operations WHERE id=?`, id).
		Scan(&node.id, &node.kind, &node.state, &node.app, &node.planID, &node.secretRef, &node.recoveryOf, &node.effectState)
	return node, err
}

func isRecoveryFamilyRoot(node recoveryCandidate) bool {
	if node.recoveryOf != "" {
		return false
	}
	switch node.kind {
	case ops.Deploy, ops.SecretSet, ops.SQLiteRetire:
		return true
	default:
		return false
	}
}

func isRecoveryFamilyResolver(node recoveryCandidate) bool {
	return node.kind == ops.Resolve || node.kind == ops.SQLiteRetireResolve
}

func sameRecoveryFamily(child, parent recoveryCandidate) bool {
	if parent.app != child.app || parent.state != ops.RecoveryRequired {
		return false
	}
	if child.kind == ops.SQLiteRetireResolve {
		return parent.kind == ops.SQLiteRetire && parent.planID == "" && child.planID == ""
	}
	if child.kind != ops.Resolve {
		return false
	}
	if parent.kind != ops.Deploy && parent.kind != ops.SecretSet && parent.kind != ops.Resolve {
		return false
	}
	return parent.planID == child.planID && parent.secretRef == child.secretRef
}

func recoveryFamilySettled(ctx context.Context, tx *sql.Tx, root recoveryCandidate) (bool, error) {
	var settled bool
	if root.kind == ops.SQLiteRetire {
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM operations
			WHERE recovery_of=? AND kind='sqlite_retire_resolve' AND app=?
			  AND state IN ('succeeded','rolled_back')
		)`, root.id, root.app).Scan(&settled)
		return settled, err
	}
	err := tx.QueryRowContext(ctx, `WITH RECURSIVE family(id,state,depth) AS (
		SELECT id,state,0 FROM operations
		WHERE recovery_of=? AND kind='resolve' AND app=? AND COALESCE(plan_id,'')=? AND secret_ref=?
		UNION ALL
		SELECT o.id,o.state,f.depth+1 FROM operations o JOIN family f ON o.recovery_of=f.id
		WHERE f.depth<64 AND o.kind='resolve' AND o.app=? AND COALESCE(o.plan_id,'')=? AND o.secret_ref=?
	) SELECT EXISTS (SELECT 1 FROM family WHERE state IN ('succeeded','rolled_back'))`,
		root.id, root.app, root.planID, root.secretRef,
		root.app, root.planID, root.secretRef).Scan(&settled)
	return settled, err
}
