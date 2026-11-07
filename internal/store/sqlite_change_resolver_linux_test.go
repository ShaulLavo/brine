//go:build linux

package store

import (
	"bytes"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func (r *changeFixture) recovering(disposition sqliteswap.Disposition) ops.Operation {
	r.t.Helper()
	original := r.op
	if err := r.fx.s.MarkSQLiteChangeRecovery(r.t.Context(), original); err != nil {
		r.t.Fatal(err)
	}
	if err := r.cap.Close(); err != nil {
		r.t.Fatal(err)
	}
	if err := r.physical.guard.Release(); err != nil {
		r.t.Fatal(err)
	}
	op := r.operation(ops.SQLiteChangeResolve, original.ID, disposition)
	r.bind(op)
	if err := r.journal.ClaimResolution(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	return op
}
func TestSQLiteChangeResolverAbandonPreservesOriginalOutcome(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	resolver := r.recovering(sqliteswap.Abandon)
	before, err := r.fx.s.ReadSQLiteChangeOutcome(t.Context(), r.op.ID)
	if err != nil || before == nil {
		t.Fatal(err)
	}
	if _, err = r.journal.Intent(t.Context(), sqliteswap.StageIntent); err == nil {
		t.Fatal("abandon resolver authorized forward intent")
	}
	if _, err = r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err != nil {
		t.Fatal(err)
	}
	r.physical.observation.Durability = SQLiteChangeSynced
	r.physical.observation.ConstructionAbsent = true
	receipt, err := r.journal.Abandon(t.Context())
	if err != nil || receipt.OperationID != resolver.ID || receipt.AttemptOperationID != r.op.ID {
		t.Fatal("resolver completion", receipt, err)
	}
	after, err := r.fx.s.ReadSQLiteChangeOutcome(t.Context(), r.op.ID)
	if err != nil || after == nil || before.Error != after.Error || !bytes.Equal(before.Receipt, after.Receipt) || r.fx.state(r.op.ID) != ops.RecoveryRequired {
		t.Fatal("original outcome overwritten", err)
	}
	if _, err = r.fx.s.ReadSQLiteChangeOutcome(t.Context(), resolver.ID); err != nil {
		t.Fatal("resolver lost reply", err)
	}
	if err = r.cap.Close(); err != nil {
		t.Fatal(err)
	}
	if err = r.physical.guard.Release(); err != nil {
		t.Fatal(err)
	}
	later := r.operation(ops.SQLiteChangeResolve, r.op.ID, sqliteswap.Abandon)
	r.bind(later)
	if err = r.journal.ClaimResolution(t.Context()); err != nil {
		t.Fatal(err)
	}
	noEffect, err := r.journal.ResolveSettled(t.Context())
	if err != nil || !noEffect.NoEffect || noEffect.OperationID != later.ID || noEffect.OperationID == receipt.OperationID {
		t.Fatal("later resolver borrowed another task result", noEffect, err)
	}
	if _, err = r.fx.s.ReadSQLiteChangeOutcome(t.Context(), later.ID); err != nil {
		t.Fatal("later readback", err)
	}
}
func TestSQLiteChangeDelayedCompletionExtendsRetention(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	at := r.manifest.Safety.ExpiresAt.Add(time.Minute)
	r.fx.s.changeClock = func() time.Time { return at }
	r.physical.observation.NewPrefix.Probe.ObservedAt = at
	next := r.installCandidate()
	receipt, err := r.journal.Complete(t.Context(), next, SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1})
	if err != nil {
		t.Fatal("delayed complete", err)
	}
	minimum := at.Add(time.Duration(r.manifest.Bounds.RecoveryWindowSeconds) * time.Second)
	if receipt.RecoverUntil.Before(minimum) {
		t.Fatal("claim-time recovery window reused", receipt.RecoverUntil, minimum)
	}
	later := at.Add(30 * 24 * time.Hour)
	r.fx.s.changeClock = func() time.Time { return later }
	if _, err = r.fx.s.ReadSQLiteChangeOutcome(t.Context(), receipt.OperationID); err != nil {
		t.Fatal("historical success expired", err)
	}
}
