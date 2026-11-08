//go:build linux && (amd64 || arm64) && brine_sqlite_identity_qualification

package host

import (
	"os"
	"reflect"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestSQLiteStorageActualReadOnlyFacts(t *testing.T) {
	requireSQLiteStorageMetadata(t)
	r, d, f, _ := sqliteStorageHostFixture(t, true)
	before, err := r.state.ReadSQLiteStorageHistory(t.Context(), r.database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	f.InspectSQLiteStorage = nil // Exercise the production held RO metadata inspector.
	facts, err := f.Collect(t.Context(), d)
	if err != nil || facts.Status != target.KnownStatus || facts.Value == nil {
		t.Fatal("required actual facts unavailable", facts.Status, err)
	}
	fact := (*facts.Value)[0]
	if fact.Storage == nil || fact.Storage.AdmitRoot(r.database.Root, 0) != nil || fact.Storage.AdmitMapping(*d.Runtime) != nil || !reflect.DeepEqual(before, fact.Storage.History) {
		t.Fatal("actual comparison lost protected history")
	}
	entries, err := os.ReadDir(string(r.database.Root))
	if err != nil || len(entries) != 1 || entries[0].Name() != "apps" {
		t.Fatal("read-only inspector left artifacts", err)
	}
	t.Log("actual local UUID/handle RO inspection passed; mapping exchange was scripted")
}

// The explicit qualification test must fail, not skip, on unsupported metadata.
func requireSQLiteStorageMetadata(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	} //nolint:gosec // Private directory requires traversal permission.
	held, err := data.RetainSQLiteRoot(t.Context(), root)
	if err != nil {
		t.Fatal("required actual root unavailable", err)
	}
	_, identityErr := sqliteChangeCaptureFileIdentity(held.File())
	closeErr := held.Close()
	if identityErr != nil || closeErr != nil {
		t.Fatal("required actual metadata unavailable", identityErr, closeErr)
	}
}
