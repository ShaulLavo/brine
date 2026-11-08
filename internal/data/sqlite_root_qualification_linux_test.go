//go:build linux

package data

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func retainRootFixture(t *testing.T) *SQLiteRootHandle {
	t.Helper()
	h, err := RetainSQLiteRoot(t.Context(), privateRoot(t))
	if err != nil {
		t.Skip("temporary root filesystem unsupported")
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}
func TestSQLiteRootHeldProbeEffects(t *testing.T) {
	h := retainRootFixture(t)
	e, err := h.Probe(t.Context())
	if err != nil || !e.Admits(PersistentRoot(h.path), 1) {
		t.Fatal(e, err)
	}
	entries, err := os.ReadDir(h.path)
	if err != nil || len(entries) != 0 {
		t.Fatal("probe cleanup", err)
	}
}
func TestSQLiteRootHeldNamespaceReplacement(t *testing.T) {
	h := retainRootFixture(t)
	moved := h.path + "-retained"
	if err := os.Rename(h.path, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(moved) })
	if err := os.Mkdir(h.path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Probe(t.Context()); err == nil {
		t.Fatal("root replacement accepted")
	}
	entries, err := os.ReadDir(h.path)
	if err != nil || len(entries) != 0 {
		t.Fatal("replacement root changed", err)
	}
}
func TestSQLiteRootHeldCloseAndCancellation(t *testing.T) {
	h := retainRootFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.Recheck(t.Context()); err == nil {
		t.Fatal("released descriptor accepted")
	}
}
func TestSQLiteRootMappingHeldExchangeAndCleanup(t *testing.T) {
	h := retainRootFixture(t)
	p, err := h.NewMappingProbe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(p.Path(), "probe"), []byte("container"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = p.VerifyExchange(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(h.path)
	if err != nil || len(entries) != 0 {
		t.Fatal("mapping cleanup", err)
	}
}
func TestSQLiteRootMappingMemberReplacement(t *testing.T) {
	h := retainRootFixture(t)
	p, err := h.NewMappingProbe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(p.Path(), "probe")
	if err = os.Rename(old, old+"-owned"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(old, []byte("container"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = p.VerifyExchange(t.Context()); err == nil {
		t.Fatal("substituted probe member accepted")
	}
	if err = p.Close(); err == nil {
		t.Fatal("replacement cleanup authority accepted")
	}
	// The test, not production cleanup, owns its deliberate replacement names.
	if err = os.RemoveAll(p.Path()); err != nil {
		t.Fatal(err)
	}
}
func TestSQLiteRootMappingDirectoryReplacement(t *testing.T) {
	h := retainRootFixture(t)
	p, err := h.NewMappingProbe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	old := p.Path() + "-owned"
	if err = os.Rename(p.Path(), old); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(p.Path(), 0700); err != nil {
		t.Fatal(err)
	}
	if err = p.VerifyExchange(t.Context()); err == nil {
		t.Fatal("substituted mapping directory accepted")
	}
	if err = p.Close(); err == nil {
		t.Fatal("replacement directory cleanup accepted")
	}
	if err = os.RemoveAll(old); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(p.Path()); err != nil {
		t.Fatal(err)
	}
}
func TestSQLiteRootDirectoryChainReplacement(t *testing.T) {
	h := retainRootFixture(t)
	inc := AppIncarnationID("11111111111111111111111111111111")
	id := DatabaseID("22222222222222222222222222222222")
	relative, _ := RelativeDirectory(inc, id)
	b := SQLiteDatabaseBinding{Root: PersistentRoot(h.path), IncarnationID: inc, DatabaseID: id, RelativeDirectory: relative}
	if _, err := PrepareDirectory(b); err != nil {
		t.Fatal(err)
	}
	d, err := h.RetainDirectory(b)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	path := filepath.Join(h.path, "apps")
	if err = os.Rename(path, path+"-owned"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err = d.Recheck(t.Context()); err == nil {
		t.Fatal("managed ancestor replacement accepted")
	}
}

func TestSQLiteRootLockRejectsReplacedProbeName(t *testing.T) {
	h := retainRootFixture(t)
	name, err := sqliteRootProbeName(".brine-probe-")
	if err != nil {
		t.Fatal(err)
	}
	file, err := sqliteRootOpenProbe(h.file, name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	old := filepath.Join(h.path, name)
	if err = os.Rename(old, old+"-owned"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(old, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = sqliteRootProbeLock(h.file, name, file); err == nil {
		t.Fatal("lock proof came from another inode")
	}
	if err = sqliteRootRemoveFile(h.file, name, file); err == nil {
		t.Fatal("replacement cleanup accepted")
	}
}
func TestSQLiteRootDirectoryReleasedDescriptor(t *testing.T) {
	h := retainRootFixture(t)
	inc := AppIncarnationID("11111111111111111111111111111111")
	id := DatabaseID("22222222222222222222222222222222")
	relative, _ := RelativeDirectory(inc, id)
	b := SQLiteDatabaseBinding{Root: PersistentRoot(h.path), IncarnationID: inc, DatabaseID: id, RelativeDirectory: relative}
	if _, err := PrepareDirectory(b); err != nil {
		t.Fatal(err)
	}
	d, err := h.RetainDirectory(b)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	if err = d.Recheck(t.Context()); err == nil {
		t.Fatal("released managed descriptor accepted")
	}
}

func sqliteRootAllocationBinding(h *SQLiteRootHandle) SQLiteDatabaseBinding {
	inc := AppIncarnationID("11111111111111111111111111111111")
	id := DatabaseID("22222222222222222222222222222222")
	relative, _ := RelativeDirectory(inc, id)
	return SQLiteDatabaseBinding{Root: PersistentRoot(h.path), IncarnationID: inc, DatabaseID: id, RelativeDirectory: relative}
}
func TestSQLiteRootHeldAllocationCapture(t *testing.T) {
	h := retainRootFixture(t)
	b := sqliteRootAllocationBinding(h)
	d, err := h.PrepareDirectory(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	receipt, err := d.CaptureAllocation(t.Context(), b)
	if err != nil || receipt.DirectoryInode != d.Location().Inode || receipt.RootInode != h.Location().Inode {
		t.Fatal(receipt, err)
	}
	if err = os.WriteFile(filepath.Join(h.path, b.RelativeDirectory, "writer"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = d.CaptureAllocation(t.Context(), b); err == nil {
		t.Fatal("nonempty directory allocated")
	}
}
func TestSQLiteRootHeldAllocationRefusesSymlinkAndCancellation(t *testing.T) {
	h := retainRootFixture(t)
	b := sqliteRootAllocationBinding(h)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.PrepareDirectory(ctx, b); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(h.path, "other"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(h.path, "apps")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.PrepareDirectory(t.Context(), b); err == nil {
		t.Fatal("symlink allocation accepted")
	}
	entries, err := os.ReadDir(filepath.Join(h.path, "other"))
	if err != nil || len(entries) != 0 {
		t.Fatal("symlink destination changed", err)
	}
}
