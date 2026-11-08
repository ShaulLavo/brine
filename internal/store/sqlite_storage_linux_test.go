//go:build linux

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
)

func sqliteStorageCommittedFixture(t *testing.T) (sqliteRootStoreFixture, plan.Plan, data.SQLiteRootQualification) {
	t.Helper()
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	fx := &prepFixture{t: t, s: f.s, reserved: ReservedDatabase{Database: f.proposal.Database, Replica: f.proposal.Replica}}
	fx.commitReplica()
	p := sqliteRootDeploymentFixture(t, f)
	op := sqliteRootStoreOperation(t, f.s, p, "storage-release")
	q, err := f.s.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: op.ID, SourceOperationID: op.ID}, f.receipt.DatabaseID, sqliteRootFreshObservation(f))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.CommitRelease(t.Context(), p.App, sqliteRootRelease(p, op.ID)); err != nil {
		t.Fatal(err)
	}
	if err = f.s.RecordWriterAttempt(t.Context(), f.receipt.IncarnationID, op.ID); err != nil {
		t.Fatal(err)
	}
	return f, p, q
}

func TestSQLiteStorageProtectedCurrentRelease(t *testing.T) {
	f, p, q := sqliteStorageCommittedFixture(t)
	later := sqliteRootStoreOperation(t, f.s, p, "unrelated-newer-baseline")
	if _, err := f.s.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: later.ID, SourceOperationID: later.ID}, f.receipt.DatabaseID, sqliteRootFreshObservation(f)); err != nil {
		t.Fatal(err)
	}
	h, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID)
	if err != nil || h.Validate() != nil || !reflect.DeepEqual(h.RootQualification, q) || !reflect.DeepEqual(h.OriginalAllocation, f.receipt) || h.Placement.ReleaseID != q.OperationID || h.Placement.EpochID != f.proposal.Replica.EpochID {
		t.Fatal(h, err)
	}
	untouched, err := f.s.ReadAllocation(t.Context(), f.receipt.DatabaseID)
	if err != nil || untouched != nil {
		t.Fatal("storage history revived empty proof", err)
	}
	preview, err := OpenPreviewReadOnly(t.Context(), f.s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = preview.Close() }()
	got, err := preview.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID)
	if err != nil || !reflect.DeepEqual(got, h) {
		t.Fatal("read-only selection", err)
	}
}

func TestSQLiteStorageOneConsistentReadTransaction(t *testing.T) {
	f, p, first := sqliteStorageCommittedFixture(t)
	later := sqliteRootStoreOperation(t, f.s, p, "later-head")
	if _, err := f.s.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: later.ID, SourceOperationID: later.ID}, f.receipt.DatabaseID, sqliteRootFreshObservation(f)); err != nil {
		t.Fatal(err)
	}
	other, err := OpenContext(t.Context(), f.s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	tx, err := f.s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	before, err := f.s.readSQLiteStorageHistory(t.Context(), tx, f.receipt.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	if err = other.CommitRelease(t.Context(), p.App, sqliteRootRelease(p, later.ID)); err != nil {
		t.Fatal(err)
	}
	during, err := f.s.readSQLiteStorageHistory(t.Context(), tx, f.receipt.DatabaseID)
	if err != nil || !reflect.DeepEqual(before, during) || during.Placement.ReleaseID != first.OperationID {
		t.Fatal("mixed read snapshot", err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID)
	if err != nil || after.Placement.ReleaseID != later.ID {
		t.Fatal("new snapshot did not select protected head", err)
	}
}

func TestSQLiteStorageMissingSelectedQualificationDoesNotBorrow(t *testing.T) {
	f, p, q := sqliteStorageCommittedFixture(t)
	later := sqliteRootStoreOperation(t, f.s, p, "unrelated")
	if _, err := f.s.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: later.ID, SourceOperationID: later.ID}, f.receipt.DatabaseID, sqliteRootFreshObservation(f)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER data_sqlite_root_qualifications_no_delete"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.ExecContext(t.Context(), "DELETE FROM data_sqlite_root_qualifications WHERE operation_id=?", q.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal("borrowed another qualification", err)
	}
}

func TestSQLiteStorageAbsentAndMalformed(t *testing.T) {
	for _, name := range []string{"absent", "malformed", "crossed", "missing dependency", "active incarnation", "uncommitted binding"} {
		t.Run(name, func(t *testing.T) { testSQLiteStorageRecordFailure(t, name) })
	}
}

func testSQLiteStorageRecordFailure(t *testing.T, name string) {
	f, _, qualification := sqliteStorageCommittedFixture(t)
	switch name {
	case "absent":
		if _, err := f.s.ReadSQLiteStorageHistory(t.Context(), data.DatabaseID(strings.Repeat("f", 32))); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		return
	case "malformed", "crossed", "missing dependency":
		sqliteStorageCorruptQualification(t, f, qualification, name)
	case "active incarnation":
		if _, err := f.s.db.ExecContext(t.Context(), "DELETE FROM data_active_incarnations WHERE app=?", f.p.App); err != nil {
			t.Fatal(err)
		}
	case "uncommitted binding":
		if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER data_replica_commits_no_delete; DELETE FROM data_replica_commits"); err != nil {
			t.Fatal(err)
		}
	}
	_, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID)
	if err == nil || (name != "active incarnation" && errors.Is(err, ErrNotFound)) {
		t.Fatal("bad evidence became absent/qualified", err)
	}
}

func sqliteStorageCorruptQualification(t *testing.T, f sqliteRootStoreFixture, q data.SQLiteRootQualification, name string) {
	t.Helper()
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER data_sqlite_root_qualifications_no_update"); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{}`)
	if name == "crossed" {
		q.Requester = "foreign"
		raw, _ = q.CanonicalBytes()
	}
	if name == "missing dependency" {
		// The row remains present but its plan join cannot resolve. This must not
		// become the ordinary absent-history fallback.
		if _, err := f.s.db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF; UPDATE data_sqlite_root_qualifications SET plan_id='missing' WHERE operation_id=?", q.OperationID); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := f.s.db.ExecContext(t.Context(), "UPDATE data_sqlite_root_qualifications SET canonical=?,sha256=? WHERE operation_id=?", raw, sqliteHash(raw), q.OperationID); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteStorageLegacyUnreleasedAndCancellation(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	if _, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal("unreleased became qualified", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.s.ReadSQLiteStorageHistory(ctx, f.receipt.DatabaseID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestSQLiteStorageRejectsRecoveredRelease(t *testing.T) {
	f, p, q := sqliteStorageCommittedFixture(t)
	// A real immutable release can be reused under a resolver ID, but that ID
	// must not inherit the original operation's qualification.
	if err := f.s.SetOperationState(t.Context(), q.OperationID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	resolver, _, err := f.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: q.OperationID}, prepRequester, "resolver-release")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.CommitRelease(t.Context(), p.App, sqliteRootRelease(p, resolver.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID); !errors.Is(err, ErrSQLiteStorageUnqualified) || errors.Is(err, ErrNotFound) {
		t.Fatal("recovered release borrowed source-owner baseline", err)
	}
}

func TestSQLiteStorageHistoryRetainsCanonicalBytes(t *testing.T) {
	f, _, q := sqliteStorageCommittedFixture(t)
	var before []byte
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT canonical FROM data_allocations WHERE database_id=?", f.receipt.DatabaseID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	h, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(h.OriginalAllocation)
	a, _ := q.CanonicalBytes()
	b, _ := h.RootQualification.CanonicalBytes()
	if string(before) != string(after) || string(a) != string(b) {
		t.Fatal("reader rewrote immutable history")
	}
}

func TestSQLiteStorageActivatedPlacementRemainsUnqualified(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := r.installCandidate()
	if _, err := r.journal.Complete(t.Context(), next, SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.ReadSQLiteStorageHistory(t.Context(), next.DatabaseID); !errors.Is(err, ErrSQLiteStorageUnqualified) || errors.Is(err, ErrNotFound) {
		t.Fatal("activated directory adopted through ordinary baseline", err)
	}
}
