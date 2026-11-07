package store

import (
	"context"
	"database/sql"

	"github.com/ShaulLavo/brine/internal/drop"
)

// CompleteDropDisposal requires both a protected drain observation and physical
// absence. Neither a denied row nor a manifest digest alone permits release.
func (s *Store) CompleteDropDisposal(ctx context.Context, operation string) error {
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) { return true, completeDropDisposal(ctx, tx, operation) })
	return err
}
func completeDropDisposal(ctx context.Context, tx *sql.Tx, operation string) error {
	p, a, err := admittedDropMutation(ctx, tx, operation)
	if err != nil {
		return err
	}
	if p.Action != drop.Delete && p.Action != drop.TTLDispose {
		return ErrConflict
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM drop_effects WHERE (attempt_operation_id=? AND step='absence') OR (attempt_operation_id=? AND step='drain')", a.AttemptOperationID, operation).Scan(&count); err != nil || count != 2 {
		return ErrConflict
	}
	var id drop.IncarnationID
	var version uint64
	if err = tx.QueryRowContext(ctx, "SELECT incarnation_id,deny_version FROM drop_disposals WHERE attempt_operation_id=?", a.AttemptOperationID).Scan(&id, &version); err != nil {
		return err
	}
	if id != p.Incarnation || version != p.StateVersion+1 {
		return ErrConflict
	}
	if err = dropChanged(tx.ExecContext(ctx, "UPDATE drop_incarnations SET state='disposed',state_version=state_version+1 WHERE id=? AND state='disposing' AND state_version=?", id, version)); err != nil {
		return err
	}
	d, err := readDropIncarnation(ctx, tx, id)
	if err != nil {
		return err
	}
	if err = dropChanged(tx.ExecContext(ctx, "UPDATE drop_reservations SET released=1 WHERE upload_id=? AND released=0", d.UploadID)); err != nil {
		return err
	}
	return recordDropMutation(ctx, tx, operation, id, version+1)
}

func (s *Store) BeginDropReap(ctx context.Context, operation string) error {
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		p, a, e := admittedDropMutation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if p.Action != drop.ReapUpload {
			return false, ErrConflict
		}
		var owner string
		if e = tx.QueryRowContext(ctx, "SELECT attempt_operation_id FROM drop_reaps WHERE upload_id=?", p.Payload.ReapUpload.UploadID).Scan(&owner); e != nil || owner != a.AttemptOperationID {
			return false, ErrConflict
		}
		u, e := readDropUpload(ctx, tx, string(p.Payload.ReapUpload.UploadID))
		if e != nil {
			return false, e
		}
		if u.ConsumerOperationID != "" {
			return false, ErrConflict
		}
		if u.State == "reaping" || u.State == "reaped" {
			return true, nil
		}
		return true, dropChanged(tx.ExecContext(ctx, "UPDATE drop_uploads SET state='reaping',version=version+1 WHERE id=? AND state IN ('prepared','awaiting_input')", u.ID))
	})
	return err
}
func (s *Store) CompleteDropReap(ctx context.Context, operation string) error {
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		p, a, e := admittedDropMutation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if p.Action != drop.ReapUpload {
			return false, ErrConflict
		}
		var count int
		if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM drop_effects WHERE attempt_operation_id=? AND step='absence'", a.AttemptOperationID).Scan(&count); e != nil || count != 1 {
			return false, ErrConflict
		}
		u, e := readDropUpload(ctx, tx, string(p.Payload.ReapUpload.UploadID))
		if e != nil {
			return false, e
		}
		if u.ConsumerOperationID != "" || u.State != "reaping" {
			return false, ErrConflict
		}
		if e = abandonReapedDrop(ctx, tx, u); e != nil {
			return false, e
		}
		if e = dropChanged(tx.ExecContext(ctx, "UPDATE drop_uploads SET state='reaped',version=version+1 WHERE id=? AND state='reaping'", u.ID)); e != nil {
			return false, e
		}
		return true, dropChanged(tx.ExecContext(ctx, "UPDATE drop_reservations SET released=1 WHERE upload_id=? AND released=0", u.ID))
	})
	return err
}
func validateDropReapCompletion(ctx context.Context, tx *sql.Tx, p drop.Plan, a DropAttempt) error {
	u, err := readDropUpload(ctx, tx, string(p.Payload.ReapUpload.UploadID))
	if err != nil {
		return err
	}
	if u.State != "reaped" || u.ConsumerOperationID != "" {
		return ErrConflict
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM drop_effects WHERE attempt_operation_id=? AND step='absence'", a.AttemptOperationID).Scan(&count); err != nil || count != 1 {
		return ErrConflict
	}
	return nil
}

func abandonReapedDrop(ctx context.Context, tx *sql.Tx, u DropUpload) error {
	if u.Preparation == nil {
		return nil
	}
	return dropChanged(tx.ExecContext(ctx, "UPDATE drop_incarnations SET state='abandoned',state_version=state_version+1 WHERE id=? AND state='planned' AND state_version=1", u.Preparation.Incarnation))
}
