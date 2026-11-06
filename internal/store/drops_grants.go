package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
)

type DropGrant struct {
	ID                                  drop.GrantID
	Incarnation                         drop.IncarnationID
	Kind                                string
	TokenSHA256, Requester, OperationID string
	ExpiresAt                           time.Time
	Revoked                             bool
}

// CreateDropViewGrant accepts only the admitted share plan's hash, never a raw
// token. One immutable grant belongs to that exact operation.
func (s *Store) CreateDropViewGrant(ctx context.Context, operation string, version uint64, now time.Time, limits DropLimits) (DropGrant, error) {
	if !dropVersion(version) || !dropTime(now) || !limits.valid() {
		return DropGrant{}, ErrInvalid
	}
	return dropWrite(ctx, s, func(tx *sql.Tx) (DropGrant, error) {
		return createDropViewGrant(ctx, tx, operation, version, now, limits)
	})
}

func createDropViewGrant(ctx context.Context, tx *sql.Tx, operation string, version uint64, now time.Time, limits DropLimits) (DropGrant, error) {
	p, _, err := admittedDropMutation(ctx, tx, operation)
	if err != nil {
		return DropGrant{}, err
	}
	if p.Action != drop.Share || p.StateVersion != version {
		return DropGrant{}, ErrConflict
	}
	d, err := readDropIncarnation(ctx, tx, p.Incarnation)
	if err != nil {
		return DropGrant{}, err
	}
	if d.StateVersion != version || !d.Lifetime.Admitted(func() time.Time { return now }) {
		return DropGrant{}, ErrConflict
	}
	var count int64
	// Retained revoked/consumed rows count too. Churn cannot bypass the hard bound.
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM drop_grants WHERE incarnation_id=?", d.ID).Scan(&count); err != nil {
		return DropGrant{}, err
	}
	if count >= limits.Grants {
		return DropGrant{}, ErrConflict
	}
	id, err := drop.NewGrantID(rand.Reader)
	if err != nil {
		return DropGrant{}, err
	}
	grant := DropGrant{ID: id, Incarnation: d.ID, Kind: "view", TokenSHA256: p.Payload.Share.TokenSHA256, Requester: p.Requester, OperationID: operation, ExpiresAt: now.Add(p.Payload.Share.GrantTTL)}
	if !dropTime(grant.ExpiresAt) {
		return DropGrant{}, ErrInvalid
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO drop_grants(id,incarnation_id,kind,token_sha256,requester,expires_ns,operation_id) VALUES(?,?,'view',?,?,?,?)", id, d.ID, grant.TokenSHA256, p.Requester, grant.ExpiresAt.UnixNano(), operation); err != nil {
		return DropGrant{}, err
	}
	if err = recordDropMutation(ctx, tx, operation, d.ID, version+1); err != nil {
		return DropGrant{}, err
	}
	err = dropChanged(tx.ExecContext(ctx, "UPDATE drop_incarnations SET state_version=state_version+1 WHERE id=? AND state_version=?", d.ID, version))
	return grant, err
}

func (s *Store) RevokeDropGrant(ctx context.Context, operation string, version uint64, now time.Time) error {
	if !dropVersion(version) || !dropTime(now) {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		p, _, e := admittedDropMutation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if p.Action != drop.RevokeShare || p.StateVersion != version {
			return false, ErrConflict
		}
		d, e := readDropIncarnation(ctx, tx, p.Incarnation)
		if e != nil {
			return false, e
		}
		if d.StateVersion != version || !d.Lifetime.Admitted(func() time.Time { return now }) {
			return false, ErrConflict
		}
		if e = dropChanged(tx.ExecContext(ctx, "UPDATE drop_grants SET revoked=1 WHERE id=? AND incarnation_id=? AND kind='view' AND revoked=0", p.Payload.RevokeShare.GrantID, d.ID)); e != nil {
			return false, e
		}
		if e = recordDropMutation(ctx, tx, operation, d.ID, version+1); e != nil {
			return false, e
		}
		return true, dropChanged(tx.ExecContext(ctx, "UPDATE drop_incarnations SET state_version=state_version+1 WHERE id=? AND state_version=?", d.ID, version))
	})
	return err
}

// ConsumeDropGrant is a narrow one-use bookkeeping transaction. U9/U10 must
// authenticate the origin/session separately. A name or hash grants no authority.
func (s *Store) ConsumeDropGrant(ctx context.Context, id drop.IncarnationID, kind, hash, requester string, now time.Time) (drop.GrantID, error) {
	if (kind != "owner" && kind != "view") || !digestPattern.MatchString(hash) || !dropRequester.MatchString(requester) || !dropTime(now) {
		return "", ErrInvalid
	}
	return dropWrite(ctx, s, func(tx *sql.Tx) (drop.GrantID, error) {
		d, err := readDropIncarnation(ctx, tx, id)
		if err != nil {
			return "", err
		}
		if err = dropServingAdmission(ctx, tx, d, now); err != nil {
			return "", err
		}
		var grant drop.GrantID
		err = tx.QueryRowContext(ctx, "SELECT id FROM drop_grants WHERE incarnation_id=? AND kind=? AND token_sha256=? AND requester=? AND revoked=0 AND consumed_ns IS NULL AND expires_ns>?", id, kind, hash, requester, now.UnixNano()).Scan(&grant)
		if err != nil {
			return "", ErrConflict
		}
		return grant, dropChanged(tx.ExecContext(ctx, "UPDATE drop_grants SET consumed_ns=? WHERE id=? AND consumed_ns IS NULL", now.UnixNano(), grant))
	})
}
