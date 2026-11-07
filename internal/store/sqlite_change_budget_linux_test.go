//go:build linux

package store

import (
	"testing"

	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func TestSQLiteChangeBudgetAdmissionAndReviewBinding(t *testing.T) {
	r := newChangeFixture(t)
	original := cloneSQLiteChangeObservation(r.physical.observation)
	mutations := []func(*SQLiteChangeObservation){
		func(o *SQLiteChangeObservation) { o.Budget = nil },
		func(o *SQLiteChangeObservation) { o.Budget.FreeInodes = 12 },
		func(o *SQLiteChangeObservation) { o.Budget.FreeBytes = 1 },
		func(o *SQLiteChangeObservation) { o.Budget.AvailableMemoryBytes = r.manifest.Budget.MemoryBytes - 1 },
		func(o *SQLiteChangeObservation) { o.Budget.Budget.WritableFileBytes++ },
		func(o *SQLiteChangeObservation) { o.Budget.MountID++ },
	}
	for _, mutate := range mutations {
		testSQLiteChangeBudgetRefusal(t, r, original, mutate)
	}
	r.physical.observation = original
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal("exact reviewed budget", err)
	}
	if _, err := r.journal.Intent(t.Context(), sqliteswap.StageIntent); err != nil {
		t.Fatal(err)
	}
	r.physical.observation.Budget.Budget.ConstructionBytes++
	if err := admitSQLiteChangeBudget(r.manifest, r.physical.observation, sqliteswap.PreserveIntent); err == nil {
		t.Fatal("preserve changed the budget")
	}
}
func testSQLiteChangeBudgetRefusal(t *testing.T, r *changeFixture, original SQLiteChangeObservation, mutate func(*SQLiteChangeObservation)) {
	t.Helper()
	o := cloneSQLiteChangeObservation(original)
	mutate(&o)
	r.physical.observation = o
	if _, err := r.journal.Claim(t.Context()); err == nil {
		t.Fatal("unreviewed or insufficient resources admitted")
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_attempts") != 0 {
		t.Fatal("budget refusal claimed")
	}
}
