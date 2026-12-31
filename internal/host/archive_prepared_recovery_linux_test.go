//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
)

func TestRemovalPreparedStageEightRefusesContinueBeforeRenameAndAbandonsCleanly(t *testing.T) {
	r := newRemovalHostRig(t)
	r.service.Journal = removalInterrupt{Store: r.prep.state, stage: archive.Prepared}
	if _, err := r.service.Prepare(t.Context(), "hello", r.plan.ID); err == nil {
		t.Fatal("lost manifest reply fault missed")
	}
	r.service.Journal = r.prep.state
	inspected, err := r.service.Inspect(t.Context(), r.plan.ArchiveID)
	if err != nil || inspected.CanReconcile || !inspected.Preparation.Manifest || !inspected.Preparation.CanAbandon {
		t.Fatal("expected prepared pre-rename state to refuse continue and allow abandon", inspected, err)
	}
	originalID := r.task.ID
	r.resolve(t, "continue")
	if _, err := r.service.Reconcile(t.Context(), r.plan.ArchiveID); err == nil {
		t.Fatal("lost-effect settlement re-issued runtime retirement / rename from prepared stage")
	}
	if data.VerifyUnarchivedTree(r.plan.Trees[0], r.plan.Candidate.Incarnation, r.plan.ArchiveID) != nil {
		t.Fatal("source tree moved during refused settlement")
	}
	if err := r.prep.state.MarkSQLiteRetireRecovery(t.Context(), r.task, "continue_refused"); err != nil {
		t.Fatal(err)
	}
	r.task = r.newTask(t, ops.SQLiteRetireResolve, originalID, "abandon")
	r.service.Operation = r.task.ID
	d, err := r.service.Abandon(t.Context(), r.plan.ArchiveID)
	if err != nil || d.Stage != archive.Abandoned {
		t.Fatal("abandon settlement failed", d, err)
	}
	receipt := r.receipt(t)
	if receipt.OperationID == receipt.AttemptOperationID || receipt.OperationID != r.task.ID || receipt.Outcome != "abandoned" {
		t.Fatal(receipt)
	}
	original, err := r.prep.state.GetOperation(t.Context(), receipt.AttemptOperationID)
	if err != nil || original.State != ops.RecoveryRequired {
		t.Fatal("overwrote original recovery", original.State, err)
	}
	r.noWriterEffects(t)
}

func TestRemovalPreparedWALChangeAtFirstRenameDoesNotMoveTree(t *testing.T) {
	r := newRemovalHostRig(t)
	if _, err := r.service.Prepare(t.Context(), "hello", r.plan.ID); err != nil {
		t.Fatal(err)
	}
	r.recorder.beforeWithdraw = func() { replaceRemovalWAL(t, r) }
	if _, err := r.service.Retire(t.Context(), r.plan.ArchiveID); err == nil {
		t.Fatal("changed WAL moved")
	}
	if data.VerifyUnarchivedTree(r.plan.Trees[0], r.plan.Candidate.Incarnation, r.plan.ArchiveID) != nil {
		t.Fatal("source renamed after changed WAL")
	}
	if r.prep.heldFences() != 1 {
		t.Fatal("released original fence")
	}
	r.noWriterEffects(t)
}

// A withdrawal that was refused before its reload leaves the runtime intact, so
// the archive can be abandoned and the app stays as it was.
func TestRemovalWithRefusedWithdrawalCanBeAbandoned(t *testing.T) {
	r := newRemovalHostRig(t)
	if _, err := r.service.Prepare(t.Context(), "hello", r.plan.ID); err != nil {
		t.Fatal(err)
	}
	r.recorder.withdrawErr = errors.New("main config changed")
	if _, err := r.service.Retire(t.Context(), r.plan.ArchiveID); err == nil {
		t.Fatal("refused withdrawal retired the app")
	}
	r.resolve(t, "abandon")
	d, err := r.service.Abandon(t.Context(), r.plan.ArchiveID)
	if err != nil || d.Stage != archive.Abandoned || r.receipt(t).Outcome != "abandoned" {
		t.Fatal("abandon after a refused withdrawal", d, err)
	}
	if r.recorder.retired || r.inventory.removed || data.VerifyUnarchivedTree(r.plan.Trees[0], r.plan.Candidate.Incarnation, r.plan.ArchiveID) != nil {
		t.Fatal("abandoned archive changed the app")
	}
	r.noWriterEffects(t)
}

type removalDispositionInterrupt struct {
	*store.Store
	stage archive.DispositionStage
}

func (j removalDispositionInterrupt) AdvanceArchiveDisposition(ctx context.Context, o archive.Operation, old, next archive.Disposition) (archive.Disposition, error) {
	d, err := j.Store.AdvanceArchiveDisposition(ctx, o, old, next)
	if err == nil && next.Stage == j.stage {
		err = archive.ErrRecovery
	}
	return d, err
}

func TestRemovalRecoveryUsesRealArchivedLocationAfterRename(t *testing.T) {
	r := newRemovalHostRig(t)
	if _, err := r.service.Prepare(t.Context(), "hello", r.plan.ID); err != nil {
		t.Fatal(err)
	}
	r.service.Journal = removalDispositionInterrupt{Store: r.prep.state, stage: archive.Renamed}
	if _, err := r.service.Retire(t.Context(), r.plan.ArchiveID); err == nil {
		t.Fatal("rename interruption missed")
	}
	if data.VerifyArchivedTree(r.plan.Trees[0], r.plan.Candidate.Incarnation, r.plan.ArchiveID) != nil {
		t.Fatal("fixture did not rename")
	}
	r.resolve(t, "continue")
	d, err := r.service.Reconcile(t.Context(), r.plan.ArchiveID)
	if err != nil || d.Stage != archive.Retired {
		t.Fatal("archived-source recovery", d, err)
	}
	withdrawals := 0
	for _, call := range r.recorder.calls {
		if call == "withdraw hello" {
			withdrawals++
		}
	}
	if withdrawals != 1 {
		t.Fatal("replayed route withdrawal", withdrawals)
	}
	r.noWriterEffects(t)
}

func TestRemovalRecoveryRefusesDuplicateLayoutBeforeRuntimeEffects(t *testing.T) {
	r := newRemovalHostRig(t)
	if _, err := r.service.Prepare(t.Context(), "hello", r.plan.ID); err != nil {
		t.Fatal(err)
	}
	r.resolve(t, "continue")
	if err := os.MkdirAll(filepath.Join(string(r.plan.Trees[0].Root), r.plan.Trees[0].ArchiveRelative), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.service.Reconcile(t.Context(), r.plan.ArchiveID); err == nil {
		t.Fatal("duplicate tree admitted")
	}
	for _, call := range r.recorder.calls {
		if call == "withdraw hello" {
			t.Fatal("withdrew route for conflicting layout")
		}
	}
	r.noWriterEffects(t)
}
