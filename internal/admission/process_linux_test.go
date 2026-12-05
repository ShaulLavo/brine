//go:build linux

package admission

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLeaseDrainsOnlyOnClose(t *testing.T) {
	d, path := fixture(t)
	lease, err := d.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	lock, err := d.openFile("lock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	flags, err := unix.FcntlInt(lease.file.Fd(), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("lease descriptor flags %d: %v", flags, err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("exclusive drain did not wait for admitted reader: %v", err)
	}

	closed, err := Encode(State{Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, "closed.json", closed)
	if err := os.Rename(filepath.Join(path, "closed.json"), filepath.Join(path, "state.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Acquire(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed admission returned %v", err)
	}
	mustClose(t, lease)
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	assertOpen(t, d, false)
}

func TestAcquireExclusiveRefusesWhileReaderHoldsLease(t *testing.T) {
	d, _ := fixture(t)
	reader, err := d.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if exclusive, err := d.AcquireExclusive(t.Context()); exclusive != nil || !errors.Is(err, ErrClosed) {
		if exclusive != nil {
			_ = exclusive.Close()
		}
		t.Fatalf("AcquireExclusive succeeded while reader held lease: %v %v", exclusive, err)
	}
	mustClose(t, reader)
	exclusive, err := d.AcquireExclusive(t.Context())
	if err != nil {
		t.Fatalf("AcquireExclusive failed after reader closed: %v", err)
	}
	t.Cleanup(func() { _ = exclusive.Close() })
	if blocked, err := d.Acquire(t.Context()); blocked != nil || !errors.Is(err, ErrClosed) {
		if blocked != nil {
			_ = blocked.Close()
		}
		t.Fatalf("shared Acquire succeeded while exclusive lease was held: %v %v", blocked, err)
	}
	mustClose(t, exclusive)
	reopened, err := d.Acquire(t.Context())
	if err != nil {
		t.Fatalf("shared Acquire failed after exclusive lease closed: %v", err)
	}
	mustClose(t, reopened)
}

func TestHoldsExclusiveAcceptsOnlyTheHoldingDescription(t *testing.T) {
	d, _ := fixture(t)
	if err := d.HoldsExclusive(t.Context(), int(d.dir.Fd())); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("directory descriptor accepted: %v", err)
	}
	unheld, err := d.openFile("lock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unheld.Close() })
	if err := d.HoldsExclusive(t.Context(), int(unheld.Fd())); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("lock file accepted with nothing held: %v", err)
	}
	lease, err := d.AcquireExclusive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	if err := d.HoldsExclusive(t.Context(), int(unheld.Fd())); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("another description accepted while the lease is held: %v", err)
	}
	// A child inherits a duplicate of the parent's description.
	inherited, err := unix.Dup(int(lease.file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(inherited) })
	if err := d.HoldsExclusive(t.Context(), inherited); err != nil {
		t.Fatalf("inherited holding description refused: %v", err)
	}
	other, err := os.Create(filepath.Join(t.TempDir(), "lock")) // #nosec G304 -- Private test directory.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := d.HoldsExclusive(t.Context(), int(other.Fd())); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("exclusive lock on another file accepted: %v", err)
	}
}

func TestHoldsExclusiveRefusesSharedLease(t *testing.T) {
	d, _ := fixture(t)
	reader, err := d.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if err := d.HoldsExclusive(t.Context(), int(reader.file.Fd())); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("shared lease accepted as exclusive: %v", err)
	}
}
