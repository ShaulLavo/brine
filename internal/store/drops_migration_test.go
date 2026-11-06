//go:build linux

package store

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
)

func TestDropMigrationPreservesGenuineV35Rows(t *testing.T) {
	// This fixture uses production SQLite preparation persistence and completion.
	// Its physical host is fake; the rows, joins, outcomes and migration are real.
	fx := newPrepFixture(t)
	fx.prepared(strings.Repeat("8", 32))
	secret, _, err := fx.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.SecretSet, App: fx.app, SecretRef: "another-token"}, "operator", "legacy-secret")
	if err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT * FROM operations ORDER BY id", "SELECT * FROM events ORDER BY operation_id,seq", "SELECT * FROM operation_outcomes ORDER BY operation_id",
		"SELECT * FROM releases ORDER BY app,id", "SELECT * FROM release_heads ORDER BY app",
		"SELECT * FROM data_sqlite_task_inputs ORDER BY id", "SELECT * FROM data_sqlite_preparations ORDER BY id",
		"SELECT * FROM data_sqlite_preparation_events ORDER BY preparation_id,seq", "SELECT * FROM data_sqlite_prepared_points ORDER BY preparation_id",
		"SELECT * FROM data_fences ORDER BY id", "SELECT * FROM data_replica_bindings ORDER BY id",
	}
	before := dropRowsFingerprint(t, fx.s, queries)
	makeExactV35DropFixture(t, fx.s)
	if after := dropRowsFingerprint(t, fx.s, queries); after != before {
		t.Fatal("fixture reconstruction changed genuine prior rows")
	}
	dir := fx.s.dir
	if err = fx.s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if after := dropRowsFingerprint(t, s, queries); after != before {
		t.Fatal("v36 changed preexisting durable rows")
	}
	var version int
	if err = s.db.QueryRowContext(t.Context(), "SELECT version FROM schema_version").Scan(&version); err != nil || version != 36 {
		t.Fatal(version, err)
	}
	if _, err = s.GetOperation(t.Context(), secret.ID); err != nil {
		t.Fatal(err)
	}
	var broken int
	if err = s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_foreign_key_check").Scan(&broken); err != nil || broken != 0 {
		t.Fatal(broken, err)
	}
}

func makeExactV35DropFixture(t *testing.T, s *Store) {
	t.Helper()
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
	_, err = s.db.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF;
 DROP TABLE drop_gateway_heads; DROP TABLE drop_grants; DROP TABLE drop_reservations;
 DROP TABLE drop_names; DROP TABLE drop_incarnations; DROP TABLE drop_uploads;
 DROP TABLE drop_attempts; DROP TABLE drop_plans;
 PRAGMA legacy_alter_table=ON;`+ddl+`PRAGMA legacy_alter_table=OFF;
 UPDATE schema_version SET version=35; PRAGMA foreign_keys=ON;`)
	if err != nil {
		t.Fatal(err)
	}
}

func dropRowsFingerprint(t *testing.T, s *Store, queries []string) string {
	t.Helper()
	var all []byte
	for _, query := range queries {
		all = append(all, dropQueryBytes(t, s, query)...)
	}
	return digest(all)
}

func dropQueryBytes(t *testing.T, s *Store, query string) []byte {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var result []byte
	for rows.Next() {
		result = append(result, dropRowBytes(t, rows, len(cols))...)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func dropRowBytes(t *testing.T, rows interface{ Scan(...any) error }, count int) []byte {
	t.Helper()
	values := make([]any, count)
	refs := make([]any, count)
	for i := range refs {
		refs[i] = &values[i]
	}
	if err := rows.Scan(refs...); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
