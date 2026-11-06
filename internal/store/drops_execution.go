package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
)

func (s *Store) LoadDropUploadInput(ctx context.Context, id string) (DropUploadInput, error) {
	return loadDropUploadInput(ctx, s.db, id)
}

// DropChunk is one bounded immutable append intent. A committed replay must
// still verify its exact owned bytes at the filesystem boundary.
type DropChunk struct {
	Offset    int64  `json:"offset"`
	Length    int64  `json:"length"`
	Digest    string `json:"digest"`
	Committed bool   `json:"committed"`
}

func dropChunk(ctx context.Context, q dataQuerier, upload string, offset int64) (DropChunk, error) {
	c := DropChunk{Offset: offset}
	err := q.QueryRowContext(ctx, "SELECT length,digest,committed FROM drop_chunks WHERE upload_id=? AND offset=?", upload, offset).Scan(&c.Length, &c.Digest, &c.Committed)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}
func (s *Store) BeginDropChunk(ctx context.Context, operation, requester string, c DropChunk) (DropChunk, error) {
	if c.Offset < 0 || c.Offset%(1<<20) != 0 || c.Length <= 0 || c.Length > 1<<20 || !digestPattern.MatchString(c.Digest) || c.Committed {
		return c, ErrInvalid
	}
	return dropWrite(ctx, s, func(tx *sql.Tx) (DropChunk, error) { return beginDropChunk(ctx, tx, operation, requester, c) })
}
func beginDropChunk(ctx context.Context, tx *sql.Tx, operation, requester string, c DropChunk) (DropChunk, error) {
	op, a, err := dropUploadTask(ctx, tx, operation)
	if err != nil {
		return c, err
	}
	if !a.Admitted || op.Requester != requester {
		return c, ErrConflict
	}
	upload := a.AttemptOperationID
	u, err := readDropUpload(ctx, tx, upload)
	if err != nil {
		return c, err
	}
	in, err := loadDropUploadInput(ctx, tx, op.SecretRef)
	if err != nil {
		return c, err
	}
	want := min(int64(1<<20), in.InputBytes-c.Offset)
	if u.State != "awaiting_input" || u.CommittedLength < c.Offset || c.Length != want {
		return c, ErrConflict
	}
	old, err := dropChunk(ctx, tx, upload, c.Offset)
	if err == nil {
		if old.Length != c.Length || old.Digest != c.Digest {
			return c, ErrConflict
		}
		return old, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return c, err
	}
	if u.CommittedLength != c.Offset {
		return c, ErrConflict
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO drop_chunks(upload_id,offset,length,digest) VALUES(?,?,?,?)", upload, c.Offset, c.Length, c.Digest)
	return c, err
}
func (s *Store) CommitDropChunk(ctx context.Context, operation string, c DropChunk) error {
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		_, a, e := dropUploadTask(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if !a.Admitted {
			return false, ErrConflict
		}
		upload := a.AttemptOperationID
		old, e := dropChunk(ctx, tx, upload, c.Offset)
		if e != nil {
			return false, e
		}
		if old.Length != c.Length || old.Digest != c.Digest {
			return false, ErrConflict
		}
		if old.Committed {
			return true, nil
		}
		if e = dropChanged(tx.ExecContext(ctx, "UPDATE drop_uploads SET committed_length=?,version=version+1 WHERE id=? AND committed_length=? AND state='awaiting_input'", c.Offset+c.Length, upload, c.Offset)); e != nil {
			return false, e
		}
		return true, dropChanged(tx.ExecContext(ctx, "UPDATE drop_chunks SET committed=1 WHERE upload_id=? AND offset=? AND committed=0", upload, c.Offset))
	})
	return err
}

// RecordDropUploadFiles stores descriptor-derived identities before any append.
func (s *Store) RecordDropUploadFiles(ctx context.Context, operation string, raw []byte) error {
	return s.recordDropEvidence(ctx, operation, raw, false)
}
func (s *Store) RecordDropSeal(ctx context.Context, operation string, raw []byte) error {
	return s.recordDropEvidence(ctx, operation, raw, true)
}
func (s *Store) recordDropEvidence(ctx context.Context, operation string, raw []byte, seal bool) error {
	limit := 8192
	if seal {
		limit = 4 << 20
	}
	if len(raw) == 0 || len(raw) > limit || !json.Valid(raw) {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		_, a, e := dropUploadTask(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if !a.Admitted {
			return false, ErrConflict
		}
		return true, writeDropEvidence(ctx, tx, a.AttemptOperationID, raw, seal)
	})
	return err
}
func writeDropEvidence(ctx context.Context, tx *sql.Tx, operation string, raw []byte, seal bool) error {
	query, insert := "SELECT canonical FROM drop_upload_files WHERE upload_id=?", "INSERT INTO drop_upload_files VALUES(?,?,?)"
	if seal {
		query, insert = "SELECT canonical FROM drop_seals WHERE upload_id=?", "INSERT INTO drop_seals VALUES(?,?,?)"
	}
	var old []byte
	err := tx.QueryRowContext(ctx, query, operation).Scan(&old)
	if err == nil {
		if !bytes.Equal(old, raw) {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.ExecContext(ctx, insert, operation, raw, digest(raw))
	return err
}
func (s *Store) ReadDropUploadEvidence(ctx context.Context, operation string, seal bool) ([]byte, error) {
	query := "SELECT canonical,digest FROM drop_upload_files WHERE upload_id=?"
	if seal {
		query = "SELECT canonical,digest FROM drop_seals WHERE upload_id=?"
	}
	var raw []byte
	var hash string
	err := s.db.QueryRowContext(ctx, query, operation).Scan(&raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if digest(raw) != hash {
		return nil, &IntegrityError{}
	}
	return raw, nil
}
func validateDropPreparationCompletion(ctx context.Context, tx *sql.Tx, op ops.Operation, outcome ops.TaskOutcome) error {
	r, err := ops.DecodeDropPreparationReceipt(outcome.Receipt)
	if err != nil || r.OperationID != op.ID || r.PlanID != op.SecretRef || r.RecoveryOf != op.RecoveryOf {
		return ErrConflict
	}
	a, err := readDropAttempt(ctx, tx, op.ID)
	if err != nil || a.AttemptOperationID != r.UploadID || !a.Admitted {
		return ErrConflict
	}
	u, err := readDropUpload(ctx, tx, r.UploadID)
	if err != nil {
		return err
	}
	if u.Preparation == nil || u.State != "prepared" || u.PreparationDigest != r.PreparationDigest || u.Preparation.SealDigest != r.SealDigest || u.Preparation.TreeDigest != r.TreeDigest || u.Preparation.Name != r.Name || u.Preparation.Incarnation != r.Incarnation {
		return ErrConflict
	}
	var seal, files string
	if err = tx.QueryRowContext(ctx, "SELECT s.digest,f.digest FROM drop_seals s JOIN drop_upload_files f USING(upload_id) WHERE upload_id=?", r.UploadID).Scan(&seal, &files); err != nil || seal != r.SealDigest {
		return ErrConflict
	}
	var committed int64
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(sum(length),0) FROM drop_chunks WHERE upload_id=? AND committed=1", r.UploadID).Scan(&committed); err != nil || committed != u.CommittedLength {
		return ErrConflict
	}
	return nil
}

func isDropUploadAttempt(ctx context.Context, q dataQuerier, id string) bool {
	a, err := readDropAttempt(ctx, q, id)
	return err == nil && a.IsUpload
}
func dropUploadTask(ctx context.Context, q dataQuerier, id string) (ops.Operation, DropAttempt, error) {
	op, err := dropOperation(ctx, q, id)
	if err != nil {
		return op, DropAttempt{}, err
	}
	a, err := readDropAttempt(ctx, q, id)
	if err != nil {
		return op, a, err
	}
	if !a.IsUpload || op.State != ops.Preflight || op.Kind != ops.DropUploadPrepare && op.Kind != ops.DropResolve {
		return op, a, ErrConflict
	}
	return op, a, nil
}

// AppendDropUploadEvent joins phase intent/settlement to the real upload family.
func (s *Store) AppendDropUploadEvent(ctx context.Context, operation string, p ops.DropUploadPayload) error {
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		op, a, e := dropUploadTask(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if !a.Admitted || p.UploadID != a.AttemptOperationID || p.PlanID != op.SecretRef {
			return false, ErrConflict
		}
		raw, e := json.Marshal(p)
		if e != nil {
			return false, e
		}
		_, e = appendEvent(ctx, tx, operation, ops.Event{Kind: "drop_upload", Payload: raw})
		return true, e
	})
	return err
}
func validateStoredDropUploadEvent(ctx context.Context, tx *sql.Tx, op ops.Operation, event ops.Event) error {
	_, a, err := dropUploadTask(ctx, tx, op.ID)
	if err != nil {
		return err
	}
	var p ops.DropUploadPayload
	if json.Unmarshal(event.Payload, &p) != nil || !a.Admitted || p.UploadID != a.AttemptOperationID || p.PlanID != op.SecretRef {
		return ErrConflict
	}
	return nil
}
