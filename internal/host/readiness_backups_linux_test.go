//go:build linux

package host

import (
	"reflect"
	"testing"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestReadinessBackupsSQLiteCurrentReleaseCoverage(t *testing.T) {
	r := newSQLitePrepRig(t, []string{"v1"}, "v1")
	release, err := r.state.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	planned, _, err := r.state.LoadPlan(t.Context(), release.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	before := diagnosticFiles(t, r.root)
	snapshot, state := readinessCoverageSnapshot(t, r.root, planned.Target)
	if err := readinessDatabaseCoverage(t.Context(), snapshot, state); err != nil {
		t.Fatal("exact SQLite current-release binding lost coverage", err)
	}
	if err := snapshot.Close(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, diagnosticFiles(t, r.root)) {
		t.Fatal("SQLite coverage changed live files")
	}
}

func readinessCoverageSnapshot(t *testing.T, dir string, identity target.Identity) (*store.Store, plan.BrineState) {
	t.Helper()
	snapshot, err := store.OpenSnapshotReadOnly(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = snapshot.Close() })
	state, err := readinessState(t.Context(), snapshot, identity)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot, state
}
