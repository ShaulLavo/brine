//go:build linux && (amd64 || arm64)

package host

import (
	"errors"
	"os"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
)

func sqliteIdentityTemp(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

func sqliteIdentityOpen(t *testing.T, name string) *os.File {
	t.Helper()
	// #nosec G304 -- Test-selected owned fixture, or the fixed read-only procfs negative control.
	file, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func TestSQLiteChangeIdentityEnvironment(t *testing.T) {
	sqliteIdentityEnvironment(t, sqliteIdentityOpen(t, sqliteIdentityTemp(t)))
}

func TestSQLiteChangeIdentityUnsupportedEnvironment(t *testing.T) {
	file := sqliteIdentityOpen(t, "/proc/self")
	sqliteIdentityRefused(t, file)
	sqliteIdentityEnvironment(t, file)
}

func sqliteIdentityEnvironment(t *testing.T, file *os.File) {
	t.Helper()
	identity, err := sqliteChangeCaptureFileIdentity(file)
	if err != nil {
		if !errors.Is(err, errSQLiteStagingLimit) || identity != (data.SQLiteFileIdentity{}) {
			t.Fatalf("unsupported environment returned partial identity or unexpected error: %+v, %v", identity, err)
		}
		t.Log("environment refused without identity; successful capture is not qualified")
		return
	}
	if identity.Validate() != nil {
		t.Fatal("environment returned an invalid identity")
	}
}
