//go:build linux

package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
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
	_ = target.Identity{}
}
