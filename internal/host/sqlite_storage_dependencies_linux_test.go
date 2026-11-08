//go:build linux

package host

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestSQLiteStorageFactsRejectMissingIncarnationDependency(t *testing.T) {
	r, desired, facts, _ := sqliteStorageHostFixture(t, false)
	if _, err := r.state.ReadSQLiteStorageHistory(t.Context(), r.database.DatabaseID); err != nil {
		t.Fatal("healthy qualified fixture", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(r.root, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF; DROP TRIGGER data_incarnations_no_DELETE; DELETE FROM data_incarnations WHERE id=?", r.database.IncarnationID)
	if err != nil {
		t.Fatal("remove only the required incarnation dependency", err)
	}
	_, historyErr := r.state.ReadSQLiteStorageHistory(t.Context(), r.database.DatabaseID)
	observed, collectErr := facts.Collect(t.Context(), desired)
	var integrity *store.IntegrityError
	if !errors.As(historyErr, &integrity) || errors.Is(historyErr, store.ErrNotFound) {
		t.Fatalf("present qualified history must not become absent: %v", historyErr)
	}
	if !errors.As(collectErr, &integrity) || observed.Status == target.KnownStatus {
		t.Fatalf("missing incarnation must not downgrade to known legacy facts: status=%s, error=%v", observed.Status, collectErr)
	}
}
