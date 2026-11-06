package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
	"modernc.org/sqlite"
)

// DropLimits are current operator limits, supplied by trusted composition under
// the host guard. These counters bound owned metadata, not other disk writers.
type DropLimits struct {
	Names, Plans, Uploads, Live, Grants int64
	Bytes, Inodes                       int64
}

func (l DropLimits) valid() bool {
	for _, n := range []int64{l.Names, l.Plans, l.Uploads, l.Live, l.Grants} {
		if n <= 0 || n > 1000000 {
			return false
		}
	}
	return l.Bytes > 0 && l.Bytes <= 1<<60 && l.Inodes > 0 && l.Inodes <= 1<<60
}

// DropAdmission carries freshly checked bindings, not a caller-asserted grant.
// Persistence of these values is never proof of policy, filesystem or host I/O.
type DropAdmission struct {
	Requester, TargetHash, PolicyHash, GatewayRevision string
	Now                                                time.Time
	Limits                                             DropLimits
}

func (a DropAdmission) valid() bool {
	return dropRequester.MatchString(a.Requester) && digestPattern.MatchString(a.TargetHash) && digestPattern.MatchString(a.PolicyHash) && digestPattern.MatchString(a.GatewayRevision) && dropTime(a.Now) && a.Limits.valid()
}

func dropTime(t time.Time) bool {
	return !t.IsZero() && t.UTC().Year() >= 1678 && t.UTC().Year() <= 2261
}

func dropWrite[T any](ctx context.Context, s *Store, fn func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	if s.readOnly {
		return zero, ErrInvalid
	}
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback() }()
	value, err := fn(tx)
	if err != nil {
		return zero, dropSQLError(err)
	}
	if err = tx.Commit(); err != nil {
		return zero, dropSQLError(err)
	}
	return value, nil
}

func dropSQLError(err error) error {
	var e *sqlite.Error
	if errors.As(err, &e) && e.Code()&255 == 19 {
		return errors.Join(ErrConflict, err)
	}
	return err
}

func dropOperation(ctx context.Context, q dataQuerier, id string) (ops.Operation, error) {
	return scanOperation(q.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
}

func dropChanged(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

func dropVersion(v uint64) bool { return v > 0 && v < math.MaxInt64 }

func dropPlanAdmission(p drop.Plan, a DropAdmission) error {
	if !a.valid() || p.Requester != a.Requester || p.TargetHash != a.TargetHash || p.PolicyHash != a.PolicyHash || p.GatewayRevision != a.GatewayRevision || !dropTime(p.CreatedAt) || !dropTime(p.ExpiresAt) || a.Now.Before(p.CreatedAt) || !a.Now.Before(p.ExpiresAt) {
		return ErrConflict
	}
	return nil
}
