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
