package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
)

// DropCapacity is a fresh observation of a pinned filesystem. Free-space floors
// are admission observations, not physical quotas against unrelated writers.
type DropCapacity struct {
	Filesystem                                                   string
	AvailableBytes, AvailableInodes, ReserveBytes, ReserveInodes int64
}

func (c DropCapacity) valid() bool {
	return digestPattern.MatchString(c.Filesystem) && c.AvailableBytes >= 0 && c.AvailableInodes >= 0 && c.ReserveBytes >= 0 && c.ReserveInodes >= 0
}

type DropUpload struct {
	ID, PlanID, State                      string
	Version                                uint64
	CommittedLength                        int64
	ExpiresAt, PinUntil                    time.Time
	Preparation                            *DropPreparation
	PreparationDigest, ConsumerOperationID string
}

// DropPreparation records bounded metadata supplied after local preparation.
// SealDigest selects U7's protected file/device evidence; it does not prove it.
// Until a genuine preparation task receipt exists, create admission refuses.
type DropPreparation struct {
	Directories   int64              `json:"directories,omitempty"`
	UploadID      drop.UploadID      `json:"upload_id"`
	Name          drop.Name          `json:"name"`
	Incarnation   drop.IncarnationID `json:"incarnation"`
	SealDigest    string             `json:"seal_digest"`
	TreeDigest    string             `json:"tree_digest"`
	ExpandedBytes int64              `json:"expanded_bytes"`
	Files         int64              `json:"files"`
	CreatedAt     time.Time          `json:"created_at"`
	TTL           time.Duration      `json:"ttl"`
}

func (p DropPreparation) valid() bool {
	_, err := drop.ParseIncarnation(string(p.Incarnation))
	return err == nil && digestPattern.MatchString(p.SealDigest) && digestPattern.MatchString(p.TreeDigest) && p.ExpandedBytes >= 0 && p.ExpandedBytes <= 64<<20 && p.Files > 0 && p.Directories >= 0 && p.Files+p.Directories <= 10000 && dropTime(p.CreatedAt) && p.TTL > 0
}

// AdmitDropUpload reserves archive plus maximum expansion and inodes atomically.
// An expired reservation is retained until qualified reap, including after death.
func (s *Store) AdmitDropUpload(ctx context.Context, operation string, a DropAdmission, c DropCapacity) (DropUpload, error) {
	if !a.valid() || !c.valid() {
		return DropUpload{}, ErrInvalid
	}
	return dropWrite(ctx, s, func(tx *sql.Tx) (DropUpload, error) { return admitDropUpload(ctx, tx, operation, a, c) })
}

func admitDropUpload(ctx context.Context, tx *sql.Tx, operation string, a DropAdmission, c DropCapacity) (DropUpload, error) {
	op, attempt, err := dropUploadTask(ctx, tx, operation)
	if err != nil {
		return DropUpload{}, err
	}
	in, err := loadDropUploadInput(ctx, tx, op.SecretRef)
	if err != nil {
		return DropUpload{}, err
	}
	if op.Requester != in.Requester || a.Requester != in.Requester || a.TargetHash != in.TargetHash || a.PolicyHash != in.PolicyHash || a.GatewayRevision != in.GatewayRevision {
		return DropUpload{}, ErrConflict
	}
	old, err := readDropUpload(ctx, tx, attempt.AttemptOperationID)
	if err == nil {
		if op.Kind == ops.DropResolve {
			_, err = tx.ExecContext(ctx, "UPDATE drop_attempts SET admitted=1 WHERE operation_id=?", op.ID)
		}
		return old, err
	}
	if op.Kind == ops.DropResolve {
		return DropUpload{}, ErrConflict
	}
	if !errors.Is(err, ErrNotFound) {
		return DropUpload{}, err
	}
	if a.Now.Before(in.CreatedAt) || !a.Now.Before(in.ExpiresAt) {
		return DropUpload{}, ErrConflict
	}
	if err = enabledDropGateway(ctx, tx, a.GatewayRevision); err != nil {
		return DropUpload{}, err
	}
	if err = reserveDropCapacity(ctx, tx, in, c, a.Limits); err != nil {
		return DropUpload{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO drop_uploads VALUES(?,?,'awaiting_input',1,0,?,?,NULL,NULL,NULL)", op.ID, op.SecretRef, in.ExpiresAt.UnixNano(), in.ExpiresAt.UnixNano())
	if err != nil {
		return DropUpload{}, err
	}
	promiseBytes, promiseInodes := dropUploadPromise(in)
	if _, err = tx.ExecContext(ctx, "INSERT INTO drop_reservations(upload_id,filesystem,bytes,inodes) VALUES(?,?,?,?)", op.ID, c.Filesystem, promiseBytes, promiseInodes); err != nil {
		return DropUpload{}, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE drop_attempts SET admitted=1 WHERE operation_id=?", op.ID); err != nil {
		return DropUpload{}, err
	}
	return readDropUpload(ctx, tx, operation)
}

func reserveDropCapacity(ctx context.Context, tx *sql.Tx, in DropUploadInput, c DropCapacity, l DropLimits) error {
	var totalBytes, totalInodes, uploads, bytes, inodes int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(sum(CASE r.released WHEN 1 THEN 0 ELSE COALESCE(m.bytes,r.bytes) END),0),COALESCE(sum(CASE r.released WHEN 1 THEN 7 ELSE COALESCE(m.inodes,r.inodes) END),0),COALESCE(sum(r.released=0),0) FROM drop_reservations r LEFT JOIN drop_materialized_usage m USING(upload_id)").Scan(&totalBytes, &totalInodes, &uploads); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(sum(COALESCE(m.bytes,r.bytes)),0),COALESCE(sum(COALESCE(m.inodes,r.inodes)),0) FROM drop_reservations r LEFT JOIN drop_materialized_usage m USING(upload_id) WHERE r.filesystem=? AND r.released=0", c.Filesystem).Scan(&bytes, &inodes); err != nil {
		return err
	}
	// Global owned-write limits and filesystem-specific observed floors differ.
	need, needInodes := dropUploadPromise(in)
	if uploads >= l.Uploads || totalBytes > l.Bytes-need || totalInodes > l.Inodes-needInodes || c.ReserveBytes > c.AvailableBytes || c.ReserveInodes > c.AvailableInodes {
		return ErrConflict
	}
	if need > c.AvailableBytes-c.ReserveBytes || bytes > c.AvailableBytes-c.ReserveBytes-need || needInodes > c.AvailableInodes-c.ReserveInodes || inodes > c.AvailableInodes-c.ReserveInodes-needInodes {
		return ErrConflict
	}
	return nil
}

func readDropUpload(ctx context.Context, q dataQuerier, id string) (DropUpload, error) {
	var u DropUpload
	var expiry, pin int64
	var raw []byte
	var preparation, consumer sql.NullString
	err := q.QueryRowContext(ctx, "SELECT id,plan_id,state,version,committed_length,expires_ns,pin_until_ns,preparation,preparation_digest,consumer_operation_id FROM drop_uploads WHERE id=?", id).Scan(&u.ID, &u.PlanID, &u.State, &u.Version, &u.CommittedLength, &expiry, &pin, &raw, &preparation, &consumer)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, err
	}
	u.ExpiresAt, u.PinUntil = time.Unix(0, expiry).UTC(), time.Unix(0, pin).UTC()
	u.PreparationDigest, u.ConsumerOperationID = preparation.String, consumer.String
	if raw == nil {
		return u, nil
	}
	var p DropPreparation
	if json.Unmarshal(raw, &p) != nil || !p.valid() || digest(raw) != preparation.String || string(p.UploadID) != u.ID {
		return u, &IntegrityError{}
	}
	canonical, err := json.Marshal(p)
	if err != nil || !bytes.Equal(canonical, raw) {
		return u, &IntegrityError{}
	}
	u.Preparation = &p
	return u, nil
}

func (s *Store) ReadDropUpload(ctx context.Context, id string) (DropUpload, error) {
	return readDropUpload(ctx, s.db, id)
}

// CommitDropUploadLength commits only observed durable length. U6 must journal
// chunk intent and reconcile the exact owned tail before calling this method.
func (s *Store) CommitDropUploadLength(ctx context.Context, operation string, version uint64, from, to int64) error {
	if !dropVersion(version) || from < 0 || to <= from || to-from > 1<<20 {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		op, e := dropOperation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		in, e := loadDropUploadInput(ctx, tx, op.SecretRef)
		if e != nil {
			return false, e
		}
		if op.Kind != ops.DropUploadPrepare || op.State != ops.Preflight || to > in.InputBytes {
			return false, ErrConflict
		}
		return true, dropChanged(tx.ExecContext(ctx, "UPDATE drop_uploads SET committed_length=?,version=version+1 WHERE id=? AND version=? AND committed_length=? AND state='awaiting_input'", to, operation, version, from))
	})
	return err
}

// RecordDropPreparation burns a name and immutable incarnation in one write.
// This is preparation metadata, not a successful upload executor receipt.
func (s *Store) RecordDropPreparation(ctx context.Context, operation string, version uint64, p DropPreparation, a DropAdmission, ns drop.Namespace) (DropPreparation, error) {
	p.CreatedAt = p.CreatedAt.UTC()
	if !p.valid() || !dropVersion(version) || !a.valid() || p.Name != "" {
		return DropPreparation{}, ErrInvalid
	}
	return dropWrite(ctx, s, func(tx *sql.Tx) (DropPreparation, error) {
		return recordDropPreparation(ctx, tx, operation, version, p, a, ns)
	})
}

func recordDropPreparation(ctx context.Context, tx *sql.Tx, operation string, version uint64, p DropPreparation, a DropAdmission, ns drop.Namespace) (DropPreparation, error) {
	op, attempt, err := dropUploadTask(ctx, tx, operation)
	if err != nil {
		return p, err
	}
	in, err := loadDropUploadInput(ctx, tx, op.SecretRef)
	if err != nil {
		return p, err
	}
	u, err := readDropUpload(ctx, tx, attempt.AttemptOperationID)
	if err != nil {
		return p, err
	}
	if p.UploadID != drop.UploadID(attempt.AttemptOperationID) || !attempt.Admitted || op.Requester != a.Requester || in.Requester != a.Requester || in.TargetHash != a.TargetHash || in.PolicyHash != a.PolicyHash || in.GatewayRevision != a.GatewayRevision || ns.Zone() != in.Zone || u.Version != version || u.State != "awaiting_input" || u.CommittedLength != in.InputBytes || !p.CreatedAt.Equal(a.Now) {
		return p, ErrConflict
	}
	if in.Format == "file" && (p.ExpandedBytes != in.InputBytes || p.Files != 1) {
		return p, ErrConflict
	}
	if err = enabledDropGateway(ctx, tx, a.GatewayRevision); err != nil {
		return p, err
	}
	if err = dropNameCapacity(ctx, tx, a.Limits); err != nil {
		return p, err
	}
	p.Name, err = allocateDropName(ctx, tx, ns, in.Name)
	if err != nil {
		return p, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO drop_incarnations VALUES(?,?,?,'planned',1,'private','static',?,?,NULL,?,?,?,?)", p.Incarnation, p.Name, attempt.AttemptOperationID, p.CreatedAt.UnixNano(), p.CreatedAt.UnixNano(), in.Keep, int64(p.TTL), p.ExpandedBytes, p.Files); err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO drop_names VALUES(?,?,'planned')", p.Name, p.Incarnation); err != nil {
		return p, err
	}
	err = dropChanged(tx.ExecContext(ctx, "UPDATE drop_uploads SET state='prepared',preparation=?,preparation_digest=?,pin_until_ns=MAX(pin_until_ns,?),version=version+1 WHERE id=? AND version=?", raw, digest(raw), a.Now.Add(drop.PlanTTL).UnixNano(), attempt.AttemptOperationID, version))
	if err != nil {
		return p, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO drop_materialized_usage VALUES(?,?,?)", attempt.AttemptOperationID, in.InputBytes+p.ExpandedBytes, p.Files+p.Directories+10)
	return p, err
}

func dropNameCapacity(ctx context.Context, tx *sql.Tx, l DropLimits) error {
	var names, live int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*),COALESCE(sum(state NOT IN ('disposed','abandoned')),0) FROM drop_names").Scan(&names, &live); err != nil {
		return err
	}
	if names >= l.Names || live >= l.Live {
		return ErrConflict
	}
	return nil
}

func allocateDropName(ctx context.Context, tx *sql.Tx, ns drop.Namespace, custom string) (drop.Name, error) {
	var queryErr error
	used := func(name drop.Name) bool {
		var count int
		err := tx.QueryRowContext(ctx, "SELECT count(*) FROM drop_names WHERE name=?", name).Scan(&count)
		if err != nil {
			queryErr = err
		}
		return err != nil || count != 0
	}
	var name drop.Name
	var err error
	if custom != "" {
		name, err = ns.Custom(custom, used)
	} else {
		name, err = ns.Allocate(rand.Reader, used)
	}
	if queryErr != nil {
		return "", queryErr
	}
	return name, err
}

func dropUploadPromise(in DropUploadInput) (int64, int64) {
	if in.Format == "file" {
		return 2 * in.InputBytes, 11
	}
	return in.InputBytes + (64 << 20), 10010
}
