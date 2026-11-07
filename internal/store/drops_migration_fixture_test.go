package store

import (
	"os"
	"strings"
	"testing"
)

func makeExactV35DropFixture(t *testing.T, s *Store) {
	t.Helper()
	makeExactV36RemovalFixture(t, s)
	requireNoDropMetadataForRewind(t, s)
	// Rebuild the operations CHECK from the frozen migration itself, not by
	// relabeling the candidate schema. Every U5 object is removed from this fixture.
	source, err := os.ReadFile("migration_v35.go")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(source), "`")
	if !ok {
		t.Fatal("missing v35 SQL")
	}
	ddl, _, ok := strings.Cut(rest, "CREATE TABLE data_sqlite_task_inputs")
	if !ok {
		t.Fatal("missing v35 table boundary")
	}
	statements := []string{`PRAGMA foreign_keys=OFF;
 DROP TABLE drop_gateway_configs; DROP TABLE drop_materialized_usage; DROP TABLE drop_reaps; DROP TABLE drop_disposals; DROP TABLE drop_effects; DROP TABLE drop_seals; DROP TABLE drop_chunks; DROP TABLE drop_upload_files; DROP TABLE drop_gateway_heads; DROP TABLE drop_grants; DROP TABLE drop_reservations;
 DROP TABLE drop_names; DROP TABLE drop_incarnations; DROP TABLE drop_uploads;
 DROP TABLE drop_attempts; DROP TABLE drop_plans;
 DELETE FROM transitions WHERE kind IN ('drop_upload_prepare','drop_apply','drop_resolve');
 PRAGMA legacy_alter_table=ON;`, ddl, `PRAGMA legacy_alter_table=OFF;
 UPDATE schema_version SET version=35; PRAGMA foreign_keys=ON;`}
	for _, statement := range statements {
		if _, err := s.db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
}

func requireNoDropMetadataForRewind(t *testing.T, s *Store) {
	t.Helper()
	var count int
	err := s.db.QueryRowContext(t.Context(), `SELECT
 (SELECT count(*) FROM drop_gateway_configs)+(SELECT count(*) FROM drop_gateway_heads)+(SELECT count(*) FROM drop_grants)+
 (SELECT count(*) FROM drop_reservations)+(SELECT count(*) FROM drop_names)+
 (SELECT count(*) FROM drop_incarnations)+(SELECT count(*) FROM drop_uploads)+
 (SELECT count(*) FROM drop_attempts)+(SELECT count(*) FROM drop_plans)+
 (SELECT count(*) FROM operations WHERE kind IN ('drop_upload_prepare','drop_apply','drop_resolve'))`).Scan(&count)
	if err != nil || count != 0 {
		t.Fatal("cannot rewind a fixture containing drop state", count, err)
	}
}
