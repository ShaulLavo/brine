package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
)

func readArchiveDisposition(ctx context.Context, q dataQuerier, id data.ArchiveID) (out archive.Disposition, exists bool, err error) {
	p, err := loadArchivePlanByArchive(ctx, q, id)
	if err != nil {
		return out, false, err
	}
	rows, err := q.QueryContext(ctx, "SELECT sequence,canonical FROM data_archive_dispositions WHERE archive_id=? ORDER BY sequence", id)
	if err != nil {
		return out, false, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var n uint64
		var raw []byte
		var next archive.Disposition
		if err = rows.Scan(&n, &raw); err != nil {
			return out, false, err
		}
		if len(raw) > 4096 || json.Unmarshal(raw, &next) != nil || n != next.Sequence || next.ArchiveID != id || !archive.DispositionNext(out, next, len(p.Trees)) {
			return out, false, &IntegrityError{}
		}
		out = next
		exists = true
	}
	return out, exists, rows.Err()
}
func loadArchivePlanByArchive(ctx context.Context, q dataQuerier, id data.ArchiveID) (archive.Plan, error) {
	var planID string
	if !data.ValidID(string(id)) {
		return archive.Plan{}, ErrInvalid
	}
	if err := q.QueryRowContext(ctx, "SELECT id FROM data_archive_plans WHERE archive_id=?", id).Scan(&planID); err != nil {
		return archive.Plan{}, err
	}
	return loadArchivePlan(ctx, q, planID)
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
		var manifested string
		if current.Stage != archive.Prepared {
			return p, ErrConflict
		}
		if err = tx.QueryRowContext(ctx, "SELECT operation_id FROM data_archive_manifests WHERE archive_id=?", p.ArchiveID).Scan(&manifested); err != nil || manifested != o.ID {
			return p, ErrConflict
		}
	}
	// Active identity must still be this incarnation, even while its source paths
	// have moved. Never let a delayed receipt retire a recreated app.
	var active string
	if err = tx.QueryRowContext(ctx, "SELECT incarnation_id FROM data_active_incarnations WHERE app=?", p.Candidate.App).Scan(&active); err != nil || active != string(p.Candidate.Incarnation) {
		return p, ErrConflict
	}
	var release string
	err = tx.QueryRowContext(ctx, "SELECT current_id FROM release_heads WHERE app=?", p.Candidate.App).Scan(&release)
	if p.Candidate.ReleaseID == "" {
		if !errors.Is(err, sql.ErrNoRows) {
			return p, ErrConflict
		}
	} else if err != nil || release != p.Candidate.ReleaseID {
		return p, ErrConflict
	}
	if next.Stage != archive.AbandonIntent && next.Stage != archive.Abandoned {
		if err := guardArchiveUDP(ctx, tx, p.Candidate.App); err != nil {
			return p, err
		}
	}
	return p, nil
}
func insertDisposition(ctx context.Context, tx *sql.Tx, next archive.Disposition) error {
	raw, err := json.Marshal(next)
	if err != nil || len(raw) > 4096 {
		return ErrInvalid
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO data_archive_dispositions VALUES(?,?,?)", next.ArchiveID, next.Sequence, raw)
	return err
}
func (s *Store) AdvanceArchiveDisposition(ctx context.Context, o archive.Operation, old, next archive.Disposition) (archive.Disposition, error) {
	if next.Stage == archive.Retired || next.Stage == archive.Abandoned {
		return old, ErrInvalid
	}
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return old, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = validateDispositionOperation(ctx, tx, o, old, next); err != nil {
		return old, err
	}
	if err = insertDisposition(ctx, tx, next); err != nil {
		return old, err
	}
	return next, tx.Commit()
}
func (s *Store) FinishArchiveDisposition(ctx context.Context, o archive.Operation, old, next archive.Disposition) (archive.Disposition, error) {
	if next.Stage != archive.Retired && next.Stage != archive.Abandoned || next.CommittedAt.After(time.Now().UTC()) || time.Since(next.CommittedAt) > archive.MaxEvidenceAge {
		return old, ErrInvalid
	}
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return old, err
	}
	defer func() { _ = tx.Rollback() }()
	p, err := validateDispositionOperation(ctx, tx, o, old, next)
	if p.Removal != nil {
		return old, ErrConflict
	}
	if err != nil {
		return old, err
	}
	candidate, err := readArchiveCandidateOwned(ctx, tx, p.Candidate.App, o.ID)
	if err != nil {
		return old, err
	}
	if !archiveCandidatesMatch(candidate, p.Candidate) {
		return old, ErrConflict
	}

	if next.Stage == archive.Abandoned {
		if err = releaseArchiveFencesTx(ctx, tx, o.Fences); err != nil {
			return old, err
		}
	} else {
		if err = retireArchiveIdentityTx(ctx, tx, p, next); err != nil {
			return old, err
		}
	}
	if err = insertDisposition(ctx, tx, next); err != nil {
		return old, err
	}
	return next, tx.Commit()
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

func retireArchiveIdentityTx(ctx context.Context, tx *sql.Tx, p archive.Plan, next archive.Disposition) error {
	result, err := tx.ExecContext(ctx, "DELETE FROM data_active_incarnations WHERE app=? AND incarnation_id=?", p.Candidate.App, p.Candidate.Incarnation)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return ErrConflict
	}
	if p.Candidate.ReleaseID != "" {
		result, err = tx.ExecContext(ctx, "DELETE FROM release_heads WHERE app=? AND current_id=?", p.Candidate.App, p.Candidate.ReleaseID)
		if err != nil {
			return err
		}
		n, err = result.RowsAffected()
		if err != nil || n != 1 {
			return ErrConflict
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_archive_retirements VALUES(?,?,?,?,?)", p.ArchiveID, p.Candidate.Incarnation, p.Candidate.App, p.Candidate.ReleaseID, raw); err != nil {
		return err
	}
	return nil
}

func releaseArchiveFencesTx(ctx context.Context, tx *sql.Tx, fences []data.QuiescenceFence) error {
	for _, f := range fences {
		result, err := tx.ExecContext(ctx, "UPDATE data_fences SET state='released' WHERE id=? AND state='held' AND operation_id=?", f.ID, f.OperationID)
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
