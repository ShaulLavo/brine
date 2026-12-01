package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

// This reader never follows a preparation's consumer back into its own source.
func (prep sqlitePreparation) validateArchiveConsumer(ctx context.Context, q dataQuerier, c sqliteprep.Consumer) error {
	claim, err := readSQLiteArchiveClaim(ctx, q, prep.intent.Input.PreparationID)
	if err != nil {
		return errors.Join(&IntegrityError{}, err)
	}
	op, in, err := readSQLiteRetireOperation(ctx, q, c.OperationID)
	if err != nil || op.Kind != ops.SQLiteRetire || op.State != ops.Preflight && op.State != ops.RecoveryRequired && op.State != ops.Succeeded || claim.TaskOperationID != op.ID || c.InputSHA256 != op.SecretRef {
		return errors.Join(&IntegrityError{}, err)
	}
	p, err := loadArchivePlan(ctx, q, in.PlanID)
	if err != nil || p.Removal == nil {
		return errors.Join(&IntegrityError{}, err)
	}
	ref, ok := removalPlanRef(p, prep.intent.Scope.DatabaseID)
	expected, err := removalRef(prep)
	if !ok || err != nil || !reflect.DeepEqual(ref, expected) || claim.DatabaseID != ref.DatabaseID || claim.FenceID != ref.Fence.ID || claim.OriginalFenceOwner != ref.Fence.OperationID || claim.PreparedSHA256 != ref.PreparedSHA256 || c.PreparedSHA256 != ref.PreparedSHA256 || c.PolicySHA256 != strings.TrimPrefix(p.PolicyHash, "sha256:") || c.ReviewedPlanSHA256 != strings.TrimPrefix(p.ID, "sha256:") || c.RetentionSHA256 != ref.RetentionSHA256 || c.Bounds == nil || *c.Bounds != p.Removal.Bounds || !c.ClaimedAt.Before(ref.ExpiresAt) || !c.ClaimedAt.Before(p.Removal.ExpiresAt) {
		return &IntegrityError{}
	}
	if !c.Admits(prep.intent, *prep.point, prep.intent.Scope, c.ClaimedAt) || c.ClaimedAt.Before(p.CreatedAt) {
		return &IntegrityError{}
	}
	if err = checkRemovalPreparedHistory(ctx, q, prep); err != nil {
		return err
	}
	attempt, err := readArchiveAttemptByPlan(ctx, q, p.ID)
	if err != nil || attempt.OperationID != claim.ArchiveOperationID {
		return errors.Join(&IntegrityError{}, err)
	}
	stages, err := readArchiveStages(ctx, q, attempt.TaskOperationID)
	if err != nil || len(stages) == 0 || stages[0].Sequence != 1 || stages[0].Stage != archive.Intent {
		return errors.Join(&IntegrityError{}, err)
	}
	created, parseErr := time.Parse(time.RFC3339Nano, stages[0].CreatedAt)
	if parseErr != nil || !created.Equal(c.ClaimedAt) || !archiveAttemptHasFence(attempt, ref.DatabaseID, ref.Fence.ID) {
		return &IntegrityError{}
	}
	return validateSQLiteArchiveConsumerCompletion(ctx, q, p, attempt, prep, claim, op)
}

func archiveAttemptHasFence(attempt archiveAttempt, dbID data.DatabaseID, fenceID data.FenceID) bool {
	for _, f := range attempt.Fences {
		if f.DatabaseID == dbID && f.ID == fenceID {
			return true
		}
	}
	return false
}

func validateSQLiteArchiveConsumerCompletion(ctx context.Context, q dataQuerier, p archive.Plan, attempt archiveAttempt, prep sqlitePreparation, claim sqliteArchiveClaim, op ops.Operation) error {
	completion, err := readArchiveCompletion(ctx, q, attempt.TaskOperationID)
	if err != nil {
		return errors.Join(&IntegrityError{}, err)
	}
	if completion == nil {
		if op.State == ops.Succeeded {
			return &IntegrityError{}
		}
		return checkSQLiteRemovalFence(ctx, q, prep.intent.Fence, data.FenceHeld)
	}
	comp := *completion
	if comp.AttemptOperationID != op.ID {
		return &IntegrityError{}
	}
	fin, input, err := readSQLiteRetireOperation(ctx, q, comp.CompletingOperationID)
	if err != nil || fin.State != ops.Succeeded || input.PlanID != p.ID || fin.ID != op.ID && (fin.Kind != ops.SQLiteRetireResolve || fin.RecoveryOf != op.ID || op.State != ops.RecoveryRequired) {
		return errors.Join(&IntegrityError{}, err)
	}
	var raw []byte
	if err = q.QueryRowContext(ctx, "SELECT outcome FROM operations WHERE id=?", fin.ID).Scan(&raw); err != nil || len(raw) == 0 {
		return errors.Join(&IntegrityError{}, err)
	}
	res, err := ops.DecodeTaskOutcome(fin, raw)
	if err != nil {
		return &IntegrityError{}
	}
	receipt, err := archive.DecodeRemovalReceipt(res.Receipt)
	if err != nil || receipt.AttemptOperationID != op.ID || receipt.OperationID != fin.ID || receipt.PlanID != p.ID || receipt.ArchiveID != p.ArchiveID || receipt.Outcome != comp.Outcome {
		return &IntegrityError{}
	}
	if err = checkSQLiteRemovalTerminalReceipt(ctx, q, p, receipt); err != nil {
		return err
	}
	if comp.Outcome == string(archive.Retired) {
		return checkSQLiteRemovalFence(ctx, q, prep.intent.Fence, data.FenceHeld)
	}
	if comp.Outcome != string(archive.Abandoned) {
		return &IntegrityError{}
	}
	entry, ok := comp.ConsumerCompletions[claim.PreparationID]
	if !ok || entry.OperationID != fin.ID || entry.FenceID != claim.FenceID {
		return &IntegrityError{}
	}
	return checkSQLiteRemovalFence(ctx, q, prep.intent.Fence, data.FenceReleased)
}

func checkSQLiteRemovalFence(ctx context.Context, q dataQuerier, f data.QuiescenceFence, state data.FenceState) error {
	var held int
	if state == data.FenceHeld {
		err := q.QueryRowContext(ctx, "SELECT count(*) FROM databases WHERE id=? AND app_id=? AND fence_id=? AND fence_owner=?", f.DatabaseID, f.IncarnationID, f.ID, f.OperationID).Scan(&held)
		if err != nil || held != 1 {
			return errors.Join(&IntegrityError{}, err)
		}
		return nil
	}
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM databases WHERE id=? AND app_id=? AND fence_id=?", f.DatabaseID, f.IncarnationID, f.ID).Scan(&held)
	if err != nil || held != 0 {
		return errors.Join(&IntegrityError{}, err)
	}
	return nil
}

func (s *Store) SQLiteArchiveFence(ctx context.Context, archiveID data.ArchiveID, database data.DatabaseID) (data.QuiescenceFence, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data.QuiescenceFence{}, err
	}
	defer func() { _ = tx.Rollback() }()
	p, err := loadArchivePlanByArchive(ctx, tx, archiveID)
	if err != nil {
		return data.QuiescenceFence{}, err
	}
	o, exists, err := readArchiveOperation(ctx, tx, p.ID)
	if err != nil || !exists {
		return data.QuiescenceFence{}, errors.Join(ErrConflict, err)
	}
	for _, f := range o.Fences {
		if f.DatabaseID == database {
			return f, tx.Commit()
		}
	}
	return data.QuiescenceFence{}, ErrNotFound
}

func checkSQLiteRemovalCompletion(ctx context.Context, q dataQuerier, p archive.Plan, r archive.RemovalReceipt) error {
	attempt, err := readArchiveAttemptByPlan(ctx, q, p.ID)
	if err != nil || attempt.TaskOperationID != r.AttemptOperationID {
		return errors.Join(&IntegrityError{}, err)
	}
	original, input, err := readSQLiteRetireOperation(ctx, q, attempt.TaskOperationID)
	if err != nil || original.Kind != ops.SQLiteRetire || input.PlanID != p.ID || r.OperationID == attempt.TaskOperationID && original.State != ops.Succeeded || r.OperationID != attempt.TaskOperationID && original.State != ops.RecoveryRequired {
		return errors.Join(&IntegrityError{}, err)
	}
	if err = checkSQLiteRemovalTerminalReceipt(ctx, q, p, r); err != nil {
		return err
	}
	for _, ref := range p.Removal.Points {
		prep, err := readSQLitePreparation(ctx, q, ref.PreparationID)
		if err != nil || !prep.consumed {
			return errors.Join(&IntegrityError{}, err)
		}
	}
	return nil
}

func sqliteRemovalManifestHash(ctx context.Context, q dataQuerier, id data.ArchiveID) (string, error) {
	m, err := readArchiveManifest(ctx, q, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return sqliteHash(raw), nil
}

func sqliteRemovalCompletionHash(r archive.RemovalReceipt, d archive.Disposition) string {
	r.CompletionSHA256 = ""
	raw, err := json.Marshal(struct {
		Receipt     archive.RemovalReceipt `json:"receipt"`
		Disposition archive.Disposition    `json:"disposition"`
	}{r, d})
	if err != nil {
		return ""
	}
	return sqliteHash(raw)
}

// ReadSQLiteRemovalPoint returns joined immutable evidence, never a mutation
// permit. CoverPrepared must retain the registered aggregate independently.
func (s *Store) ReadSQLiteRemovalPoint(ctx context.Context, planID string, database data.DatabaseID) (sqliteprep.PreparedPoint, time.Time, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return sqliteprep.PreparedPoint{}, time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()
	p, err := loadArchivePlan(ctx, tx, planID)
	if err != nil || p.Removal == nil {
		return sqliteprep.PreparedPoint{}, time.Time{}, errors.Join(ErrConflict, err)
	}
	ref, found := removalPlanRef(p, database)
	if !found {
		return sqliteprep.PreparedPoint{}, time.Time{}, ErrNotFound
	}
	prep, err := readSQLitePreparation(ctx, tx, ref.PreparationID)
	if err != nil || prep.point == nil || !prep.consumed || prep.consumer == nil {
		return sqliteprep.PreparedPoint{}, time.Time{}, errors.Join(ErrConflict, err)
	}
	expected, err := removalRef(prep)
	if err != nil || expected != ref {
		return sqliteprep.PreparedPoint{}, time.Time{}, ErrConflict
	}
	return *prep.point, prep.consumer.ClaimedAt, tx.Commit()
}

func checkSQLiteRemovalTerminalReceipt(ctx context.Context, q dataQuerier, p archive.Plan, r archive.RemovalReceipt) error {
	d, exists, err := readArchiveDisposition(ctx, q, p.ArchiveID)
	if err != nil || !exists || string(d.Stage) != r.Outcome || !d.RetainUntil.Equal(r.RetainUntil) {
		return errors.Join(&IntegrityError{}, err)
	}
	manifest, err := sqliteRemovalManifestHash(ctx, q, p.ArchiveID)
	if err != nil || manifest != r.ManifestSHA256 || r.CompletionSHA256 != sqliteRemovalCompletionHash(r, d) {
		return errors.Join(&IntegrityError{}, err)
	}
	if r.Outcome == string(archive.Retired) && r.OperationID != r.AttemptOperationID {
		return checkSQLiteRemovalRecoveryHistory(ctx, q, p, r, d.CommittedAt)
	}
	return nil
}
