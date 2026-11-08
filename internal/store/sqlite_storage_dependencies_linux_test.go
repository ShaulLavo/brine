//go:build linux

package store

import (
	"errors"
	"testing"
)

func TestSQLiteStorageRejectsMissingIncarnationDependency(t *testing.T) {
	f, _, _ := sqliteStorageCommittedFixture(t)
	if _, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID); err != nil {
		t.Fatal("healthy qualified fixture", err)
	}
	_, err := f.s.db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF; DROP TRIGGER data_incarnations_no_DELETE; DELETE FROM data_incarnations WHERE id=?", f.receipt.IncarnationID)
	if err != nil {
		t.Fatal("remove only the required incarnation dependency", err)
	}
	_, err = f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID)
	var integrity *IntegrityError
	if !errors.As(err, &integrity) || errors.Is(err, ErrNotFound) {
		t.Fatalf("present database with missing incarnation must refuse as corruption, got %v", err)
	}
	var count int
	err = f.s.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM data_sqlite_root_qualifications WHERE database_id=?", f.receipt.DatabaseID).Scan(&count)
	if err != nil || count == 0 {
		t.Fatal("qualified history must remain present", count, err)
	}
}
