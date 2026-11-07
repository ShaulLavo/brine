//go:build linux

package store

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func TestSQLiteChangeAbandonRevertWithoutForwardAuthorization(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.stageCandidate()
	if _, err := r.journal.Intent(t.Context(), sqliteswap.PreserveIntent); err != nil {
		t.Fatal(err)
	}
	o := &r.physical.observation
	o.Locations.Live = sqliteswap.ObserveAbsent(o.Layout.LiveParent)
	o.Locations.Preserved = sqliteswap.ObserveBundle(o.Layout.PreservedParent, o.Source)
	if _, err := r.journal.Settle(t.Context(), sqliteswap.Preserved); err != nil {
		t.Fatal(err)
	}
	saved := cloneSQLiteChangeObservation(*o)
	if err := r.fx.s.MarkSQLiteChangeRecovery(t.Context(), r.op); err != nil {
		t.Fatal(err)
	}
	if err := r.cap.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.physical.guard.Release(); err != nil {
		t.Fatal(err)
	}
	raw := bytes.Replace(r.policyRaw, []byte("[sqlite_data_changes]\nmax_backup_age_seconds=300\nmax_restore_test_age_seconds=300\nrecovery_window_seconds=86400\n"), nil, 1)
	var err error
	r.pol, err = policy.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := r.pol.SQLiteChangeBounds(); present {
		t.Fatal("withdrawal failed")
	}
	resolver := r.operation(ops.SQLiteChangeResolve, r.op.ID, sqliteswap.Abandon)
	r.bind(resolver)
	r.physical.observation = saved
	if err := r.journal.ClaimResolution(t.Context()); err != nil {
		t.Fatal("claim abandon resolver", err)
	}
	if _, err := r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err != nil {
		t.Fatal("abandon intent", err)
	}
	if _, err := r.journal.Intent(t.Context(), sqliteswap.RevertIntent); err != nil {
		t.Fatal("revert intent", err)
	}
	o = &r.physical.observation
	o.Locations.Live = sqliteswap.ObserveBundle(o.Layout.LiveParent, o.Source)
	o.Locations.Preserved = sqliteswap.ObserveAbsent(o.Layout.PreservedParent)
	o.Budget = nil
	if _, err := r.journal.Settle(t.Context(), sqliteswap.Reverted); err != nil {
		t.Fatalf("safe original-restoring revert gained policy dependency: %v", err)
	}
	o.Locations.Staged = sqliteswap.ObserveAbsent(o.Layout.StagedParent)
	o.ConstructionAbsent = true
	receipt, err := r.journal.Abandon(t.Context())
	if err != nil || receipt.OperationID != resolver.ID || receipt.Outcome != sqliteswap.Abandoned {
		t.Fatal("safe abandon after revert", receipt, err)
	}
	state, err := r.fx.s.ReadSQLiteChangeAttempt(t.Context(), r.op.ID)
	if err != nil || state.Completion == nil || state.Completion.Outcome != sqliteswap.Abandoned || r.fx.state(r.op.ID) != ops.RecoveryRequired || r.fx.state(resolver.ID) != ops.Succeeded {
		t.Fatal("abandon lost its protected completion or rewrote the original", err)
	}
}

func TestSQLiteChangeAllocationRejectsPreservedIdentity(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := r.installCandidate()
	access := SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1}
	if _, err := r.journal.Complete(t.Context(), next, access); err != nil {
		t.Fatal(err)
	}
	activation, err := readSQLiteEpochActivation(t.Context(), r.fx.s.db, next.EpochID)
	if err != nil {
		t.Fatal(err)
	}
	activation.Allocation.DirectoryInode = r.physical.observation.Source.Directory.Inode
	raw, err := json.Marshal(activation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.db.ExecContext(t.Context(), "DROP TRIGGER data_sqlite_epoch_activations_no_update; UPDATE data_sqlite_epoch_activations SET canonical=? WHERE epoch_id=?", raw, next.EpochID); err != nil {
		t.Fatal(err)
	}
	if got, err := r.fx.s.ReadPreparationEvidence(t.Context(), next.DatabaseID); err == nil {
		t.Errorf("preparation reader accepted preserved inode %d instead of promoted inode %d", got.DirectoryInode, r.physical.observation.Candidate.Directory.Inode)
	}
	if candidate, err := r.fx.s.ArchiveCandidate(t.Context(), r.fx.app); err == nil {
		database, _ := candidate.Databases[0].SQLite()
		t.Errorf("archive reader accepted preserved inode %d", database.Allocation.DirectoryInode)
	}
	if _, err := r.fx.s.ReadCurrentSQLiteAllocation(t.Context(), next.DatabaseID); err == nil {
		t.Error("public allocation reader accepted the preserved directory")
	}
	if _, err := r.fx.s.ReadSQLiteChangeAttempt(t.Context(), r.op.ID); err == nil {
		t.Fatal("control did not reject activation versus candidate mismatch")
	}
}

func TestSQLiteChangeProspectiveDeliveryPlanIdentityDrift(t *testing.T) {
	r := newChangeFixture(t)
	selection := prospectiveSelection(t, r)
	_, receipt, err := readSQLiteEpochAccess(t.Context(), r.fx.s.db, r.physical.observation.NewPrefix.AccessID)
	if err != nil {
		t.Fatal(err)
	}
	id := changeCredentialID("plan", receipt.PlanID)
	var raw []byte
	if err := r.fx.s.db.QueryRowContext(t.Context(), "SELECT canonical FROM data_credential_records WHERE id=?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan CredentialRecord
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	plan.ID = prepID("a")
	raw, err = json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.db.ExecContext(t.Context(), "DROP TRIGGER data_credential_records_no_update; UPDATE data_credential_records SET canonical=? WHERE id=?", raw, id); err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.ReadSQLiteProspectiveEpochAccess(t.Context(), prepRequester, selection); err == nil {
		t.Fatal("protected prospective reader accepted original delivery plan with canonical ID different from its row ID")
	}
}

func TestSQLiteChangeAllocationRequiresCompletionEvidence(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := r.installCandidate()
	access := SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1}
	if _, err := r.journal.Complete(t.Context(), next, access); err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.db.ExecContext(t.Context(), "DROP TRIGGER data_sqlite_change_completions_no_delete; DELETE FROM data_sqlite_change_completions WHERE attempt_operation_id=?", r.op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.ReadCurrentSQLiteAllocation(t.Context(), next.DatabaseID); err == nil {
		t.Fatal("activation without protected completion qualified an allocation")
	}
}
