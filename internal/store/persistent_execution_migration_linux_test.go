//go:build linux

package store

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
)

func removePersistentExecutionSchema(t *testing.T, s *Store) {
	t.Helper()
	var resolvers int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM data_sqlite_root_qualifications WHERE source_operation_id IS NOT NULL").Scan(&resolvers); err != nil || resolvers != 0 {
		t.Fatal("fixture is not representable by v40", err)
	}
	raw, err := os.ReadFile("migration_v39.go")
	if err != nil {
		t.Fatal(err)
	}
	trigger := strings.Split(strings.Split(string(raw), "CREATE TRIGGER data_sqlite_root_qualifications_exact")[1], "UPDATE schema_version")[0]
	// #nosec G202 -- Test-only DDL comes from this repository's frozen v39 migration, not external input.
	sql := "DROP TRIGGER data_sqlite_root_qualifications_exact; ALTER TABLE data_sqlite_root_qualifications DROP COLUMN source_operation_id; CREATE TRIGGER data_sqlite_root_qualifications_exact" + trigger
	if _, err = s.db.ExecContext(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

func TestPersistentExecutionMigrationPreservesOrdinaryBytes(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	q := f.record(t)
	before, err := q.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	removePersistentExecutionSchema(t, f.s)
	if _, err = f.s.db.ExecContext(t.Context(), "UPDATE schema_version SET version=40"); err != nil {
		t.Fatal(err)
	}
	if err = f.s.migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	after, err := f.s.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := after.CanonicalBytes()
	if err != nil || !bytes.Equal(before, raw) {
		t.Fatal("migration rewrote ordinary bytes", err)
	}
	var source any
	if err = f.s.db.QueryRowContext(t.Context(), "SELECT source_operation_id FROM data_sqlite_root_qualifications").Scan(&source); err != nil || source != nil {
		t.Fatal("ordinary provenance backfilled", err)
	}
	for _, sql := range []string{"UPDATE data_sqlite_root_qualifications SET source_operation_id=operation_id", "DELETE FROM data_sqlite_root_qualifications"} {
		if _, err = f.s.db.ExecContext(t.Context(), sql); err == nil {
			t.Fatal("immutable row changed")
		}
	}
	if _, err = data.DecodeSQLiteRootQualification(append(raw, bytes.Repeat([]byte(" "), data.SQLiteRootQualificationLimit)...)); err == nil {
		t.Fatal("oversized decode")
	}
}

func TestPersistentExecutionRawQualificationSourceControls(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	q := persistentFreshQualification(t, f, p, o, r)
	another := persistentDeploy(t, f.s, p, "raw-ordinary")
	persistentState(t, f.s, another.ID, ops.Preflight, ops.Preparing)
	q.OperationID = another.ID
	raw, err := q.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO data_sqlite_root_qualifications(operation_id,database_id,plan_id,allocation_sha256,sha256,canonical,source_operation_id) VALUES(?,?,?,?,?,?,?)`
	if _, err = f.s.db.ExecContext(t.Context(), insert, q.OperationID, q.DatabaseID, q.PlanID, q.AllocationSHA256, sqliteHash(raw), raw, o.ID); err == nil {
		t.Fatal("ordinary producer accepted resolver provenance")
	}
	if _, err = f.s.db.ExecContext(t.Context(), insert, q.OperationID, q.DatabaseID, q.PlanID, q.AllocationSHA256, sqliteHash(raw), raw, nil); err == nil {
		t.Fatal("column/canonical source mismatch accepted")
	}
	q.SourceOperationID = ""
	q.App = strings.Repeat("a", data.SQLiteRootQualificationLimit)
	if _, err = q.CanonicalBytes(); err == nil {
		t.Fatal("oversized resolver representation encoded")
	}
}
