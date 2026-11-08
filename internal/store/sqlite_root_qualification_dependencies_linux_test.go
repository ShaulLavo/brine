//go:build linux

package store

import (
	"errors"
	"testing"
)

func TestSQLiteRootQualificationPresentMissingProducerIsNotAbsent(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	if _, err := f.s.db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF; DELETE FROM operations WHERE id=?", f.operation.ID); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID)
	var integrity *IntegrityError
	if !errors.As(err, &integrity) || errors.Is(err, ErrNotFound) {
		t.Fatalf("present qualification with missing producer must not allow absence fallback: %v", err)
	}
}
