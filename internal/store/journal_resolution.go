package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
)

// resolveFamilyRoot walks a deploy/secret_set resolution chain to its common
// root operation. Both resolution fencing and deployment review share this
// exact lineage walk.
func resolveFamilyRoot(ctx context.Context, tx *sql.Tx, source Operation) (Operation, error) {
	current := source
	seen := map[string]bool{}
	for range 64 {
		if seen[current.ID] || current.State != ops.RecoveryRequired || current.PlanID != source.PlanID || current.App != source.App || current.SecretRef != source.SecretRef {
			return Operation{}, ErrConflict
		}
		seen[current.ID] = true
		if current.Kind == ops.Deploy || current.Kind == ops.SecretSet {
			if current.RecoveryOf != "" {
				return Operation{}, ErrConflict
			}
			return current, nil
		}
		if current.Kind != ops.Resolve || current.RecoveryOf == "" {
			return Operation{}, ErrConflict
		}
		parent, err := scanOperation(tx.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,?),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", "", current.RecoveryOf))
		if errors.Is(err, sql.ErrNoRows) {
			return Operation{}, ErrConflict
		}
		if err != nil {
			return Operation{}, err
		}
		current = parent
	}
	return Operation{}, ErrConflict
}

// A terminal source remains immutable, so a direct-child fence cannot see an
// active/successful grandchild. Fence the whole receipt family in the creation
// transaction, including branches reached through older source IDs.
func resolutionFamilyAvailable(ctx context.Context, tx *sql.Tx, source Operation) error {
	root, err := resolveFamilyRoot(ctx, tx, source)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE family(id,state,depth) AS (
  SELECT id,state,0 FROM operations WHERE id=?
  UNION ALL
  SELECT o.id,o.state,f.depth+1 FROM operations o JOIN family f ON o.recovery_of=f.id WHERE f.depth<64
 ) SELECT state,depth FROM family LIMIT 4097`, root.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var state ops.State
		var depth int
		if err = rows.Scan(&state, &depth); err != nil {
			return err
		}
		count++
		if count > 4096 || depth >= 64 || state != ops.Failed && state != ops.RecoveryRequired {
			return ErrConflict
		}
	}
	return rows.Err()
}

// NewestResolution reports the resolve that decides a recovery_required
// source, read across its whole family from the shared root as the host review
// gate does. A settled member (succeeded or rolled_back) wins; otherwise the
// most recently inserted member. It returns nil when source is the winner. Insertion order, not wall-clock time, breaks
// ties, so a clock step cannot hide a settled receipt.
func (s *Store) NewestResolution(ctx context.Context, source string) (*ops.Resolution, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	op, err := scanOperation(tx.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", source))
	if err != nil {
		return nil, err
	}
	root, err := resolveFamilyRoot(ctx, tx, op)
	if errors.Is(err, ErrConflict) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r ops.Resolution
	err = tx.QueryRowContext(ctx, `WITH RECURSIVE family(id,depth) AS (
  SELECT id,0 FROM operations
  WHERE recovery_of=? AND kind='resolve' AND app=? AND COALESCE(plan_id,'')=? AND secret_ref=?
  UNION ALL
  SELECT o.id,f.depth+1 FROM operations o JOIN family f ON o.recovery_of=f.id
  WHERE f.depth<64 AND o.kind='resolve' AND o.app=? AND COALESCE(o.plan_id,'')=? AND o.secret_ref=?
 ) SELECT o.id,o.state FROM operations o JOIN family f ON o.id=f.id
 ORDER BY o.state IN ('succeeded','rolled_back') DESC,o.rowid DESC LIMIT 1`,
		root.ID, root.App, root.PlanID, root.SecretRef, root.App, root.PlanID, root.SecretRef).Scan(&r.ID, &r.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The winner is chosen before the shown receipt is considered, so every
	// member names the same one. The winner itself has nothing newer to name.
	if r.ID == source {
		return nil, nil
	}
	return &r, nil
}

// StoppedSince reports whether the app's last successful command after the
// operation was a stop. Resolving an older start must not undo it.
func (s *Store) StoppedSince(ctx context.Context, id string) (bool, error) {
	var planID string
	err := s.db.QueryRowContext(ctx, `SELECT later.plan_id FROM operations o JOIN operations later ON later.app=o.app AND later.rowid>o.rowid
		WHERE o.id=? AND later.kind IN ('deploy','resolve') AND later.plan_id IS NOT NULL AND later.state='succeeded'
		ORDER BY later.rowid DESC LIMIT 1`, id).Scan(&planID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p, _, err := s.LoadPlan(ctx, planID)
	return p.Lifecycle == plan.StopApp, err
}
