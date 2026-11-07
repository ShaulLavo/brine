//go:build linux

package store

import (
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"testing"
)

func TestSQLiteChangeFinalCapacityHealthyDrift(t *testing.T) {
	for _, counter := range []string{"bytes", "inodes", "memory"} {
		t.Run(counter, func(t *testing.T) { testChangeFinalCapacity(t, counter, true) })
	}
}
func TestSQLiteChangeFinalCapacityRefusals(t *testing.T) {
	for _, counter := range []string{"bytes", "inodes", "memory", "budget", "device", "mount", "nil"} {
		t.Run(counter, func(t *testing.T) { testChangeFinalCapacity(t, counter, false) })
	}
}
func testChangeFinalCapacity(t *testing.T, counter string, healthy bool) {
	r := newChangeFixture(t)
	calls := 0
	r.physical.onCheck = func() {
		calls++
		if calls == 2 {
			changeFinalCapacity(r, counter, healthy)
		}
	}
	_, err := r.journal.Claim(t.Context())
	if healthy && err != nil {
		t.Fatal("healthy refreshed capacity drift refused", err)
	}
	if !healthy && err == nil {
		t.Fatal("insufficient or foreign final sample claimed")
	}
	wanted := 0
	if healthy {
		wanted = 1
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_attempts") != wanted || r.fx.count("SELECT count(*) FROM data_sqlite_change_events") != wanted {
		t.Fatal("wrong atomic capacity settlement")
	}
	if healthy {
		assertFinalCapacityEvidence(t, r)
	}
}
func changeFinalCapacity(r *changeFixture, counter string, healthy bool) {
	b := r.physical.observation.Budget
	if healthy {
		switch counter {
		case "bytes":
			b.FreeBytes++
		case "inodes":
			b.FreeInodes++
		case "memory":
			b.AvailableMemoryBytes++
		}
		return
	}
	switch counter {
	case "bytes":
		b.FreeBytes = 1
	case "inodes":
		b.FreeInodes = 12
	case "memory":
		b.AvailableMemoryBytes = r.manifest.Budget.MemoryBytes - 1
	case "budget":
		b.Budget.ConstructionBytes++
	case "device":
		b.Device++
	case "mount":
		b.MountID++
	case "nil":
		r.physical.observation.Budget = nil
	}
}
func assertFinalCapacityEvidence(t *testing.T, r *changeFixture) {
	t.Helper()
	state, err := r.fx.s.ReadSQLiteChangeAttempt(t.Context(), r.op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.CapacityChecks) != 1 || state.CapacityChecks[0].Observation != *r.physical.observation.Budget {
		t.Fatal("final refreshed sample not retained", state.CapacityChecks)
	}
}
func TestSQLiteChangeFinalPreserveFloorRefuses(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.stageCandidate()
	before := r.fx.count("SELECT count(*) FROM data_sqlite_change_events")
	calls := 0
	r.physical.onCheck = func() {
		calls++
		if calls == 2 {
			r.physical.observation.Budget.FreeBytes = r.manifest.Budget.FreeFloorBytes - 1
		}
	}
	if _, err := r.journal.Intent(t.Context(), sqliteswap.PreserveIntent); err == nil {
		t.Fatal("final preserve floor ignored")
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_events") != before {
		t.Fatal("refused preserve intent committed")
	}
}

func TestSQLiteChangeFinalCapacityDoesNotStrandAbandon(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.physical.observation.Budget = nil
	if _, err := r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err != nil {
		t.Fatal("safe abandon gained capacity dependency", err)
	}
	r.physical.observation.ConstructionAbsent = true
	r.physical.observation.Durability = SQLiteChangeSynced
	if _, err := r.journal.Abandon(t.Context()); err != nil {
		t.Fatal("safe cleanup gained capacity dependency", err)
	}
}
func TestSQLiteChangeFinalStageCapacityRefuses(t *testing.T) {
	for _, counter := range []string{"bytes", "inodes", "memory"} {
		t.Run(counter, func(t *testing.T) { testFinalStageCapacity(t, counter) })
	}
}
func testFinalStageCapacity(t *testing.T, counter string) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	r.physical.onCheck = func() {
		calls++
		if calls == 2 {
			changeFinalCapacity(r, counter, false)
		}
	}
	if _, err := r.journal.Intent(t.Context(), sqliteswap.StageIntent); err == nil {
		t.Fatal("final stage reservation ignored")
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_events") != 1 {
		t.Fatal("refused stage intent committed")
	}
}

func TestSQLiteChangeFinalCompletionIdentityRefuses(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := r.installCandidate()
	original := *r.physical.observation.Budget
	calls := 0
	r.physical.onCheck = func() {
		calls++
		if calls == 2 {
			r.physical.observation.Budget = nil
		}
	}
	selector := SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1}
	if _, err := r.journal.Complete(t.Context(), next, selector); err == nil {
		t.Fatal("final identity loss completed")
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_completions") != 0 || r.fx.count("SELECT count(*) FROM data_sqlite_epoch_activations") != 0 || r.fx.count("SELECT count(*) FROM data_sqlite_change_completion_authorizations") != 0 {
		t.Fatal("refused final check committed terminal authority")
	}
	r.physical.onCheck = nil
	r.physical.observation.Budget = &original
	if _, err := r.journal.Complete(t.Context(), next, selector); err != nil {
		t.Fatal("control", err)
	}
}
