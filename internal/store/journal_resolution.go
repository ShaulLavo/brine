package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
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

// NewestResolution returns the newest resolve descended from source through
// recovery_of, so a client journal holding the source can follow its settlement.
func (s *Store) NewestResolution(ctx context.Context, source string) (*ops.Resolution, error) {
	var r ops.Resolution
	err := s.db.QueryRowContext(ctx, `WITH RECURSIVE family(id,depth) AS (
  SELECT id,0 FROM operations WHERE id=?
  UNION ALL
  SELECT o.id,f.depth+1 FROM operations o JOIN family f ON o.recovery_of=f.id WHERE f.depth<64 AND o.kind='resolve'
 ) SELECT o.id,o.state FROM operations o JOIN family f ON o.id=f.id WHERE f.depth>0 ORDER BY julianday(o.created_at) DESC,o.created_at DESC,o.id DESC LIMIT 1`, source).Scan(&r.ID, &r.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}
