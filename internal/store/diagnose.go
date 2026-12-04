package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ShaulLavo/brine/internal/ops"
)

// OpenReadOnly refuses SQL writes and does not change permissions or schema.
// SQLite may create or update WAL sidecars. Use OpenSnapshotReadOnly when the
// live filesystem must remain unchanged.
func OpenReadOnly(ctx context.Context, stateDir string) (*Store, error) {
	return openReadOnly(ctx, stateDir, readerLockWait)
}

func openReadOnly(ctx context.Context, stateDir string, lockWait time.Duration) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, err
	}
	if err := readOnlyDirectory(dir); err != nil {
		return nil, err
	}
	if err := privateRegularFile(filepath.Join(dir, controlFilename)); err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := privateRegularFile(filepath.Join(dir, controlFilename+suffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if err := classifyLiveSchemaWithoutSidecars(ctx, dir); err != nil {
		return nil, err
	}
	db, err := openControlFile(filepath.Join(dir, controlFilename), false, lockWait)
	if err != nil {
		return nil, err
	}
	if err := verifyV38Catalog(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Store{db: db, dir: dir, readOnly: true}, nil
}

// OpenReadWrite verifies the store read-only, then opens the writer. The
// verification waits on SQLite locks as long as the writer does: a detached
// worker starts while its launcher may still be checkpointing on close.
func OpenReadWrite(ctx context.Context, stateDir string) (*Store, error) {
	read, err := openReadOnly(ctx, stateDir, writerLockWait)
	if err != nil {
		return nil, err
	}
	dir := read.dir
	if err := read.Close(); err != nil {
		return nil, err
	}
	for _, name := range bootstrapLocks {
		if err := privateRegularFile(filepath.Join(dir, name)); err != nil {
			return nil, err
		}
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, dir: dir}, nil
}

// AppNames includes committed apps and apps with pending or failed operations.
// Fetching one extra name lets diagnose report truncation without an unbounded inventory.
func (s *Store) AppNames(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM apps WHERE retired_at IS NULL AND current_release_id IS NOT NULL UNION SELECT app FROM plans WHERE app<>'' UNION SELECT app FROM operations WHERE app<>'' ORDER BY 1 LIMIT 17`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// RecentOperations reports each operation's latest execution failure. A launch
// observation can be journaled after a short-lived run already settled, so it
// is reported only when no execution outcome exists. A resolution's journal
// starts with the steps it adopted from its source at creation; its own events
// begin with the first launch, state or failure event.
func (s *Store) RecentOperations(ctx context.Context, app string, limit int) ([]ops.OperationRecord, error) {
	if limit < 1 || limit > 10 {
		return nil, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT o.id,COALESCE(o.plan_id,''),o.requester,o.idempotency_key,o.state,o.created_at,o.updated_at,o.kind,o.app,o.secret_ref,COALESCE(o.recovery_of,''),
 COALESCE((SELECT json_object('kind',kind,'payload',json(CAST(payload AS TEXT))) FROM events e WHERE e.operation_id=o.id AND (e.kind='failure' OR (e.kind='step' AND json_extract(CAST(e.payload AS TEXT),'$.outcome') IN ('failed','unknown') AND json_extract(CAST(e.payload AS TEXT),'$.code') IS NOT NULL)) AND (o.kind<>'resolve' OR e.seq>=(SELECT COALESCE(MIN(b.seq),9223372036854775807) FROM events b WHERE b.operation_id=o.id AND b.kind NOT IN ('resolution','step','secret_version'))) ORDER BY (e.kind='failure' AND json_extract(CAST(e.payload AS TEXT),'$.code') IN ('launch_unknown','launch_failed')),seq DESC LIMIT 1),'')
 FROM operations o WHERE o.app=? ORDER BY julianday(o.updated_at) DESC,o.updated_at DESC,o.id DESC LIMIT ?`, app, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []ops.OperationRecord{}
	for rows.Next() {
		var record ops.OperationRecord
		var created, updated string
		var payload []byte
		o := &record.Operation
		if err = rows.Scan(&o.ID, &o.PlanID, &o.Requester, &o.IdempotencyKey, &o.State, &created, &updated, &o.Kind, &o.App, &o.SecretRef, &o.RecoveryOf, &payload); err != nil {
			return nil, err
		}
		// Match the journal reader's timestamp and state validation without exposing payload text.
		o.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, &IntegrityError{}
		}
		o.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
		if err != nil || !ops.ValidOperation(*o) {
			return nil, &IntegrityError{}
		}
		if len(payload) > 0 {
			var event ops.Event
			if json.Unmarshal(payload, &event) != nil || ops.ValidateEvent(event) != nil {
				return nil, &IntegrityError{}
			}
			var p ops.FailurePayload
			if json.Unmarshal(event.Payload, &p) != nil {
				return nil, &IntegrityError{}
			}
			record.FailureCode = p.Code
			record.FailureStage = p.Stage
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

// EmptyStateDirectory checks affirmative initial state without opening SQLite.
// Unknown contents and a damaged existing database are never an empty store.
func EmptyStateDirectory(ctx context.Context, stateDir string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	dir, err := filepath.Abs(stateDir)
	if err != nil {
		return false, err
	}
	_, err = os.Lstat(filepath.Join(dir, "control.db"))
	if err == nil {
		return false, nil
	}
	if !os.IsNotExist(err) {
		return false, err
	}
	if err = readOnlyDirectory(dir); err != nil {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if len(entries) != 0 {
		return false, ErrInvalid
	}
	return true, ctx.Err()
}
