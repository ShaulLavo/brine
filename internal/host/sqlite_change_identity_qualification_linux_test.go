//go:build linux && (amd64 || arm64) && brine_sqlite_identity_qualification

package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"golang.org/x/sys/unix"
)

func TestSQLiteChangeIdentityActual(t *testing.T) {
	dir := sqliteIdentityTemp(t)
	name := filepath.Join(dir, "original")
	if err := os.WriteFile(name, []byte("owned identity fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	first := sqliteIdentityCapture(t, sqliteIdentityOpen(t, name))
	parent := sqliteIdentityCapture(t, sqliteIdentityOpen(t, dir))
	if first == parent {
		t.Fatal("different live file and directory share a key")
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if first == sqliteIdentityCapture(t, sqliteIdentityOpen(t, other)) {
		t.Fatal("different live files share a key")
	}
	renamed := filepath.Join(dir, "renamed")
	if err := os.Rename(name, renamed); err != nil {
		t.Fatal(err)
	}
	if first != sqliteIdentityCapture(t, sqliteIdentityOpen(t, renamed)) {
		t.Fatal("rename changed object identity")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	t.Logf("actual filesystem magic=%#x profile=%s handle_type=%#x handle_bytes=%d; file and directory captured, distinct objects differ, same-object rename stable", fs.Type, first.Profile, first.HandleType, len(first.HandleHex)/2)
}

func sqliteIdentityCapture(t *testing.T, file *os.File) data.SQLiteFileIdentity {
	t.Helper()
	identity, err := sqliteChangeCaptureFileIdentity(file)
	if err != nil {
		t.Fatalf("required actual descriptor capture unsupported: %v", err)
	}
	if err := identity.Validate(); err != nil {
		t.Fatal(err)
	}
	return identity
}

func TestSQLiteChangeIdentityActualControlExcludesClose(t *testing.T) {
	sqliteIdentityControlExcludesClose(t, sqliteIdentityCaptureFD)
}

func sqliteIdentityCaptureFD(fd int) error {
	_, err := sqliteChangeFileIdentity(fd)
	return err
}
