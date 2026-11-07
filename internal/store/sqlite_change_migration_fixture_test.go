package store

import (
	"strings"
	"testing"
)

func makeExactV37ChangeFixture(t *testing.T, s *Store) {
	t.Helper()
	var exists, count int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='data_sqlite_change_plans'").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists == 0 {
		return
	}
	if err := s.db.QueryRowContext(t.Context(), "SELECT (SELECT count(*) FROM data_sqlite_change_plans)+(SELECT count(*) FROM operations WHERE kind IN ('sqlite_migrate','sqlite_change_resolve'))").Scan(&count); err != nil || count != 0 {
		t.Fatal("cannot rewind SQLite change state", count, err)
	}
	rows, err := s.db.QueryContext(t.Context(), "SELECT name FROM sqlite_master WHERE type='trigger' AND name GLOB 'data_sqlite_change_*' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var triggers []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		triggers = append(triggers, name)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	execRemovalFixture(t, s, "PRAGMA foreign_keys=OFF; PRAGMA legacy_alter_table=ON;")
	for _, name := range triggers {
		execRemovalFixture(t, s, "DROP TRIGGER "+name)
	}
	for _, table := range sqliteChangeTables {
		execRemovalFixture(t, s, "DROP TABLE "+table)
	}
	for _, name := range []string{"data_sqlite_point_consumers_identity", "data_sqlite_consumer_completions_exact", "data_sqlite_preparations_fence"} {
		sql := frozenRemovalSQL(t, "migration_v35.go", "CREATE TRIGGER "+name, "END;") + "END;"
		execRemovalFixture(t, s, "DROP TRIGGER "+name+"; "+sql)
	}
	operations := frozenRemovalSQL(t, "migration_v37.go", "CREATE TABLE operations_v37", "\n\n`)")
	execRemovalFixture(t, s, operations)
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = extendSQLiteConsumerTrigger(t.Context(), tx, "data_sqlite_point_consumers_identity", sqliteArchiveConsumerSQL); err != nil {
		t.Fatal(err)
	}
	if err = extendSQLiteConsumerTrigger(t.Context(), tx, "data_sqlite_consumer_completions_exact", sqliteArchiveCompletionSQL); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	execRemovalFixture(t, s, "DELETE FROM transitions WHERE kind IN ('sqlite_migrate','sqlite_change_resolve'); UPDATE schema_version SET version=37; PRAGMA legacy_alter_table=OFF; PRAGMA foreign_keys=ON;")
	var ddl string
	if err = s.db.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_master WHERE name='operations'").Scan(&ddl); err != nil || strings.Contains(ddl, "sqlite_migrate") {
		t.Fatal("not exact v37", err)
	}
}
