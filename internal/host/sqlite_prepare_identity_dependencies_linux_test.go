//go:build linux

package host

import (
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/store"
)

func TestSQLitePreparationIdentityMissingDependency(t *testing.T) {
	for _, dependency := range []string{"release", "qualification", "preparation", "task", "input", "point", "receipt", "allocation", "fence"} {
		t.Run(dependency, func(t *testing.T) { testPreparationIdentityMissingDependency(t, dependency) })
	}
}

func testPreparationIdentityMissingDependency(t *testing.T, dependency string) {
	t.Helper()
	r := sqlitePreparationIdentityRig(t)
	_, receipt := r.prepare(t.Context(), "")
	if receipt == nil {
		t.Fatal("genuine preparation failed")
	}
	association, err := r.state.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID)
	if err != nil {
		t.Fatal("healthy association", err)
	}
	db := preparationIdentityDatabase(t, r)
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatal(err)
	}
	trigger, query, key := preparationIdentityDependencySQL(dependency, association)
	if trigger != "" {
		if _, err = db.ExecContext(t.Context(), trigger); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := db.ExecContext(t.Context(), query, key)
	if err != nil {
		t.Fatal("remove exact dependency", err)
	}
	count, err := removed.RowsAffected()
	if err != nil || count != 1 {
		t.Fatal("fixture deletion", count, err)
	}
	var retained int
	if err = db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM data_sqlite_preparation_identities WHERE preparation_id=?", receipt.PreparationID).Scan(&retained); err != nil || retained != 1 {
		t.Fatal("association must remain present", retained, err)
	}
	_, err = r.state.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID)
	var integrity *store.IntegrityError
	if !errors.As(err, &integrity) || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing %s must be integrity failure without absence fallback, got %v", dependency, err)
	}
}

func preparationIdentityDependencySQL(dependency string, a sqliteprep.SourceIdentity) (string, string, any) {
	switch dependency {
	case "release":
		return "DROP TRIGGER releases_no_delete", "DELETE FROM releases WHERE id=?", a.ReleaseID
	case "qualification":
		return "DROP TRIGGER data_sqlite_root_qualifications_no_delete", "DELETE FROM data_sqlite_root_qualifications WHERE operation_id=?", a.ReleaseID
	case "preparation":
		return "DROP TRIGGER data_sqlite_preparations_no_delete", "DELETE FROM data_sqlite_preparations WHERE id=?", a.PreparationID
	case "task":
		return "", "DELETE FROM operations WHERE id=?", a.OperationID
	case "input":
		return "DROP TRIGGER data_sqlite_task_inputs_no_delete", "DELETE FROM data_sqlite_task_inputs WHERE id=(SELECT secret_ref FROM operations WHERE id=?)", a.OperationID
	case "point":
		return "DROP TRIGGER data_sqlite_prepared_points_no_delete", "DELETE FROM data_sqlite_prepared_points WHERE preparation_id=?", a.PreparationID
	case "receipt":
		return "DROP TRIGGER operation_outcomes_no_delete", "DELETE FROM operation_outcomes WHERE operation_id=?", a.OperationID
	case "allocation":
		return "DROP TRIGGER data_allocations_no_delete", "DELETE FROM data_allocations WHERE database_id=?", a.DatabaseID
	default:
		return "DROP TRIGGER data_fence_no_delete", "DELETE FROM data_fences WHERE id=(SELECT fence_id FROM data_sqlite_preparations WHERE id=?)", a.PreparationID
	}
}
