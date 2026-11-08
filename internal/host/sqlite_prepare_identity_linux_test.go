//go:build linux

package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/store"
)

func sqlitePreparationIdentityRig(t *testing.T) *sqlitePrepRig {
	t.Helper()
	file, err := openPathNoFollow(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, unsupported, err := sqlitePreparationInitialIdentity(file)
	closeErr := file.Close()
	if unsupported {
		t.Skip("initial metadata profile unsupported; strict positive has its own tag")
	}
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	r, _, _, _ := sqliteStorageHostFixture(t, true)
	return r
}

func TestSQLitePreparationIdentityConnectedHistoricalAndLostReply(t *testing.T) {
	r := sqlitePreparationIdentityRig(t)
	sqlitePreparationIdentityConnected(t, r)
}

func sqlitePreparationIdentityConnected(t *testing.T, r *sqlitePrepRig) {
	t.Helper()
	o := r.operations()
	args := dispatch.SQLitePrepareArgs{App: "hello", Database: "main", IdempotencyKey: r.key()}
	accepted, err := o.Prepare(t.Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	runner := r.runner(o)
	inner := runner.TaskHandlers[ops.SQLitePrepare]
	runner.TaskHandlers[ops.SQLitePrepare] = func(ctx context.Context, op ops.Operation) (json.RawMessage, error) {
		if _, err := inner(ctx, op); err != nil {
			return nil, err
		}
		return nil, errors.New("lost completion reply")
	}
	_ = runner.Run(t.Context(), accepted.OperationID)
	_, receipt := r.outcome(accepted.OperationID)
	if receipt == nil {
		t.Fatal("qualified preparation failed")
	}
	association, err := r.state.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID)
	if err != nil || association.Validate() != nil || association.OperationID != accepted.OperationID || association.Snapshot.Roles[sqliteprep.SourceWAL].Member.Presence != sqliteprep.Absent || association.Snapshot.Roles[sqliteprep.SourceJournal].Member.Presence != sqliteprep.Absent {
		t.Fatal("joined association missing", err)
	}
	if association.ReceiptSHA256 == "" || association.Snapshot.Roles[sqliteprep.SourceDB].Member.Size == 0 {
		t.Fatal("incomplete association")
	}
	before, _ := association.CanonicalBytes()
	puts, gets := r.remote.counts()
	again, err := o.Prepare(t.Context(), args)
	if err != nil || again.OperationID != accepted.OperationID {
		t.Fatal(err)
	}
	_ = r.runner(o).Run(t.Context(), accepted.OperationID)
	if afterPuts, afterGets := r.remote.counts(); puts != afterPuts || gets != afterGets {
		t.Fatal("lost reply repeated effects")
	}
	if _, abandoned := r.abandon(receipt.PreparationID); abandoned == nil {
		t.Fatal("abandon failed")
	}
	// No host source remains to inspect. A legitimate later release is enough to
	// invalidate today's history selector without invalidating original history.
	release, err := r.state.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	release.ID = "later-unqualified-source"
	if err = r.state.CommitRelease(t.Context(), "hello", release); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(r.path("-dir"), r.path("-dir")+"-moved"); err != nil {
		t.Fatal(err)
	}
	got, err := r.state.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID)
	raw, _ := got.CanonicalBytes()
	if err != nil || string(raw) != string(before) {
		t.Fatal("historical read required today's source/head", err)
	}
	readOnly, err := store.OpenReadOnly(t.Context(), r.root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readOnly.Close() }()
	got, err = readOnly.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID)
	if err != nil || !reflect.DeepEqual(got, association) {
		t.Fatal("read-only historical association", err)
	}
	r.exec.assertNothingStarted(t)
}

// This driver calls the actual physical guard and journal through the service,
// replacing only the final callback to exercise refusal/rollback boundaries.
type preparationIdentityJournal struct {
	*store.SQLitePreparationJournal
	before func(sqliteprep.History, sqliteprep.PreparedPoint, *sqliteSource) error
}

func (j preparationIdentityJournal) CompletePrepare(ctx context.Context, h sqliteprep.History, p sqliteprep.PreparedPoint, held sqliteprep.StoppedSource) (sqliteprep.Receipt, error) {
	if err := j.before(h, p, held.(*sqliteSource)); err != nil {
		return sqliteprep.Receipt{}, err
	}
	return j.SQLitePreparationJournal.CompletePrepare(ctx, h, p, held)
}

func runPreparationIdentityService(t *testing.T, r *sqlitePrepRig, before func(sqliteprep.History, sqliteprep.PreparedPoint, *sqliteSource) error) (sqliteprep.Task, sqliteprep.Result, error) {
	t.Helper()
	o := r.operations()
	accepted, err := o.Prepare(t.Context(), dispatch.SQLitePrepareArgs{App: "hello", Database: "main", IdempotencyKey: r.key()})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.state.TransitionOperation(t.Context(), accepted.OperationID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	task, input, err := r.state.SQLiteTask(t.Context(), accepted.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	journal := r.state.SQLiteObservedPreparationJournal(observeSQLiteLocation, observeSQLiteSchema)
	service := sqliteprep.Service{Host: r.host(), Journal: preparationIdentityJournal{journal, before}}
	result, err := service.Prepare(t.Context(), task, input)
	return task, result, err
}

func TestSQLitePreparationIdentityPhysicalAndScopeRefusals(t *testing.T) {
	for _, name := range []string{"key", "boot", "role", "missing role", "receipt", "replacement", "ancestor", "released hold", "foreign hold", "history"} {
		t.Run(name, func(t *testing.T) { testPreparationIdentityRefusal(t, name) })
	}
}

func testPreparationIdentityRefusal(t *testing.T, name string) {
	r := sqlitePreparationIdentityRig(t)
	task, _, err := runPreparationIdentityService(t, r, func(h sqliteprep.History, _ sqliteprep.PreparedPoint, s *sqliteSource) error {
		return mutatePreparationIdentity(t, r, h, s, name)
	})
	if err == nil {
		t.Fatal("qualified completion admitted changed identity", name)
	}
	state, err := r.state.GetOperation(t.Context(), task.OperationID)
	if err != nil || state.State == ops.Succeeded {
		t.Fatal(state.State, err)
	}
	if _, err = r.state.ReadSQLitePreparationIdentity(t.Context(), r.preparationID(state)); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("refusal retained association", err)
	}
}

func mutatePreparationIdentity(t *testing.T, r *sqlitePrepRig, _ sqliteprep.History, s *sqliteSource, name string) error {
	t.Helper()
	switch name {
	case "key":
		s.identity.Snapshot.Roles[sqliteprep.SourceDB].Key.HandleHex = "0102030405060708"
	case "boot":
		s.identity.Snapshot.BootID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	case "role":
		s.identity.Snapshot.Roles[sqliteprep.SourceWAL].Role = sqliteprep.SourceJournal
	case "missing role":
		s.identity.Snapshot.Roles[sqliteprep.SourceDB].Key = data.SQLiteFileIdentity{}
	case "receipt":
		s.identity.AllocationSHA256 = ""
	case "replacement":
		writeSQLitePrepDatabase(t, r.path(""), "v1")
	case "ancestor":
		return os.Rename(filepath.Dir(r.path("-dir")), filepath.Dir(r.path("-dir"))+"-moved")
	case "released hold":
		return s.hold.Release()
	case "foreign hold":
		return replacePreparationHold(t, s)
	case "history":
		s.identity.ReleaseID = "different-release"
	}
	return nil
}

func replacePreparationHold(t *testing.T, s *sqliteSource) error {
	t.Helper()
	foreign := newSQLitePrepRig(t, []string{"v1"}, "v1")
	guard, err := foreign.state.AcquireSQLiteMutationGuard(t.Context(), foreign.database.DatabaseID)
	if err != nil {
		return err
	}
	t.Cleanup(func() { _ = guard.Release() })
	hold, err := guard.HoldSource(t.Context())
	if err != nil {
		return err
	}
	t.Cleanup(func() { _ = hold.Release() })
	original := s.hold
	t.Cleanup(func() { _ = original.Release() })
	s.hold = hold
	return nil
}

func TestSQLitePreparationIdentityLegacyHasNoAssociation(t *testing.T) {
	r := newSQLitePrepRig(t, []string{"v1"}, "v1")
	_, receipt := r.prepare(t.Context(), "")
	if receipt == nil {
		t.Fatal("ordinary preparation failed")
	}
	if _, err := r.state.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestSQLitePreparationIdentityInitialUnsupportedAndErrors(t *testing.T) {
	file, err := os.Open("/proc")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	_, unsupported, err := sqlitePreparationInitialIdentity(file)
	if !unsupported || err != nil {
		t.Fatal("unsupported initial profile", unsupported, err)
	}
	closed, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	if _, unsupported, err = sqlitePreparationInitialIdentity(closed); err == nil || unsupported {
		t.Fatal("closed descriptor disguised as absence", unsupported, err)
	}
}

// Control-store access for SQL failure/corruption fixtures only. No arbitrary
// identity writer is exported by the production Store.
func preparationIdentityDatabase(t *testing.T, r *sqlitePrepRig) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(r.root, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestSQLitePreparationIdentityAtomicInsertRollback(t *testing.T) {
	r := sqlitePreparationIdentityRig(t)
	db := preparationIdentityDatabase(t, r)
	if _, err := db.Exec(`CREATE TRIGGER identity_test_failure BEFORE INSERT ON data_sqlite_preparation_identities BEGIN SELECT RAISE(ABORT,'injected association failure'); END`); err != nil {
		t.Fatal(err)
	}
	task, _, err := runPreparationIdentityService(t, r, func(sqliteprep.History, sqliteprep.PreparedPoint, *sqliteSource) error { return nil })
	if err == nil {
		t.Fatal("injected association insert succeeded")
	}
	for _, query := range []string{
		`SELECT count(*) FROM data_sqlite_preparation_identities WHERE operation_id=?`,
		`SELECT count(*) FROM data_sqlite_prepared_points WHERE preparation_id=(SELECT id FROM data_sqlite_preparations WHERE operation_id=?)`,
		`SELECT count(*) FROM data_sqlite_preparation_events WHERE stage='prepared' AND preparation_id=(SELECT id FROM data_sqlite_preparations WHERE operation_id=?)`,
		`SELECT count(*) FROM operation_outcomes WHERE operation_id=? AND json_extract(canonical,'$.receipt') IS NOT NULL`,
		`SELECT count(*) FROM operations WHERE id=? AND state='succeeded'`,
		`SELECT count(*) FROM events WHERE operation_id=? AND kind='state' AND state='succeeded'`,
	} {
		var count int
		if err = db.QueryRow(query, task.OperationID).Scan(&count); err != nil || count != 0 {
			t.Fatal("partial completion", query, count, err)
		}
	}
	// The remote point insert is also rolled back, despite the successful upload.
	var count int
	if err = db.QueryRow(`SELECT count(*) FROM data_restore_points`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestSQLitePreparationIdentityHistoricalCorruptionAndNoBackfill(t *testing.T) {
	for _, name := range []string{"column", "receipt", "release", "qualification", "hash", "canonical", "backfill"} {
		t.Run(name, func(t *testing.T) { testPreparationIdentityCorruption(t, name) })
	}
}

func testPreparationIdentityCorruption(t *testing.T, name string) {
	r := sqlitePreparationIdentityRig(t)
	_, receipt := r.prepare(t.Context(), "")
	if receipt == nil {
		t.Fatal("prepare failed")
	}
	association, err := r.state.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID)
	if err != nil {
		t.Fatal(err)
	}
	db := preparationIdentityDatabase(t, r)
	if _, err = db.Exec(`UPDATE data_sqlite_preparation_identities SET sha256=sha256`); err == nil {
		t.Fatal("mutable association")
	}
	if _, err = db.Exec(`DELETE FROM data_sqlite_preparation_identities`); err == nil {
		t.Fatal("deletable association")
	}
	if name == "backfill" {
		testPreparationIdentityNoBackfill(t, db)
		return
	}
	if _, err = db.Exec(`DROP TRIGGER data_sqlite_preparation_identities_no_update`); err != nil {
		t.Fatal(err)
	}
	if name == "column" {
		_, err = db.Exec(`UPDATE data_sqlite_preparation_identities SET release_id='crossed'`)
	} else {
		err = corruptPreparationIdentity(db, association, name)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.state.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatal("corruption became absence or success", name, err)
	}
}

func corruptPreparationIdentity(db *sql.DB, a sqliteprep.SourceIdentity, name string) error {
	switch name {
	case "receipt":
		a.ReceiptSHA256 = a.PreparedSHA256
	case "release":
		a.ReleaseSHA256 = a.PreparedSHA256
	case "qualification":
		a.QualificationSHA256 = a.PreparedSHA256
	case "hash":
		_, err := db.Exec(`UPDATE data_sqlite_preparation_identities SET sha256=?`, a.PreparedSHA256)
		return err
	}
	raw, err := a.CanonicalBytes()
	if err != nil {
		return err
	}
	if name == "canonical" {
		raw = append(raw, byte('\n'))
	}
	sum, _ := a.SHA256()
	_, err = db.Exec(`UPDATE data_sqlite_preparation_identities SET canonical=?,sha256=?,qualification_sha256=?`, raw, sum, a.QualificationSHA256)
	return err
}

func testPreparationIdentityNoBackfill(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`DROP TRIGGER data_sqlite_preparation_identities_no_delete`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TEMP TABLE retained_identity AS SELECT * FROM data_sqlite_preparation_identities; DELETE FROM data_sqlite_preparation_identities; INSERT INTO data_sqlite_preparation_identities SELECT * FROM retained_identity`); err == nil {
		t.Fatal("historical task accepted new association")
	}
}

func TestSQLitePreparationIdentityAuthoritativeOptionalMembers(t *testing.T) {
	r := sqlitePreparationIdentityRig(t)
	for _, suffix := range []string{"-wal", "-journal"} {
		if err := os.WriteFile(r.path(suffix), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	history, err := r.state.ReadSQLiteStorageHistory(t.Context(), r.database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	source, err := openSQLiteSource(r.database, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	if err = source.beginIdentity(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	capture, err := source.SQLitePreparationIdentity(t.Context())
	if err != nil || capture == nil {
		t.Fatal(err)
	}
	for _, role := range []sqliteprep.SourceRole{sqliteprep.SourceWAL, sqliteprep.SourceJournal} {
		observed := capture.Snapshot.Roles[role]
		if observed.Member.Presence != sqliteprep.Regular || observed.Key.Validate() != nil {
			t.Fatal("optional presence was lost", role)
		}
	}
	if err = os.Rename(r.path("-journal"), r.path("-journal")+"-moved"); err != nil {
		t.Fatal(err)
	}
	if _, err = source.SQLitePreparationIdentity(t.Context()); err == nil {
		t.Fatal("later absence became original absence")
	}
}
