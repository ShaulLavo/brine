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
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,COALESCE(effect_state,'')
		FROM operations
		WHERE (app=? OR app='') AND state='recovery_required'
		ORDER BY id LIMIT 65`, app)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	candidates := []recoveryCandidate{}
	for rows.Next() {
		var item recoveryCandidate
		if err := rows.Scan(&item.id, &item.kind, &item.effectState); err != nil {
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
		var settled bool
		err := tx.QueryRowContext(ctx, `WITH RECURSIVE family(id,state,depth) AS (
			SELECT id,state,0 FROM operations WHERE recovery_of=?
			UNION ALL
			SELECT o.id,o.state,f.depth+1 FROM operations o JOIN family f ON o.recovery_of=f.id
			WHERE f.depth<64
		) SELECT EXISTS (SELECT 1 FROM family WHERE state IN ('succeeded','rolled_back'))`, item.id).Scan(&settled)
		return settled, err
	default:
		return false, nil
	}
}
