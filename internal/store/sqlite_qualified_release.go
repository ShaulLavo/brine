package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
)

// Only resolver releases carrying their own fresh qualification need this new
// guard. Ordinary and unrelated release handling keeps its existing contract.
func sqliteQualifiedResolverCommit(ctx context.Context, q dataQuerier, release Release, p plan.Plan, d policy.Desired, existing bool) error {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM data_sqlite_root_qualifications WHERE operation_id=? AND source_operation_id IS NOT NULL`, release.ID).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	op, err := sqliteRootOperation(ctx, q, release.ID)
	if err != nil {
		return err
	}
	if op.Kind != ops.Resolve || op.PlanID != p.Hash || op.App != p.App || p.Lifecycle == plan.PrepareData || !sqliteRootProducingPlan(p) {
		return ErrConflict
	}
	if count != len(p.DataMounts) {
		return ErrConflict
	}
	first, err := readSQLiteRootQualification(ctx, q, op.ID, p.DataMounts[0].Database.DatabaseID)
	if err != nil {
		return err
	}
	source := first.SourceOperationID

	for _, mount := range p.DataMounts {
		record, err := readSQLiteRootQualification(ctx, q, op.ID, mount.Database.DatabaseID)
		if err != nil || record.SourceOperationID != source || record.Origin != "release_baseline" {
			return errors.Join(ErrConflict, err)
		}
	}

	execution := data.PersistentExecution{ExecutingOperationID: op.ID, SourceOperationID: source}
	basis, err := persistentPreparationBasis(ctx, q, execution, p, d, !existing)
	if err != nil || basis.producer != op.ID {
		return errors.Join(ErrConflict, err)
	}
	if !existing && op.State != ops.Committing {
		return ErrConflict
	}
	chain, err := persistentExecutionChain(ctx, q, execution, false)
	if err != nil {
		return err
	}
	var parent []ops.Event
	for _, ancestor := range slices.Backward(chain) {
		parent, err = persistentOwnedEvents(ctx, q, ancestor, parent)
		if err != nil {
			return err
		}
	}
	// The probe is owned by this resolver, so all later forward events are its
	// own, never an adopted ancestor's commit or rollback intent.
	return sqliteQualifiedCommitIntent(parent, basis.IntentSequence(), existing)
}

func sqliteQualifiedCommitIntent(events []ops.Event, prepare uint64, existing bool) error {
	intents := 0
	prepared := false
	var last ops.StepPayload
	for _, event := range events {
		if event.Kind != "step" || event.Sequence <= prepare {
			continue
		}
		var step ops.StepPayload
		if json.Unmarshal(event.Payload, &step) != nil || managedRollbackStep(step.Step) {
			return ErrConflict
		}
		if step.Step == "prepare_data" {
			prepared = step.Outcome == "completed"
		}
		if step.Step != "commit" {
			continue
		}
		if !prepared {
			return ErrConflict
		}
		if existing && step.Outcome == "intent" {
			return nil
		}
		if step.Outcome == "intent" {
			intents++
		}
		last = step
	}
	if intents != 1 || last.Outcome != "intent" {
		return ErrConflict
	}
	return nil
}

func sqliteReleasedQualification(ctx context.Context, q dataQuerier, r Release, qualification data.SQLiteRootQualification) error {
	if qualification.SourceOperationID == "" {
		return nil
	}
	p, d, err := loadPlan(ctx, q, r.PlanID)
	if err != nil {
		return err
	}
	return sqliteQualifiedResolverCommit(ctx, q, r, p, d, true)
}
