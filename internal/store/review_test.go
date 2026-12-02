//go:build linux

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestCoherentDeploymentReviewDetectsRevisionAndActiveWork(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	in := fixture(t)
	p, err := plan.Build(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SavePlan(ctx, p, in.Desired); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(ctx, s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()

	// Hold BEGIN IMMEDIATE on a separate handle while running coherent review.
	writerDB, err := sql.Open("sqlite", filepath.Join(s.dir, controlFilename))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writerDB.Close() }()
	if _, err := writerDB.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	review, err := ro.BeginDeploymentStateReview(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("BeginDeploymentStateReview failed under BEGIN IMMEDIATE: %v", err)
	}
	if _, err := ro.FinishDeploymentReview(ctx, "hello", review.Cursor, p.Target); err != nil {
		t.Fatalf("FinishDeploymentReview failed under BEGIN IMMEDIATE: %v", err)
	}
	if _, err := writerDB.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	// Advancing store_revision between Tx 1 and Tx 2 causes ErrConflict.
	review, err = ro.BeginDeploymentStateReview(ctx, "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	otherIn := fixture(t)
	otherIn.Desired.Name = "other"
	otherPlan, err := plan.Build(otherIn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SavePlan(ctx, otherPlan, otherIn.Desired); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.FinishDeploymentReview(ctx, "hello", review.Cursor, p.Target); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on revision advance, got %v", err)
	}

	// Active operation in app scope refuses both Begin and Finish.
	op, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, "requester", "rev-key-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.BeginDeploymentCheckpointReview(ctx, DeploymentCheckpointQuery{App: "hello", Step: "release", PlanID: p.Hash}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for active app op, got %v", err)
	}
	// Global reconcile mutation (app=="") also blocks review.
	if err := s.SetOperationState(ctx, op.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}
	globalOp, err := s.CreateReconcileOperation(ctx, "requester")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.BeginDeploymentStateReview(ctx, "hello", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for active global reconcile, got %v", err)
	}
	if err := s.SetOperationState(ctx, globalOp.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.BeginDeploymentStateReview(ctx, "hello", nil); err != nil {
		t.Fatalf("expected quiet scope after failed ops, got %v", err)
	}
}

func TestCoherentReviewAllowsHistoricalRestoreTestRecovery(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	op, _, err := s.CreateRestoreTestOperation(ctx, "requester", "restore-key", ops.RestoreTaskInput{App: "hello", Database: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TransitionOperation(ctx, op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteTask(ctx, op.ID, ops.RecoveryRequired, ops.TaskOutcome{Error: result.RecoveryRequired}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginDeploymentStateReview(ctx, op.App, nil); err != nil {
		t.Fatalf("historical restore drill blocked deployment review: %v", err)
	}
}

func TestCoherentReviewAllowsHistoricalReconcileAndSettledResolverSiblings(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	in := fixture(t)
	p, err := plan.Build(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SavePlan(ctx, p, in.Desired); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(ctx, s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()

	// (a) Active global reconcile blocks; terminal recovery_required global reconcile
	// followed by a clean reconcile does not permanently block reviews.
	interruptedReconcile, err := s.CreateReconcileOperation(ctx, "requester")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.BeginDeploymentStateReview(ctx, "hello", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for active reconcile, got %v", err)
	}
	if err := s.SetOperationState(ctx, interruptedReconcile.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	cleanReconcile, err := s.CreateReconcileOperation(ctx, "requester")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, cleanReconcile.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, cleanReconcile.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	review, err := ro.BeginDeploymentStateReview(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("historical recovery_required reconcile blocked state review: %v", err)
	}
	if _, err := ro.FinishDeploymentReview(ctx, "hello", review.Cursor, p.Target); err != nil {
		t.Fatalf("historical recovery_required reconcile blocked finish review: %v", err)
	}
	cpReview, err := ro.BeginDeploymentCheckpointReview(ctx, DeploymentCheckpointQuery{App: "hello", Step: "release", PlanID: p.Hash})
	if err != nil {
		t.Fatalf("historical recovery_required reconcile blocked checkpoint review: %v", err)
	}
	if _, err := ro.FinishDeploymentReview(ctx, "hello", cpReview.Cursor, p.Target); err != nil {
		t.Fatalf("historical recovery_required reconcile blocked checkpoint finish: %v", err)
	}

	// (b) Truly unresolved source deploy blocks; earlier sibling resolver ending in
	// recovery_required keeps blocking until a sibling resolver from the common source succeeds.
	source, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, "requester", "deploy-root")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, source.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.BeginDeploymentStateReview(ctx, "hello", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for unresolved source deploy, got %v", err)
	}
	resolver1, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: source.ID}, "requester", "resolve-sibling-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, resolver1.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.BeginDeploymentStateReview(ctx, "hello", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict while sibling resolver is unresolved, got %v", err)
	}
	resolver2, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: source.ID}, "requester", "resolve-sibling-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, resolver2.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, resolver2.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	review, err = ro.BeginDeploymentStateReview(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("settled resolver family with superseded sibling blocked state review: %v", err)
	}
	if _, err := ro.FinishDeploymentReview(ctx, "hello", review.Cursor, p.Target); err != nil {
		t.Fatalf("settled resolver family blocked finish review: %v", err)
	}
	cpReview, err = ro.BeginDeploymentCheckpointReview(ctx, DeploymentCheckpointQuery{App: "hello", Step: "release", PlanID: p.Hash})
	if err != nil {
		t.Fatalf("settled resolver family blocked checkpoint review: %v", err)
	}
	if _, err := ro.FinishDeploymentReview(ctx, "hello", cpReview.Cursor, p.Target); err != nil {
		t.Fatalf("settled resolver family blocked checkpoint finish: %v", err)
	}
}

func TestCoherentReviewAllowsMoreThan64SettledRecoveryReceipts(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	in := fixture(t)
	p, err := plan.Build(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SavePlan(ctx, p, in.Desired); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(ctx, s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()

	// Create 33 settled recovery families, each leaving 2 recovery_required rows (66 total > 64).
	for i := range 33 {
		settleDeployRecoveryFamily(t, s, p.Hash, i)
	}
	review, err := ro.BeginDeploymentStateReview(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("66 settled recovery_required receipts blocked state review: %v", err)
	}
	if _, err := ro.FinishDeploymentReview(ctx, "hello", review.Cursor, p.Target); err != nil {
		t.Fatalf("66 settled receipts blocked finish review: %v", err)
	}
	cpReview, err := ro.BeginDeploymentCheckpointReview(ctx, DeploymentCheckpointQuery{App: "hello", Step: "release", PlanID: p.Hash})
	if err != nil {
		t.Fatalf("66 settled recovery_required receipts blocked checkpoint review: %v", err)
	}
	if _, err := ro.FinishDeploymentReview(ctx, "hello", cpReview.Cursor, p.Target); err != nil {
		t.Fatalf("66 settled receipts blocked checkpoint finish: %v", err)
	}

	// One unsettled recovery receipt after the 66 settled ones must still return ErrConflict.
	unsettled, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, "requester", "unsettled-after-66")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, unsettled.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.BeginDeploymentStateReview(ctx, "hello", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for unsettled receipt after 66 settled ones, got %v", err)
	}
	if _, err := ro.BeginDeploymentCheckpointReview(ctx, DeploymentCheckpointQuery{App: "hello", Step: "release", PlanID: p.Hash}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for checkpoint after 66 settled ones, got %v", err)
	}
}

func settleDeployRecoveryFamily(t *testing.T, s *Store, planHash string, idx int) {
	t.Helper()
	ctx := t.Context()
	root, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: planHash}, "requester", fmt.Sprintf("root-%d", idx))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, root.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	sibling, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: planHash, RecoveryOf: root.ID}, "requester", fmt.Sprintf("sib-%d", idx))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, sibling.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	winner, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: planHash, RecoveryOf: root.ID}, "requester", fmt.Sprintf("win-%d", idx))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, winner.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, winner.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
}

func TestOpenReadOnlyRefusesMissingEmptyCorruptPartialAndOldStores(t *testing.T) {
	ctx := t.Context()
	// Missing dir
	if _, err := OpenReadOnly(ctx, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("opened missing dir")
	}
	// Valid empty dir (passive empty-dir check succeeds, but OpenReadOnly refuses)
	emptyDir := stateDir(t)
	if ok, err := EmptyStateDirectory(ctx, emptyDir); err != nil || !ok {
		t.Fatalf("EmptyStateDirectory(%s)=%v,%v", emptyDir, ok, err)
	}
	if _, err := OpenReadOnly(ctx, emptyDir); err == nil {
		t.Fatal("OpenReadOnly succeeded on uninitialized empty dir")
	}
	// Corrupt DB
	corruptDir := stateDir(t)
	if err := os.WriteFile(filepath.Join(corruptDir, controlFilename), []byte("not-sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(ctx, corruptDir); err == nil {
		t.Fatal("OpenReadOnly succeeded on corrupt db")
	}
	// Wrong-version DB (v37)
	oldDir := stateDir(t)
	if err := Initialize(ctx, oldDir); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(oldDir, controlFilename))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 37"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var schemaErr *SchemaError
	if _, err := OpenReadOnly(ctx, oldDir); !errors.As(err, &schemaErr) {
		t.Fatalf("expected SchemaError for v37 db, got %v", err)
	}
	// Partial or malformed current-version (v38) catalog checks across all openers.
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"missing_backup_points_table", "DROP TABLE backup_points"},
		{"missing_target_singleton", "DELETE FROM target"},
		{"trigger_replacing_backup_points", "DROP TABLE backup_points; CREATE TRIGGER backup_points AFTER INSERT ON target BEGIN SELECT 1; END"},
		{"extra_sqlite_prefixed_table", "CREATE TABLE sqliteXunexpected(id INTEGER PRIMARY KEY) STRICT"},
		{"extra_sqlite_prefixed_trigger", "CREATE TRIGGER sqliteXunexpected AFTER INSERT ON target BEGIN SELECT 1; END"},
		{"extra_normal_trigger", "CREATE TRIGGER extra_unexpected AFTER INSERT ON target BEGIN SELECT 1; END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertPartialV38Refused(t, tc.name, tc.sql)
		})
	}
	_ = target.Identity{}
}

func assertPartialV38Refused(t *testing.T, name, stmt string) {
	t.Helper()
	ctx := t.Context()
	partialDir := stateDir(t)
	if err := Initialize(ctx, partialDir); err != nil {
		t.Fatal(err)
	}
	pdb, err := sql.Open("sqlite", filepath.Join(partialDir, controlFilename))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pdb.ExecContext(ctx, stmt); err != nil {
		_ = pdb.Close()
		t.Fatal(err)
	}
	if err := pdb.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(ctx, partialDir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("OpenReadOnly on %s = %v, want ErrInvalid", name, err)
	}
	if _, err := OpenReadWrite(ctx, partialDir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("OpenReadWrite on %s = %v, want ErrInvalid", name, err)
	}
	if err := CheckInitialized(ctx, partialDir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CheckInitialized on %s = %v, want ErrInvalid", name, err)
	}
	if err := inspectImmutableSchema(ctx, partialDir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("inspectImmutableSchema on %s = %v, want ErrInvalid", name, err)
	}
	if err := inspectSnapshotSchema(ctx, partialDir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("inspectSnapshotSchema on %s = %v, want ErrInvalid", name, err)
	}
}
