package store

import (
	"os"
	"strings"
	"testing"
)

func makeExactV36RemovalFixture(t *testing.T, s *Store) {
	t.Helper()
	var exists, count int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='data_sqlite_archive_attempts'").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists == 0 {
		return
	}
	err := s.db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM data_sqlite_archive_attempts)+(SELECT count(*) FROM data_sqlite_retire_inputs)+(SELECT count(*) FROM operations WHERE kind IN ('sqlite_retire','sqlite_retire_resolve'))`).Scan(&count)
	if err != nil || count != 0 {
		t.Fatal("cannot rewind active removal state", count, err)
	}
	execRemovalFixture(t, s, "PRAGMA foreign_keys=OFF; PRAGMA legacy_alter_table=ON; DROP TRIGGER data_fences_sqlite_archive_release")
	for _, table := range []string{"data_sqlite_archive_recovery", "data_sqlite_archive_completions", "data_sqlite_archive_claims", "data_sqlite_archive_attempts", "data_sqlite_retire_inputs", "data_sqlite_retire_settlements"} {
		execRemovalFixture(t, s, "DROP TABLE "+table)
	}
	execRemovalFixture(t, s, "DROP TRIGGER data_sqlite_point_consumers_task_exclusive; DROP TRIGGER data_sqlite_consumer_completions_task_exclusive")
	for _, name := range []string{"data_sqlite_point_consumers_identity", "data_sqlite_consumer_completions_exact"} {
		execRemovalFixture(t, s, "DROP TRIGGER "+name+"; "+frozenRemovalSQL(t, "migration_v35.go", "CREATE TRIGGER "+name, "END;")+"END;")
	}
	restoreSQLiteConsumerUniqueFixture(t, s, "data_sqlite_point_consumers")
	restoreSQLiteConsumerUniqueFixture(t, s, "data_sqlite_consumer_completions")
	operations := frozenRemovalSQL(t, "migration_v36.go", "CREATE TABLE operations_v36", "`+dropsSchema")
	execRemovalFixture(t, s, operations)
	execRemovalFixture(t, s, "DELETE FROM transitions WHERE kind IN ('sqlite_retire','sqlite_retire_resolve'); UPDATE schema_version SET version=36; PRAGMA legacy_alter_table=OFF; PRAGMA foreign_keys=ON")
}

func frozenRemovalSQL(t *testing.T, file, start, end string) string {
	t.Helper()
	var raw []byte
	var err error
	switch file {
	case "migration_v35.go":
		raw, err = os.ReadFile("migration_v35.go")
	case "migration_v36.go":
		raw, err = os.ReadFile("migration_v36.go")
	default:
		t.Fatal("not a frozen migration fixture")
	}
	if err != nil {
		t.Fatal(err)
	}
	_, tail, ok := strings.Cut(string(raw), start)
	if !ok {
		t.Fatal("missing SQL start", file, start)
	}
	body, _, ok := strings.Cut(tail, end)
	if !ok {
		t.Fatal("missing SQL end", file, end)
	}
	return start + body
}

func execRemovalFixture(t *testing.T, s *Store, statement string) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), statement); err != nil {
		t.Fatal(statement, err)
	}
}

func restoreSQLiteConsumerUniqueFixture(t *testing.T, s *Store, table string) {
	t.Helper()
	var ddl string
	if err := s.db.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.QueryContext(t.Context(), "SELECT sql FROM sqlite_master WHERE type='trigger' AND tbl_name=? ORDER BY name", table)
	if err != nil {
		t.Fatal(err)
	}
	var triggers []string
	for rows.Next() {
		var statement string
		if err = rows.Scan(&statement); err != nil {
			t.Fatal(err)
		}
		triggers = append(triggers, statement)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	ddl = strings.Replace(ddl, table, table+"_fixture", 1)
	ddl = strings.Replace(ddl, "operation_id TEXT NOT NULL", "operation_id TEXT NOT NULL UNIQUE", 1)
	execRemovalFixture(t, s, ddl+"; INSERT INTO "+table+"_fixture SELECT * FROM "+table+"; DROP TABLE "+table+"; ALTER TABLE "+table+"_fixture RENAME TO "+table+";")
	for _, statement := range triggers {
		execRemovalFixture(t, s, statement)
	}
}
