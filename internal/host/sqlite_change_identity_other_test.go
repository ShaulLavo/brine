//go:build !linux || (!amd64 && !arm64)

package host

import (
	"errors"
	"os"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
)

func TestSQLiteChangeIdentityUnsupportedPlatform(t *testing.T) {
	identity, err := sqliteChangeCaptureFileIdentity(nil)
	if !errors.Is(err, errSQLiteStagingLimit) || identity != (data.SQLiteFileIdentity{}) {
		t.Fatal("unsupported platform accepted a nil descriptor", identity, err)
	}
	// #nosec G304 -- This test owns the temporary directory.
	file, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	identity, err = sqliteChangeCaptureFileIdentity(file)
	if !errors.Is(err, errSQLiteStagingLimit) || identity != (data.SQLiteFileIdentity{}) {
		t.Fatal("unsupported platform accepted a descriptor", identity, err)
	}
}
