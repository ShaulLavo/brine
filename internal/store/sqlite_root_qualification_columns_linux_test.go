//go:build linux

package store

import (
	"errors"
	"github.com/ShaulLavo/brine/internal/data"
	"testing"
)

func sqliteRootDriftDatabaseNameColumn(t *testing.T, f sqliteRootStoreFixture) {
	t.Helper()
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER data_databases_no_UPDATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.ExecContext(t.Context(), "UPDATE data_databases SET name='another' WHERE id=?", f.receipt.DatabaseID); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteRootQualificationRejectsDatabaseNameColumnDrift(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	sqliteRootDriftDatabaseNameColumn(t, f)
	_, err := f.s.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID)
	var integrity *IntegrityError
	if !errors.As(err, &integrity) {
		t.Fatalf("qualification reader must refuse database name column/canonical drift with an integrity error, got %v", err)
	}
	_, err = f.s.ReadSQLiteAllocationQualification(t.Context(), f.receipt.DatabaseID)
	if !errors.As(err, &integrity) {
		t.Fatalf("allocation qualification selector must refuse database name column/canonical drift, got %v", err)
	}
}

func TestSQLiteRootQualificationRejectsDatabaseNameColumnDriftBeforeInsert(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	sqliteRootDriftDatabaseNameColumn(t, f)
	_, err := f.s.RecordSQLiteAllocationQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt, f.observation)
	var integrity *IntegrityError
	if !errors.As(err, &integrity) {
		t.Fatalf("qualification producer must refuse database name column/canonical drift with an integrity error, got %v", err)
	}
	var rows int
	err = f.s.db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM data_allocations WHERE database_id=?) +
		(SELECT COUNT(*) FROM data_sqlite_root_qualifications WHERE database_id=?)`, f.receipt.DatabaseID, f.receipt.DatabaseID).Scan(&rows)
	if err != nil || rows != 0 {
		t.Fatalf("invalid database name retained allocation or qualification rows: count=%d, error=%v", rows, err)
	}
}
