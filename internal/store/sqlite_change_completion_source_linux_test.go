//go:build linux

package store

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func TestSQLiteChangeCompletionSourceRenewalAndHistoricalReadback(t *testing.T) {
	expiry := time.Now().UTC().Add(25 * time.Hour)
	r := newChangeFixtureExpiry(t, &expiry)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := r.installCandidate()
	at := expiry.Add(time.Hour)
	r.fx.s.changeClock = func() time.Time { return at }
	selector := SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1}
	if _, err := r.journal.Complete(t.Context(), next, selector); err == nil {
		t.Fatal("expired original completed")
	}
	original := cloneSQLiteChangeObservation(r.physical.observation)
	before, err := r.fx.s.ReadSQLitePreparedSource(t.Context(), r.fx.app, "main", r.manifest.Safety.PreparationID)
	if err != nil {
		t.Fatal(err)
	}
	r.refreshCompletionPolicy(at)
	r.resumeCompletion(original)
	r.physical.observation.NewPrefix.Probe.ObservedAt = at
	shortExpiry := at.Add(24 * time.Hour)
	insufficient := r.deliverSourceUntil(&shortExpiry)
	selector.SourceCredentialVersion = insufficient
	if _, err = r.journal.Complete(t.Context(), next, selector); err == nil {
		t.Fatal("equal completion deadline accepted")
	}
	validExpiry := shortExpiry.Add(time.Second)
	version := r.deliverSourceUntil(&validExpiry)
	for _, bad := range []uint64{0, 1, version + 100, next.CredentialVersion} {
		assertChangeCompletionSourceRefuses(t, r, next, selector.EpochAccessID, bad)
	}
	permit, permitErr := r.fx.s.ReadReplicaPermit(t.Context(), r.manifest.Facts.DatabaseID)
	if permitErr != nil || permit.Replica.EpochID != r.manifest.Facts.EpochID || permit.Replica.CredentialVersion != 1 {
		t.Fatal("inactive renewal changed predecessor", permitErr)
	}
	selector.SourceCredentialVersion = version
	receipt, err := r.journal.Complete(t.Context(), next, selector)
	if err != nil {
		t.Fatal("renewed exact source", err)
	}
	if receipt.RecoverUntil != shortExpiry {
		t.Fatal("deadline not Store-derived", receipt.RecoverUntil, shortExpiry)
	}
	after, err := r.fx.s.ReadSQLitePreparedSource(t.Context(), r.fx.app, "main", r.manifest.Safety.PreparationID)
	if err != nil || !sqliteSameJSON(before.Point, after.Point) || !before.Cutoff.Equal(after.Cutoff) || before.Credential.Version != after.Credential.Version {
		t.Fatal("renewal changed original source", err)
	}
	r.fx.s.changeClock = func() time.Time { return validExpiry.Add(30 * 24 * time.Hour) }
	if _, err = r.fx.s.ReadSQLiteChangeOutcome(t.Context(), receipt.OperationID); err != nil {
		t.Fatal("historical source authorization followed later clock", err)
	}
}
func (r *changeFixture) refreshCompletionPolicy(at time.Time) {
	r.t.Helper()
	evidence, _ := r.pol.BackupRetention("primary")
	raw := bytes.Replace(r.policyRaw, []byte(evidence.VerifiedAt), []byte(at.Format(time.RFC3339Nano)), 1)
	fresh, err := policy.Parse(raw)
	if err != nil {
		r.t.Fatal(err)
	}
	r.pol = fresh
	req := dataRequest()
	req.App, req.PolicyHash = r.fx.app, fresh.Hash()
	if _, err = r.fx.s.ReserveDatabase(r.t.Context(), req); err != nil {
		r.t.Fatal(err)
	}
}
func (r *changeFixture) resumeCompletion(observation SQLiteChangeObservation) {
	r.t.Helper()
	if err := r.fx.s.MarkSQLiteChangeRecovery(r.t.Context(), r.op); err != nil {
		r.t.Fatal(err)
	}
	if err := r.cap.Close(); err != nil {
		r.t.Fatal(err)
	}
	if err := r.physical.guard.Release(); err != nil {
		r.t.Fatal(err)
	}
	resolver := r.operation(ops.SQLiteChangeResolve, r.op.ID, sqliteswap.Continue)
	r.bind(resolver)
	r.physical.observation = observation
	if err := r.journal.ClaimResolution(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}
func assertChangeCompletionSourceRefuses(t *testing.T, r *changeFixture, next data.ReplicaBinding, access string, sourceVersion uint64) {
	t.Helper()
	if _, err := r.journal.Complete(t.Context(), next, SQLiteChangeCompletionAccess{EpochAccessID: access, SourceCredentialVersion: sourceVersion}); err == nil {
		t.Fatal("unqualified source version completed", sourceVersion)
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_completions") != 0 || r.fx.count("SELECT count(*) FROM data_sqlite_epoch_activations") != 0 {
		t.Fatal("refusal changed terminal state")
	}
}

func TestSQLiteChangeCompletionSourceRejectsCrossedProtectedReceipt(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := r.installCandidate()
	expiry := time.Now().UTC().Add(3 * 24 * time.Hour)
	version := r.deliverSourceUntil(&expiry)
	var id string
	var raw []byte
	if err := r.fx.s.db.QueryRowContext(t.Context(), "SELECT id,canonical FROM data_credential_records WHERE kind='receipt' AND json_extract(canonical,'$.version')=?", version).Scan(&id, &raw); err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.db.ExecContext(t.Context(), "DROP TRIGGER data_credential_records_no_update"); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"app", "requester", "target_hash", "policy_hash", "epoch_id", "credential_ref", "plan_id"} {
		testChangeCrossedCompletionReceipt(t, r, next, id, raw, version, field)
	}
	if _, err := r.journal.Complete(t.Context(), next, SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: version}); err != nil {
		t.Fatal("restored control", err)
	}
}
func testChangeCrossedCompletionReceipt(t *testing.T, r *changeFixture, next data.ReplicaBinding, id string, raw []byte, version uint64, field string) {
	t.Helper()
	var crossed map[string]any
	if err := json.Unmarshal(raw, &crossed); err != nil {
		t.Fatal(err)
	}
	crossed[field] = "foreign"
	encoded, err := json.Marshal(crossed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.fx.s.db.ExecContext(t.Context(), "UPDATE data_credential_records SET canonical=? WHERE id=?", encoded, id); err != nil {
		t.Fatal(err)
	}
	assertChangeCompletionSourceRefuses(t, r, next, r.physical.observation.NewPrefix.AccessID, version)
	if _, err = r.fx.s.db.ExecContext(t.Context(), "UPDATE data_credential_records SET canonical=? WHERE id=?", raw, id); err != nil {
		t.Fatal(err)
	}
}
