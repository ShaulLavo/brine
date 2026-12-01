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
