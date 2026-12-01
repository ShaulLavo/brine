package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
)

func readArchiveDisposition(ctx context.Context, q dataQuerier, id data.ArchiveID) (out archive.Disposition, exists bool, err error) {
	p, err := loadArchivePlanByArchive(ctx, q, id)
	if err != nil {
		return out, false, err
	}
	attempt, err := readArchiveAttemptByArchive(ctx, q, id)
	if errors.Is(err, ErrNotFound) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	rows, err := q.QueryContext(ctx, "SELECT payload FROM events WHERE operation_id=? AND kind=? ORDER BY seq", attempt.TaskOperationID, archiveDispositionEvent)
	if err != nil {
		return out, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return out, false, err
		}
		var next archive.Disposition
		if json.Unmarshal(raw, &next) != nil || next.ArchiveID != id || !archive.DispositionNext(out, next, len(p.Trees)) {
			return out, false, &IntegrityError{}
		}
		out = next
		exists = true
	}
	return out, exists, rows.Err()
}

func loadArchivePlanByArchive(ctx context.Context, q dataQuerier, id data.ArchiveID) (archive.Plan, error) {
	if !data.ValidID(string(id)) {
		return archive.Plan{}, ErrInvalid
	}
	var planID, hash string
	var raw []byte
	if err := q.QueryRowContext(ctx, "SELECT id,canonical,content_hash FROM plans WHERE kind=? AND archive_id=?", archivePlanKind, id).Scan(&planID, &raw, &hash); err != nil {
		return archive.Plan{}, err
	}
	var p archive.Plan
	if len(raw) > archive.MaxManifestBytes || digest(raw) != hash || json.Unmarshal(raw, &p) != nil || !p.Valid() || p.ID != planID || p.ArchiveID != id {
		return archive.Plan{}, &IntegrityError{}
	}
	encoded, err := json.Marshal(p)
	if err != nil || !bytes.Equal(raw, encoded) {
		return archive.Plan{}, &IntegrityError{}
	}
	return p, nil
}

// LoadArchivePlanByArchive resolves the immutable identity even before a manifest exists.
func (s *Store) LoadArchivePlanByArchive(ctx context.Context, id data.ArchiveID) (archive.Plan, error) {
	return loadArchivePlanByArchive(ctx, s.db, id)
}

func (s *Store) ReadArchiveDisposition(ctx context.Context, id data.ArchiveID) (archive.Disposition, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return archive.Disposition{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	d, exists, err := readArchiveDisposition(ctx, tx, id)
	if err != nil {
		return d, exists, err
	}
	return d, exists, tx.Commit()
}

func validateDispositionOperation(ctx context.Context, tx *sql.Tx, o archive.Operation, old, next archive.Disposition) (archive.Plan, error) {
	p, err := loadArchivePlan(ctx, tx, o.PlanID)
	if err != nil {
		return p, err
	}
	current, exists, err := readArchiveOperation(ctx, tx, o.PlanID)
	if err != nil || !exists || !reflect.DeepEqual(current, o) || p.ArchiveID != next.ArchiveID {
		return p, ErrConflict
	}
	state, _, err := readArchiveDisposition(ctx, tx, p.ArchiveID)
	if err != nil || !reflect.DeepEqual(state, old) || !archive.DispositionNext(old, next, len(p.Trees)) {
		return p, ErrConflict
	}
	if next.Stage != archive.AbandonIntent && next.Stage != archive.Abandoned {
		if current.Stage != archive.Prepared {
			return p, ErrConflict
		}
		m, err := readArchiveManifest(ctx, tx, p.ArchiveID)
		if err != nil || m.OperationID != o.ID {
			return p, ErrConflict
		}
	}
	// Active identity must still be this incarnation, even while its source paths
	// have moved. Never let a delayed receipt retire a recreated app.
	var active, release string
	if err = tx.QueryRowContext(ctx, "SELECT id,COALESCE(current_release_id,'') FROM apps WHERE name=? AND retired_at IS NULL", p.Candidate.App).Scan(&active, &release); err != nil || active != string(p.Candidate.Incarnation) || release != p.Candidate.ReleaseID {
		return p, ErrConflict
	}
	if next.Stage != archive.AbandonIntent && next.Stage != archive.Abandoned {
		if err := guardArchiveUDP(ctx, tx, p.Candidate.App); err != nil {
			return p, err
		}
	}
	return p, nil
}

func appendDispositionTx(ctx context.Context, tx *sql.Tx, next archive.Disposition) error {
	raw, err := json.Marshal(next)
	if err != nil || len(raw) > MaxEventBytes {
		return ErrInvalid
	}
	attempt, err := readArchiveAttemptByArchive(ctx, tx, next.ArchiveID)
	if err != nil {
		return err
	}
	return appendArchiveJournalEvent(ctx, tx, attempt.TaskOperationID, archiveDispositionEvent, raw, timestamp())
}

func (s *Store) AdvanceArchiveDisposition(ctx context.Context, o archive.Operation, old, next archive.Disposition) (archive.Disposition, error) {
	if next.Stage == archive.Retired || next.Stage == archive.Abandoned {
		return old, ErrInvalid
	}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := validateDispositionOperation(ctx, tx, o, old, next); err != nil {
			return err
		}
		return appendDispositionTx(ctx, tx, next)
	})
	if err != nil {
		return old, err
	}
	return next, nil
}

func (s *Store) FinishArchiveDisposition(ctx context.Context, o archive.Operation, old, next archive.Disposition) (archive.Disposition, error) {
	if next.Stage != archive.Retired && next.Stage != archive.Abandoned || next.CommittedAt.After(time.Now().UTC()) || time.Since(next.CommittedAt) > archive.MaxEvidenceAge {
		return old, ErrInvalid
	}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		p, err := validateDispositionOperation(ctx, tx, o, old, next)
		if p.Removal != nil {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		candidate, err := readArchiveCandidateOwned(ctx, tx, p.Candidate.App, o.ID)
		if err != nil {
			return err
		}
		if !archiveCandidatesMatch(candidate, p.Candidate) {
			return ErrConflict
		}
		if next.Stage == archive.Abandoned {
			if err = releaseArchiveFencesTx(ctx, tx, o.Fences); err != nil {
				return err
			}
		} else {
			if err = retireArchiveIdentityTx(ctx, tx, p, o.ID, next); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE operations SET state=?,updated_at=? WHERE id=? AND state=?", ops.Succeeded, timestamp(), o.ID, ops.Preflight); err != nil {
			return err
		}
		return appendDispositionTx(ctx, tx, next)
	})
	if err != nil {
		return old, err
	}
	return next, nil
}

// ArchiveOwnedCandidate admits only held fences belonging to this exact archive
// operation. It is inspection evidence, never a writer or replica startup permit.
func (s *Store) ArchiveOwnedCandidate(ctx context.Context, app, operation string) (archive.Candidate, error) {
	if !data.ValidID(operation) {
		return archive.Candidate{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return archive.Candidate{}, err
	}
	defer func() { _ = tx.Rollback() }()
	c, err := readArchiveCandidateOwned(ctx, tx, app, operation)
	if err != nil {
		return c, err
	}
	return c, tx.Commit()
}

func retireArchiveIdentityTx(ctx context.Context, tx *sql.Tx, p archive.Plan, retiringOpID string, next archive.Disposition) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE apps
		SET writer_start_operation_id=NULL,
			retired_at=?,
			retiring_operation_id=?,
			archive_id=?,
			archive_expires_at=?,
			archive_receipt=?
		WHERE id=? AND name=? AND retired_at IS NULL AND COALESCE(current_release_id,'')=?`,
		next.CommittedAt.UTC().Format(time.RFC3339Nano),
		retiringOpID,
		p.ArchiveID,
		next.RetainUntil.UTC().Format(time.RFC3339Nano),
		raw,
		p.Candidate.Incarnation,
		p.Candidate.App,
		p.Candidate.ReleaseID,
	)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return ErrConflict
	}
	_, err = tx.ExecContext(ctx, "UPDATE target SET generation=generation+1 WHERE singleton=1")
	return err
}

func releaseArchiveFencesTx(ctx context.Context, tx *sql.Tx, fences []data.QuiescenceFence) error {
	for _, f := range fences {
		result, err := tx.ExecContext(ctx, "UPDATE databases SET fence_id=NULL,fence_owner=NULL WHERE id=? AND fence_id=? AND fence_owner=?", f.DatabaseID, f.ID, f.OperationID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return ErrConflict
		}
	}
	return nil
}
