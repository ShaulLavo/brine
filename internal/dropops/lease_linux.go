//go:build linux

package dropops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ShaulLavo/brine/internal/jobs"
	"golang.org/x/sys/unix"
)

// lease files are in control state, outside payload cleanup. Opening checks every
// ancestor through openat2, ownership, private mode and single-link identity.
func lease(ctx context.Context, dir, id, kind string, wait bool) (*os.File, error) {
	if !jobs.ValidID(id) {
		return nil, refuse()
	}
	root, err := openAbsolute(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	rootID, err := identity(root)
	if err != nil || int64(rootID.UID) != int64(os.Geteuid()) || rootID.Mode != unix.S_IFDIR|0700 {
		return nil, refuse()
	}
	if err = unix.Mkdirat(int(root.Fd()), "drop-locks", 0700); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, err
	}
	lockdir, err := unix.Openat2(int(root.Fd()), "drop-locks", &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return nil, err
	}
	directory := os.NewFile(uintptr(lockdir), "drop-locks")
	dirID, err := identity(directory)
	_ = directory.Close()
	if err != nil || int64(dirID.UID) != int64(os.Geteuid()) || dirID.Mode != unix.S_IFDIR|0700 {
		return nil, refuse()
	}
	fd, err := unix.Openat2(int(root.Fd()), filepath.Join("drop-locks", id+"."+kind), &unix.OpenHow{Flags: unix.O_RDWR | unix.O_CREAT | unix.O_CLOEXEC | unix.O_NOFOLLOW, Mode: 0600, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "drop-lease")
	got, err := identity(file)
	if err != nil || int64(got.UID) != int64(os.Geteuid()) || got.Mode != unix.S_IFREG|0600 || got.Links != 1 {
		_ = file.Close()
		return nil, refuse()
	}
	err = flock(ctx, file, wait)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
func flock(ctx context.Context, f *os.File, wait bool) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !wait || !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func workerAlive(ctx context.Context, dir, id string) error {
	held, err := lease(ctx, dir, id, "worker", false)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil
	}
	if held != nil {
		_ = held.Close()
	}
	return refuse()
}
