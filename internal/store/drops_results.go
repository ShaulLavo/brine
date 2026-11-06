package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
)

// DropMutationResult is the immutable post-effect result recorded in the effect
// transaction. A later visit never reconstructs or overwrites this receipt data.
type DropMutationResult struct {
	Incarnation drop.IncarnationID
	Version     uint64
	State       drop.State
	Visibility  drop.Visibility
	ExpiresAt   *time.Time
}

func (s *Store) ReadDropMutationResult(ctx context.Context, operation string) (DropMutationResult, error) {
	a, err := readDropAttempt(ctx, s.db, operation)
	if err != nil {
		return DropMutationResult{}, err
	}
	var r DropMutationResult
	var expires sql.NullInt64
	err = s.db.QueryRowContext(ctx, "SELECT mutation_incarnation,mutation_version,mutation_state,mutation_visibility,mutation_expires_ns FROM drop_attempts WHERE attempt_operation_id=? AND mutation_version IS NOT NULL", a.AttemptOperationID).Scan(&r.Incarnation, &r.Version, &r.State, &r.Visibility, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if expires.Valid {
		t := time.Unix(0, expires.Int64).UTC()
		r.ExpiresAt = &t
	}
	return r, err
}

// ReadDropGrantResult reads the one immutable grant of this effect family. It
// returns its identifier after revocation too; it grants no current view access.
func (s *Store) ReadDropGrantResult(ctx context.Context, operation string) (drop.GrantID, error) {
	a, err := readDropAttempt(ctx, s.db, operation)
	if err != nil {
		return "", err
	}
	return readDropGrantResult(ctx, s.db, a.AttemptOperationID)
}
func readDropGrantResult(ctx context.Context, q dataQuerier, attempt string) (drop.GrantID, error) {
	var id drop.GrantID
	err := q.QueryRowContext(ctx, "SELECT g.id FROM drop_grants g JOIN drop_attempts a ON a.operation_id=g.operation_id WHERE a.attempt_operation_id=? AND g.kind='view'", attempt).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}
