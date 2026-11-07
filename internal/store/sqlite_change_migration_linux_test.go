//go:build linux

package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

func TestSQLiteChangeV37PreservationAndReadOnlyRefusal(t *testing.T) {
	fx := newPrepFixture(t)
	fx.prepared(prepID("1"))
	task, in := fx.preflight(sqliteprep.AbandonTask, prepID("1"), "")
	if _, err := fx.service(newPrepHostStopped(fx), nil).Abandon(t.Context(), task, in); err != nil {
		t.Fatal(err)
	}
	queries := []string{"SELECT * FROM operations ORDER BY id", "SELECT * FROM events ORDER BY operation_id,seq", "SELECT * FROM operation_outcomes ORDER BY operation_id", "SELECT * FROM data_sqlite_point_consumers ORDER BY preparation_id", "SELECT * FROM data_sqlite_consumer_completions ORDER BY preparation_id", "SELECT * FROM data_fences ORDER BY id"}
	before := dropRowsFingerprint(t, fx.s, queries)
	makeExactV37ChangeFixture(t, fx.s)
	dir := fx.s.dir
	if err := fx.s.Close(); err != nil {
		t.Fatal(err)
	}
	readonly, err := OpenReadOnly(t.Context(), dir)
	var schema *SchemaError
	if !errors.As(err, &schema) || schema.Version != 37 {
		if readonly != nil {
			_ = readonly.Close()
		}
		t.Fatal("old schema read-only admitted", err)
	}
	s, err := OpenContext(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if before != dropRowsFingerprint(t, s, queries) {
		t.Fatal("migration changed retained history")
	}
	if _, err = s.ReadSQLiteTaskOutcome(t.Context(), task.OperationID); err != nil {
		t.Fatal("old consumer history", err)
	}
}
func TestSQLiteChangeMigrationRollback(t *testing.T) {
	s := openTest(t)
	makeExactV37ChangeFixture(t, s)
	execRemovalFixture(t, s, "CREATE TABLE data_sqlite_change_plans(collision TEXT)")
	dir := s.dir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenContext(t.Context(), dir)
	if err == nil {
		_ = reopened.Close()
		t.Fatal("partial migration committed")
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version int
	if err = db.QueryRowContext(t.Context(), "SELECT version FROM schema_version").Scan(&version); err != nil || version != 37 {
		t.Fatal("failed migration changed version", version, err)
	}
	var count int
	if err = db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('data_sqlite_change_reviews','operations_v38')").Scan(&count); err != nil || count != 0 {
		t.Fatal("partial objects survived", count, err)
	}
}

func TestSQLiteChangeV37RetainedRemovalHistory(t *testing.T) {
	r := newRemovalFixture(t, false)
	receipt := r.abandon(r.claim())
	r.assertSuccess(receipt)
	if err := r.guard.Close(); err != nil {
		t.Fatal(err)
	}
	queries := []string{"SELECT * FROM operations ORDER BY id", "SELECT * FROM events ORDER BY operation_id,seq", "SELECT * FROM operation_outcomes ORDER BY operation_id", "SELECT * FROM data_sqlite_point_consumers ORDER BY preparation_id", "SELECT * FROM data_sqlite_consumer_completions ORDER BY preparation_id", "SELECT * FROM data_sqlite_archive_attempts ORDER BY archive_operation_id", "SELECT * FROM data_sqlite_archive_completions ORDER BY archive_id"}
	before := dropRowsFingerprint(t, r.fx.s, queries)
	makeExactV37ChangeFixture(t, r.fx.s)
	dir := r.fx.s.dir
	if err := r.fx.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenContext(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if before != dropRowsFingerprint(t, reopened, queries) {
		t.Fatal("v38 changed retained removal rows")
	}
	got, found, err := reopened.ReadSQLiteRetireSuccess(t.Context(), r.task)
	if err != nil || !found || !sqliteSameJSON(got, receipt) {
		t.Fatal("retained removal readback", err)
	}
	var broken int
	if err = reopened.db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_foreign_key_check").Scan(&broken); err != nil || broken != 0 {
		t.Fatal("migration foreign keys", broken, err)
	}
}
