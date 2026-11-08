//go:build linux && (amd64 || arm64) && brine_sqlite_identity_qualification

package host

import (
	"github.com/ShaulLavo/brine/internal/data"
	"os"
	"testing"
)

func TestSQLiteRootQualificationActualConnectedAllocation(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	} //nolint:gosec // Private directory requires execute permission for traversal.
	held, err := data.RetainSQLiteRoot(t.Context(), root)
	if err != nil {
		t.Fatal("required actual temporary root unavailable", err)
	}
	if _, err = sqliteChangeCaptureFileIdentity(held.File()); err != nil {
		_ = held.Close()
		t.Fatal("required actual metadata unsupported", err)
	}
	if err = held.Close(); err != nil {
		t.Fatal(err)
	}
	testSQLiteRootConnectedAllocation(t, true)
}

func TestPersistentExecutionActualResolverProbeCommit(t *testing.T) {
	testPersistentResolverProbeCommit(t, true)
}
