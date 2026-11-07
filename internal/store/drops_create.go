package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
)

func claimPreparedDrop(ctx context.Context, tx *sql.Tx, p drop.Plan, operation string) error {
	u, err := readDropUpload(ctx, tx, string(p.Payload.Create.UploadID))
	if err != nil {
		return err
	}
	if err = matchDropPreparationPlan(ctx, tx, p, u); err != nil {
		return err
	}
	op, outcome, err := successfulDropPreparation(ctx, tx, u.ID)
	if err != nil {
		return err
	}
	if err = validateDropPreparationCompletion(ctx, tx, op, outcome); err != nil {
		return err
	}
	if u.ConsumerOperationID != "" {
		if u.ConsumerOperationID == operation {
			return nil
		}
		return ErrConflict
	}
	return dropChanged(tx.ExecContext(ctx, "UPDATE drop_uploads SET consumer_operation_id=?,version=version+1 WHERE id=? AND consumer_operation_id IS NULL", operation, u.ID))
}

// CommitDropCreate requires the sole immutable claim. U7 must first verify and
// durably move the exact sealed tree. The store cannot infer filesystem I/O.
func (s *Store) CommitDropCreate(ctx context.Context, operation string, now time.Time) error {
	if !dropTime(now) {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		p, a, e := admittedDropMutation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if p.Action != drop.Create {
			return false, ErrConflict
		}
		u, e := readDropUpload(ctx, tx, string(p.Payload.Create.UploadID))
		if e != nil {
			return false, e
		}
		if u.ConsumerOperationID != a.AttemptOperationID {
			return false, ErrConflict
		}
		if e = dropChanged(tx.ExecContext(ctx, "UPDATE drop_incarnations SET state='live',state_version=state_version+1,window_ns=? WHERE id=? AND state='planned' AND state_version=?", now.UnixNano(), p.Incarnation, p.StateVersion)); e != nil {
			return false, e
		}
		grant, e := drop.NewGrantID(rand.Reader)
		if e != nil {
			return false, e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO drop_grants(id,incarnation_id,kind,token_sha256,requester,expires_ns,operation_id) VALUES(?,?,'owner',?,?,?,?)", grant, p.Incarnation, p.Payload.Create.TokenSHA256, p.Requester, now.Add(drop.PlanTTL).UnixNano(), operation)
		if e != nil {
			return false, e
		}
		return true, recordDropMutation(ctx, tx, operation, p.Incarnation, p.StateVersion+1)
	})
	return err
}

// ReadDropPreparationReceipt returns only a genuinely successful joined task.
func (s *Store) ReadDropPreparationReceipt(ctx context.Context, upload string) (ops.DropPreparationReceipt, error) {
	_, outcome, err := successfulDropPreparation(ctx, s.db, upload)
	if err != nil {
		return ops.DropPreparationReceipt{}, err
	}
	return ops.DecodeDropPreparationReceipt(outcome.Receipt)
}

// RecordDropEffect stores a qualified executor observation after its journaled intent.
// It grants no filesystem, gateway, process or provider authority by itself.
func (s *Store) RecordDropEffect(ctx context.Context, operation, step string, raw []byte) error {
	if len(raw) == 0 || len(raw) > 8192 || !json.Valid(raw) {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		_, a, e := admittedDropMutation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if step != "content" && step != "absence" && step != "drain" {
			return false, ErrInvalid
		}
		owner := a.AttemptOperationID
		if step == "drain" {
			owner = operation
		}
		var old []byte
		e = tx.QueryRowContext(ctx, "SELECT canonical FROM drop_effects WHERE attempt_operation_id=? AND step=?", owner, step).Scan(&old)
		if e == nil && string(old) != string(raw) {
			return false, ErrConflict
		}
		if e == nil {
			return true, nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return false, e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO drop_effects VALUES(?,?,?,?)", owner, step, raw, digest(raw))
		return true, e
	})
	return err
}

func successfulDropPreparation(ctx context.Context, q dataQuerier, upload string) (ops.Operation, ops.TaskOutcome, error) {
	var id string
	err := q.QueryRowContext(ctx, "SELECT o.id FROM operations o JOIN drop_attempts a ON a.operation_id=o.id WHERE a.attempt_operation_id=? AND a.is_upload=1 AND o.state='succeeded'", upload).Scan(&id)
	if err != nil {
		return ops.Operation{}, ops.TaskOutcome{}, ErrConflict
	}
	op, err := dropOperation(ctx, q, id)
	if err != nil {
		return op, ops.TaskOutcome{}, err
	}
	var raw []byte
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM operation_outcomes WHERE operation_id=?", id).Scan(&raw); err != nil {
		return op, ops.TaskOutcome{}, err
	}
	outcome, err := ops.DecodeTaskOutcome(op, raw)
	return op, outcome, err
}
