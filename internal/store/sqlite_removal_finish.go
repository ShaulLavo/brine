package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/ops"
)

func (s *Store) FinishRemoval(ctx context.Context, task string, o archive.Operation, old, next archive.Disposition, hold archive.SourceHold) (archive.Disposition, archive.RemovalReceipt, error) {
	var receipt archive.RemovalReceipt
	if next.Stage != archive.Retired && next.Stage != archive.Abandoned {
		return old, receipt, ErrInvalid
	}
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return old, receipt, err
	}
	defer func() { _ = tx.Rollback() }()
	p, err := loadArchivePlan(ctx, tx, o.PlanID)
	if err != nil || p.Removal == nil {
		return old, receipt, errors.Join(ErrConflict, err)
	}
	guard, err := removalGuardOf(hold, s, p)
	if err != nil {
		return old, receipt, err
	}
	now := s.removalNow()
	next.CommittedAt = now
	next.RetainUntil = time.Time{}
	if next.Stage == archive.Retired {
		next.RetainUntil = now.Add(30 * 24 * time.Hour)
	}
	if _, err = validateDispositionOperation(ctx, tx, o, old, next); err != nil {
		return old, receipt, err
	}
	executing, attempt, err := admitRemovalCompletion(ctx, tx, p, o, task, next.Stage)
	if err != nil {
		return old, receipt, err
	}
	if err = checkRemovalTerminalSources(ctx, tx, p, o, guard, next, executing); err != nil {
		return old, receipt, err
	}
	manifest, err := sqliteRemovalManifestHash(ctx, tx, p.ArchiveID)
	if err != nil {
		return old, receipt, err
	}
	receipt = archive.RemovalReceipt{Format: "brine-sqlite-archive-receipt-v1", OperationID: executing.ID, AttemptOperationID: attempt.ID, PlanID: p.ID, ArchiveID: p.ArchiveID, ManifestSHA256: manifest, Outcome: string(next.Stage), RetainUntil: next.RetainUntil}
	receipt.CompletionSHA256 = sqliteRemovalCompletionHash(receipt, next)
	if !receipt.Valid() {
		return old, receipt, ErrInvalid
	}
	attemptRow, err := readArchiveAttemptByArchive(ctx, tx, p.ArchiveID)
	if err != nil {
		return old, receipt, errors.Join(ErrConflict, err)
	}
	existingComp, err := readArchiveCompletion(ctx, tx, attemptRow.TaskOperationID)
	if err != nil || existingComp != nil {
		return old, receipt, errors.Join(ErrConflict, err)
	}
	comp := archiveCompletionRecord{AttemptOperationID: attempt.ID, CompletingOperationID: executing.ID, Outcome: receipt.Outcome}
	if next.Stage == archive.Retired {
		err = retireArchiveIdentityTx(ctx, tx, p, executing.ID, next)
	} else {
		err = releaseRemovalFences(ctx, tx, p, o, &comp, executing.ID)
	}
	if err != nil {
		return old, receipt, err
	}
	if err = appendDispositionTx(ctx, tx, next); err != nil {
		return old, receipt, err
	}
	compRaw, err := json.Marshal(comp)
	if err != nil {
		return old, receipt, err
	}
	if err = appendArchiveJournalEvent(ctx, tx, attemptRow.TaskOperationID, archiveCompletionEvent, compRaw, now.Format(time.RFC3339Nano)); err != nil {
		return old, receipt, err
	}
	raw, err := archive.EncodeRemovalReceipt(receipt)
	if err != nil {
		return old, receipt, err
	}
	if err = completeTaskTx(ctx, tx, executing.ID, ops.Succeeded, ops.TaskOutcome{Receipt: raw}); err != nil {
		return old, receipt, err
	}
	if next.Stage == archive.Abandoned {
		if err = recheckRemovalOriginals(ctx, tx, p, guard); err != nil {
			return old, receipt, err
		}
	}
	return next, receipt, guard.commitWrite(ctx, tx)
}

func admitRemovalCompletion(ctx context.Context, tx *sql.Tx, p archive.Plan, o archive.Operation, id string, stage archive.DispositionStage) (ops.Operation, ops.Operation, error) {
	executing, in, err := readSQLiteRetireOperation(ctx, tx, id)
	if err != nil || executing.State != ops.Preflight || in.PlanID != p.ID {
		return executing, ops.Operation{}, errors.Join(ErrConflict, err)
	}
	attemptRow, err := readArchiveAttemptByOperation(ctx, tx, o.ID)
	if err != nil || attemptRow.TaskOperationID == "" {
		return executing, ops.Operation{}, errors.Join(ErrConflict, err)
	}
	attempt, _, err := readSQLiteRetireOperation(ctx, tx, attemptRow.TaskOperationID)
	if err != nil || attempt.Kind != ops.SQLiteRetire {
		return executing, attempt, errors.Join(ErrConflict, err)
	}
	if executing.Kind == ops.SQLiteRetire {
		if executing.ID != attempt.ID || attempt.State != ops.Preflight {
			return executing, attempt, ErrConflict
		}
		return executing, attempt, nil
	}
	decision := "continue"
	if stage == archive.Abandoned {
		decision = "abandon"
	}
	if executing.Kind != ops.SQLiteRetireResolve || executing.RecoveryOf != attempt.ID || attempt.State != ops.RecoveryRequired || in.OriginalOperationID != attempt.ID || in.Disposition != decision {
		return executing, attempt, ErrConflict
	}
	return executing, attempt, nil
}

func checkRemovalTerminalSources(ctx context.Context, tx *sql.Tx, p archive.Plan, o archive.Operation, g *SQLiteRemovalGuard, next archive.Disposition, task ops.Operation) error {
	candidate, err := readArchiveCandidateOwned(ctx, tx, p.Candidate.App, o.ID)
	if err != nil || !removalCandidateMatches(candidate, p.Candidate) {
		return errors.Join(ErrConflict, err)
	}
	if next.Stage == archive.Abandoned {
		return recheckRemovalOriginals(ctx, tx, p, g)
	}
	if task.Kind == ops.SQLiteRetireResolve {
		return checkSQLiteRemovalRecoveryAtFinish(ctx, tx, p, task, o, g, next.CommittedAt)
	}
	authority := g.authority.Load()
	if authority == nil || authority.target != p.TargetHash || authority.policy.Hash() != p.PolicyHash {
		return ErrConflict
	}
	bounds, ok := authority.policy.SQLiteRemovalBounds()
	if !ok || bounds != p.Removal.Bounds {
		return ErrConflict
	}
	for _, ref := range p.Removal.Points {
		prep, err := readSQLitePreparation(ctx, tx, ref.PreparationID)
		if err != nil || !prep.consumed || prep.point == nil {
			return errors.Join(ErrConflict, err)
		}
		if err = checkRemovalRetention(ctx, tx, prep, next); err != nil {
			return err
		}
	}
	return nil
}

func checkRemovalRetention(ctx context.Context, tx *sql.Tx, prep sqlitePreparation, next archive.Disposition) error {
	current, err := readSQLiteCurrent(ctx, tx, prep.intent.Input, next.CommittedAt)
	if err != nil || current.authorization != nil || current.scope.PolicySHA256 != prep.intent.Scope.PolicySHA256 || !next.CommittedAt.Before(current.scope.Retention.FreshUntil) || current.scope.Retention.RetainUntil.Before(next.RetainUntil) {
		return errors.Join(ErrConflict, err)
	}
	if prep.consumer == nil {
		return ErrConflict
	}
	consumer := *prep.consumer
	if next.CommittedAt.Before(consumer.ClaimedAt) || next.CommittedAt.Sub(consumer.ClaimedAt) > archive.MaxEvidenceAge || next.CommittedAt.After(consumer.RecoverUntil) {
		return ErrConflict
	}
	return nil
}

func recheckRemovalOriginals(ctx context.Context, q dataQuerier, p archive.Plan, g *SQLiteRemovalGuard) error {
	if err := g.Recheck(ctx); err != nil {
		return err
	}
	for _, ref := range p.Removal.Points {
		prep, err := readSQLitePreparationCore(ctx, q, ref.PreparationID)
		if err != nil || prep.point == nil {
			return errors.Join(ErrConflict, err)
		}
		if err = g.recheckPrepared(ctx, ref.DatabaseID, prep.point.Stopped); err != nil {
			return err
		}
	}
	return nil
}

func releaseRemovalFences(ctx context.Context, tx *sql.Tx, p archive.Plan, o archive.Operation, comp *archiveCompletionRecord, completing string) error {
	for _, f := range o.Fences {
		if ref, found := removalPlanRef(p, f.DatabaseID); found {
			if comp.ConsumerCompletions == nil {
				comp.ConsumerCompletions = map[string]sqliteConsumerCompletionEntry{}
			}
			if _, exists := comp.ConsumerCompletions[ref.PreparationID]; exists {
				return ErrConflict
			}
			comp.ConsumerCompletions[ref.PreparationID] = sqliteConsumerCompletionEntry{OperationID: completing, FenceID: f.ID}
		}
		updated, err := tx.ExecContext(ctx, "UPDATE databases SET fence_id=NULL,fence_owner=NULL WHERE id=? AND app_id=? AND fence_id=? AND fence_owner=?", f.DatabaseID, f.IncarnationID, f.ID, f.OperationID)
		if err != nil {
			return err
		}
		count, err := updated.RowsAffected()
		if err != nil || count != 1 {
			return errors.Join(ErrConflict, err)
		}
	}
	return nil
}

func checkSQLiteRemovalCoverage(ctx context.Context, tx *sql.Tx, o archive.Operation, p archive.Plan, c archive.SQLiteCoverage, raw []byte) error {
	ref, found := removalPlanRef(p, c.DatabaseID)
	if !found || c.Prepared == nil || c.Prepared.Ref != ref || c.Point == nil || c.Receipt == nil {
		return ErrConflict
	}
	prep, err := readSQLitePreparation(ctx, tx, ref.PreparationID)
	if err != nil || prep.point == nil || !prep.consumed || prep.consumer == nil {
		return errors.Join(ErrConflict, err)
	}
	if !sqliteSameJSON(prep.point.Source.Point, *c.Point) || !sqliteSameJSON(prep.point.Verification, *c.Receipt) {
		return ErrConflict
	}
	var stored []byte
	if err = tx.QueryRowContext(ctx, "SELECT source FROM backup_points WHERE id=? AND binding_id=? AND epoch_id=? AND origin_id IS NULL", ref.SourcePointID, c.Point.BindingID, c.Point.EpochID).Scan(&stored); err != nil || !bytes.Equal(raw, stored) {
		return errors.Join(ErrConflict, err)
	}
	consumer := *prep.consumer
	if !consumer.ClaimedAt.Equal(c.Prepared.ClaimedAt) || sqliteNow().After(consumer.RecoverUntil) {
		return ErrConflict
	}
	return checkSQLiteArchiveFenceOwner(ctx, tx, o.ID, ref.Fence)
}
