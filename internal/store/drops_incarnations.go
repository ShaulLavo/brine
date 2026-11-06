package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
)

type DropIncarnation struct {
	ID                   drop.IncarnationID
	Name                 drop.Name
	UploadID             string
	StateVersion         uint64 // Resource mutations only; visits have independent monotone bookkeeping.
	Visibility           drop.Visibility
	Kind                 drop.Kind
	Lifetime             drop.LifetimeState
	ExpandedBytes, Files int64
}

func readDropIncarnation(ctx context.Context, q dataQuerier, id drop.IncarnationID) (DropIncarnation, error) {
	var d DropIncarnation
	var created, window, ttl int64
	var visit sql.NullInt64
	err := q.QueryRowContext(ctx, "SELECT id,name,upload_id,state,state_version,visibility,kind,created_ns,window_ns,last_visit_ns,pinned,ttl_ns,expanded_bytes,files FROM drop_incarnations WHERE id=?", id).Scan(&d.ID, &d.Name, &d.UploadID, &d.Lifetime.State, &d.StateVersion, &d.Visibility, &d.Kind, &created, &window, &visit, &d.Lifetime.Lifetime.Pinned, &ttl, &d.ExpandedBytes, &d.Files)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	d.Lifetime.Lifetime.CreatedAt, d.Lifetime.Lifetime.WindowStart = time.Unix(0, created).UTC(), time.Unix(0, window).UTC()
	if visit.Valid {
		d.Lifetime.LastVisit = time.Unix(0, visit.Int64).UTC()
	}
	d.Lifetime.TTL = time.Duration(ttl)
	return d, nil
}

func (s *Store) ReadDropIncarnation(ctx context.Context, id drop.IncarnationID) (DropIncarnation, error) {
	return readDropIncarnation(ctx, s.db, id)
}

func admittedDropMutation(ctx context.Context, tx *sql.Tx, operation string) (drop.Plan, DropAttempt, error) {
	op, err := dropOperation(ctx, tx, operation)
	if err != nil {
		return drop.Plan{}, DropAttempt{}, err
	}
	a, err := readDropAttempt(ctx, tx, operation)
	if err != nil {
		return drop.Plan{}, a, err
	}
	if !a.Admitted || op.State != ops.Preflight || op.Kind != ops.DropApply && op.Kind != ops.DropResolve {
		return drop.Plan{}, a, ErrConflict
	}
	p, err := loadDropPlan(ctx, tx, a.PlanID)
	if err == nil && p.Requester != op.Requester {
		return drop.Plan{}, a, ErrConflict
	}
	return p, a, err
}

// CommitDropLifetime and BeginDropDisposal share the incarnation transaction
// with visits, so an observation cannot revive expiry or race revocation.
func (s *Store) CommitDropLifetime(ctx context.Context, operation string, version uint64, now time.Time) error {
	if !dropVersion(version) || !dropTime(now) {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		p, _, e := admittedDropMutation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		d, e := readDropIncarnation(ctx, tx, p.Incarnation)
		if e != nil {
			return false, e
		}
		if p.StateVersion != version || d.StateVersion != version {
			return false, ErrConflict
		}
		state, e := changedDropLifetime(p.Action, d.Lifetime, now)
		if e != nil {
			return false, e
		}
		if e = dropChanged(tx.ExecContext(ctx, "UPDATE drop_incarnations SET pinned=?,window_ns=?,state_version=state_version+1 WHERE id=? AND state_version=?", state.Lifetime.Pinned, state.Lifetime.WindowStart.UnixNano(), d.ID, version)); e != nil {
			return false, e
		}
		return true, recordDropMutation(ctx, tx, operation, d.ID, version+1)
	})
	return err
}

func changedDropLifetime(action drop.Action, state drop.LifetimeState, now time.Time) (drop.LifetimeState, error) {
	if action == drop.Keep {
		return state.Keep(func() time.Time { return now })
	}
	if action == drop.Expire {
		return state.Expire(func() time.Time { return now })
	}
	return state, ErrConflict
}

func (s *Store) BeginDropDisposal(ctx context.Context, operation string, version uint64, now time.Time) error {
	if !dropVersion(version) || !dropTime(now) {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) { return true, beginDropDisposal(ctx, tx, operation, version, now) })
	return err
}

func beginDropDisposal(ctx context.Context, tx *sql.Tx, operation string, version uint64, now time.Time) error {
	p, attempt, err := admittedDropMutation(ctx, tx, operation)
	if err != nil {
		return err
	}
	d, err := readDropIncarnation(ctx, tx, p.Incarnation)
	if err != nil {
		return err
	}
	if d.Lifetime.State == drop.Disposing && d.StateVersion == version+1 {
		var owner string
		if err = tx.QueryRowContext(ctx, "SELECT attempt_operation_id FROM drop_disposals WHERE incarnation_id=? AND deny_version=?", d.ID, version+1).Scan(&owner); err != nil || owner != attempt.AttemptOperationID {
			return ErrConflict
		}
		return nil
	}
	if p.StateVersion != version || d.StateVersion != version || d.Lifetime.State != drop.Live {
		return ErrConflict
	}
	if p.Action == drop.TTLDispose {
		if _, err = d.Lifetime.BeginTTLDisposal(func() time.Time { return now }); err != nil {
			return err
		}
	} else if p.Action != drop.Delete {
		return ErrConflict
	}
	if err = dropChanged(tx.ExecContext(ctx, "UPDATE drop_incarnations SET state='disposing',state_version=state_version+1 WHERE id=? AND state_version=?", d.ID, version)); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO drop_disposals VALUES(?,?,?)", attempt.AttemptOperationID, d.ID, version+1); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE drop_grants SET revoked=1 WHERE incarnation_id=? AND revoked=0", d.ID)
	return err
}

// RenewDropVisit changes monotone bookkeeping, not the resource version bound by plans.
func (s *Store) RenewDropVisit(ctx context.Context, id drop.IncarnationID, version uint64, visit drop.Visit, now time.Time) error {
	if !dropVersion(version) || !dropTime(now) {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		d, e := readDropIncarnation(ctx, tx, id)
		if e != nil {
			return false, e
		}
		if d.StateVersion != version {
			return false, ErrConflict
		}
		if e = dropServingAdmission(ctx, tx, d, now); e != nil {
			return false, e
		}
		state, e := d.Lifetime.Renew(visit, func() time.Time { return now })
		if e != nil {
			return false, e
		}
		return true, dropChanged(tx.ExecContext(ctx, "UPDATE drop_incarnations SET last_visit_ns=? WHERE id=? AND state_version=?", state.LastVisit.UnixNano(), id, version))
	})
	return err
}

func dropServingAdmission(ctx context.Context, q dataQuerier, d DropIncarnation, now time.Time) error {
	if !d.Lifetime.Admitted(func() time.Time { return now }) {
		return ErrConflict
	}
	op, err := dropOperation(ctx, q, d.UploadID)
	if err != nil {
		return err
	}
	in, err := loadDropUploadInput(ctx, q, op.SecretRef)
	if err != nil {
		return err
	}
	return enabledDropGateway(ctx, q, in.GatewayRevision)
}
