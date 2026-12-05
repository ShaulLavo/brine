//go:build linux

package admission

import (
	"context"
	"errors"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

type Lease struct {
	file *os.File
	once sync.Once
	err  error
}

// File is the lease's open description, for handing to a child process that
// must hold the same lease.
func (l *Lease) File() *os.File { return l.file }

func (l *Lease) Close() error {
	l.once.Do(func() { l.err = l.file.Close() })
	return l.err
}

func (d *Directory) Acquire(ctx context.Context) (_ *Lease, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := d.openFile("lock")
	if err != nil {
		return nil, err
	}
	lease := &Lease{file: f}
	defer func() {
		if err != nil {
			err = errors.Join(err, lease.Close())
		}
	}()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrClosed
		}
		return nil, unavailable(err)
	}
	if err := d.checkFile(f, "lock"); err != nil {
		return nil, err
	}
	state, err := d.Read(ctx)
	if err != nil {
		return nil, err
	}
	if !state.Open {
		return nil, ErrClosed
	}
	return lease, nil
}

// AcquireExclusive takes a non-blocking exclusive flock on the admission lock.
// It fails with ErrClosed while any admitted reader or worker holds a shared lease,
// and blocks new shared leases until the returned lease is closed.
func (d *Directory) AcquireExclusive(ctx context.Context) (_ *Lease, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := d.openFile("lock")
	if err != nil {
		return nil, err
	}
	lease := &Lease{file: f}
	defer func() {
		if err != nil {
			err = errors.Join(err, lease.Close())
		}
	}()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrClosed
		}
		return nil, unavailable(err)
	}
	if err := d.checkFile(f, "lock"); err != nil {
		return nil, err
	}
	return lease, nil
}

// HoldsExclusive checks that fd is an open description of this directory's
// lock file and that, when it returns nil, that description holds the
// exclusive admission lease. A child handed its parent's locked descriptor
// shares that description, so the lease covers both until the last copy
// closes. It fails with ErrNotHeld for a different file, when nothing holds
// the lease, and for a description that does not hold it while another one
// does. It cannot prove the description held the lease before the call: if
// another holder exits between its two checks, the final request takes the
// lease for fd. Callers rely only on holding it from the return on.
func (d *Directory) HoldsExclusive(ctx context.Context, fd int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var handed, lock unix.Stat_t
	if err := unix.Fstat(fd, &handed); err != nil {
		return errors.Join(ErrNotHeld, err)
	}
	probe, err := d.openFile("lock")
	if err != nil {
		return err
	}
	defer func() { _ = probe.Close() }()
	if err := unix.Fstat(int(probe.Fd()), &lock); err != nil {
		return unavailable(err)
	}
	if handed.Dev != lock.Dev || handed.Ino != lock.Ino {
		return ErrNotHeld
	}
	// A fresh description is refused even a shared lock only while some
	// description holds the exclusive one.
	err = unix.Flock(int(probe.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if err == nil {
		return ErrNotHeld
	}
	if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
		return unavailable(err)
	}
	// Re-requesting the exclusive lock on the holding description is a no-op;
	// any other description is refused.
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.Join(ErrNotHeld, err)
	}
	return nil
}
