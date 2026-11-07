//go:build linux

package store

import (
	"testing"

	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func TestSQLiteChangeClaimAndGuardRefusals(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.cap.check(t.Context(), sqliteswap.Claimed); err != nil {
		t.Fatal("physical check", err)
	}
	tx, err := r.fx.s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	facts, current, err := readSQLiteChangeFacts(t.Context(), tx, r.fx.app, r.manifest.Facts.DatabaseID, sqliteNow())
	if err != nil {
		t.Fatal("claim facts", err)
	}
	if facts.Facts != r.manifest.Facts || !sqliteSameJSON(facts.Safety, r.manifest.Safety) {
		t.Fatal("facts mismatch", facts.Facts, r.manifest.Facts)
	}
	if err = validateSQLiteChangeAuthority(r.pol, r.manifest, current, sqliteNow()); err != nil {
		t.Fatal("authority", err)
	}
	if err = admitSQLiteChangeSchemas(t.Context(), tx, r.manifest, current, r.physical.observation.Host.Schema); err != nil {
		t.Fatal("schema", err)
	}
	_ = tx.Rollback()
	a, err := r.journal.Claim(t.Context())
	if err != nil {
		t.Fatal("claim", err)
	}
	state, err := r.fx.s.ReadSQLiteChangeAttempt(t.Context(), a.OperationID)
	if err != nil || len(state.Events) != 1 || state.Attempt != a {
		t.Fatal("lost claim readback", err)
	}
	if _, err = r.journal.Claim(t.Context()); err == nil {
		t.Fatal("second claim accepted")
	}
	if _, err = r.journal.Intent(t.Context(), sqliteswap.StageIntent); err != nil {
		t.Fatal("intent", err)
	}
	if _, err = r.journal.Intent(t.Context(), sqliteswap.PromoteIntent); err == nil {
		t.Fatal("skipped stage accepted")
	}
	if err = r.physical.hold.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err = r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err == nil {
		t.Fatal("released child accepted")
	}
}
func TestSQLiteChangeCallerBuiltGuardRefuses(t *testing.T) {
	var guard SQLiteChangeGuard
	if _, err := (&SQLiteChangeJournal{held: &guard}).Claim(t.Context()); err == nil {
		t.Fatal("caller-built guard accepted")
	}
}
func TestSQLiteChangeAbandonCompletion(t *testing.T) {
	r := newChangeFixture(t)
	a, err := r.journal.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err != nil {
		t.Fatal(err)
	}
	r.physical.observation.Durability = SQLiteChangeSynced
	r.physical.observation.ConstructionAbsent = true
	receipt, err := r.journal.Abandon(t.Context())
	if err != nil {
		t.Fatal("complete abandon", err)
	}
	state, err := r.fx.s.ReadSQLiteChangeAttempt(t.Context(), a.OperationID)
	if err != nil || state.Completion == nil || *state.Completion != receipt {
		t.Fatal("lost terminal readback", err)
	}
}
