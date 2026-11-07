//go:build linux

package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/backupcredentials"
)

func prospectiveSelection(t *testing.T, r *changeFixture) SQLiteProspectiveAccessSelector {
	t.Helper()
	access, record, err := readSQLiteEpochAccess(t.Context(), r.fx.s.db, r.physical.observation.NewPrefix.AccessID)
	if err != nil {
		t.Fatal(err)
	}
	return SQLiteProspectiveAccessSelector{PlanID: r.planID, EpochID: r.manifest.NewEpoch, Version: record.Version, ReceiptID: access.ReceiptID, TargetSHA256: r.manifest.Facts.TargetSHA256}
}
func TestSQLiteProspectiveAccessReaderExactDelivery(t *testing.T) {
	r := newChangeFixture(t)
	selection := prospectiveSelection(t, r)
	got, err := r.fx.s.ReadSQLiteProspectiveEpochAccess(t.Context(), prepRequester, selection)
	if err != nil || got.ID != r.physical.observation.NewPrefix.AccessID || got.Credential.ID != selection.ReceiptID || got.Credential.Version != selection.Version || got.Access.EpochID != selection.EpochID {
		t.Fatal("exact prospective read", got, err)
	}
	files := backupcredentials.Files{Root: r.fx.s.dir + "/credentials"}
	delivered, err := files.Receipt(got.Credential.CredentialRef, got.Credential.Version)
	if err != nil || delivered.Scope.Epoch != string(selection.EpochID) || delivered.Scope.ChangeReviewID != selection.PlanID || delivered.Scope.RemotePrefix != got.Access.Prefix || delivered.Requester != prepRequester {
		t.Fatal("file association", err)
	}
	packet, err := files.Read(got.Credential.CredentialRef, got.Credential.Version)
	if err != nil {
		t.Fatal(err)
	}
	packet.Clear()
	selection.ReceiptID = ""
	if _, err = r.fx.s.ReadSQLiteProspectiveEpochAccess(t.Context(), prepRequester, selection); err != nil {
		t.Fatal("explicit unique version refused", err)
	}
}
func TestSQLiteProspectiveAccessReaderRefusesCrossedSelectors(t *testing.T) {
	r := newChangeFixture(t)
	exact := prospectiveSelection(t, r)
	cases := []SQLiteProspectiveAccessSelector{exact, exact, exact, exact, exact, exact}
	cases[0].Version = 0
	cases[1].Version++
	cases[2].EpochID = r.manifest.Facts.EpochID
	cases[3].PlanID = "sha256:" + string(makeHashByte('a'))
	cases[4].ReceiptID = prepID("a")
	cases[5].TargetSHA256 = string(makeHashByte('b'))
	for _, selection := range cases {
		assertProspectiveReadRefused(t, r, selection, prepRequester)
	}
	assertProspectiveReadRefused(t, r, exact, "deploy:"+string(makeHashByte('c')))
}
func makeHashByte(c byte) []byte {
	out := make([]byte, 64)
	for i := range out {
		out[i] = c
	}
	return out
}
func assertProspectiveReadRefused(t *testing.T, r *changeFixture, selection SQLiteProspectiveAccessSelector, requester string) {
	t.Helper()
	if _, err := r.fx.s.ReadSQLiteProspectiveEpochAccess(t.Context(), requester, selection); err == nil {
		t.Fatal("crossed prospective access accepted", selection)
	}
}
func TestSQLiteProspectiveAccessReaderRefusesExpiredAndColumnDrift(t *testing.T) {
	t.Run("expired", testProspectiveExpired)
	t.Run("column", testProspectiveColumnDrift)
	t.Run("absent", testProspectiveAbsent)
}
func testProspectiveExpired(t *testing.T) {
	r := newChangeFixture(t)
	exact := prospectiveSelection(t, r)
	// A second genuine delivery has a finite lifetime. The original remains immutable.
	expiry := time.Now().UTC().Add(time.Hour)
	version, id := deliverExpiringProspective(t, r, expiry)
	exact.Version, exact.ReceiptID = version, id
	if _, err := r.fx.s.ReadSQLiteProspectiveEpochAccess(t.Context(), prepRequester, exact); err != nil {
		t.Fatal(err)
	}
	r.fx.s.changeClock = func() time.Time { return expiry.Add(time.Second) }
	assertProspectiveReadRefused(t, r, exact, prepRequester)
}
func testProspectiveColumnDrift(t *testing.T) {
	r := newChangeFixture(t)
	exact := prospectiveSelection(t, r)
	source, err := r.fx.s.CredentialReceipt(t.Context(), r.manifest.Facts.BindingID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.db.ExecContext(t.Context(), "DROP TRIGGER data_sqlite_epoch_access_no_update; UPDATE data_sqlite_epoch_access SET receipt_id=?", source.ID); err != nil {
		t.Fatal(err)
	}
	exact.ReceiptID = ""
	assertProspectiveReadRefused(t, r, exact, prepRequester)
}
func testProspectiveAbsent(t *testing.T) {
	r := newChangeFixture(t)
	exact := prospectiveSelection(t, r)
	exact.Version += 100
	assertProspectiveReadRefused(t, r, exact, prepRequester)
}
func deliverExpiringProspective(t *testing.T, r *changeFixture, expiry time.Time) (uint64, string) {
	t.Helper()
	journal := r.fx.s.SQLiteChangeCredentials(r.physical.guard, r.pol, r.manifest.Facts.TargetSHA256, r.planID)
	service := backupcredentials.Service{Requester: prepRequester, Journal: journal, Files: backupcredentials.Files{Root: r.fx.s.dir + "/credentials"}, Scope: journal.Scope, Lock: func(context.Context) (func(), error) { return func() {}, nil }}
	plan, err := service.Plan(t.Context(), r.fx.app, &expiry)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"access_key_id":"synthetic-expiring","secret_access_key":"synthetic-expiring-secret","expires_at":%q}`, expiry.Format(time.RFC3339Nano))
	packet, err := backupcredentials.DecodePacket([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer packet.Clear()
	receipt, err := service.Deliver(t.Context(), plan, packet)
	if err != nil {
		t.Fatal(err)
	}
	return receipt.Version, changeCredentialID("receipt", plan.ID)
}
