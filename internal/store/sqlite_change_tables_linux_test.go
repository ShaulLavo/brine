package store

import (
	"strings"
	"testing"
)

func TestSQLiteChangeMigrationTablesAndFrozenHistory(t *testing.T) {
	s := openTest(t)
	var version int
	if err := s.db.QueryRowContext(t.Context(), "SELECT version FROM schema_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatal(version, err)
	}
	for _, table := range sqliteChangeTables {
		checkChangeTableImmutable(t, s, table)
	}
	var triggers string
	if err := s.db.QueryRowContext(t.Context(), "SELECT group_concat(name,',') FROM (SELECT name FROM sqlite_master WHERE type='trigger' AND tbl_name='operations' ORDER BY name)").Scan(&triggers); err != nil || !strings.Contains(triggers, "cdn_reserved_app") || !strings.Contains(triggers, "legal_transition") {
		t.Fatal(triggers, err)
	}
	var count int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_foreign_key_check").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
func checkChangeTableImmutable(t *testing.T, s *Store, table string) {
	t.Helper()
	var count int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE type='trigger' AND tbl_name=? AND name IN (?,?)", table, table+"_no_update", table+"_no_delete").Scan(&count); err != nil || count != 2 {
		t.Fatal(table, count, err)
	}
}
