//go:build linux

package data

import (
	"context"
	"errors"
	"math"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// InspectRoot is read-only. ProbeRoot supplies affirmative locking/rename
// evidence separately; inventory inspection alone cannot invent those proofs.
func InspectRoot(root string) (RootEvidence, error) {
	var e RootEvidence
	e.Root = PersistentRoot(root)
	e.ObservedAt = time.Now().UTC()
	if !ValidRoot(root) {
		return e, ErrInvalid
	}
	if err := verifyRootAncestors(root); err != nil {
		return e, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return e, err
	}
	if !info.IsDir() || !owned(info) || info.Mode().Perm() != 0700 {
		return e, ErrInvalid
	}
	var stat unix.Stat_t
	if err = unix.Lstat(root, &stat); err != nil {
		return e, err
	}
	e.Device = uint64(stat.Dev)
	e.Inode = stat.Ino
	var fs unix.Statfs_t
	if err = unix.Statfs(root, &fs); err != nil {
		return e, err
	}
	return sqliteRootFilesystemEvidence(e, fs)
}

func sqliteRootFilesystemEvidence(e RootEvidence, fs unix.Statfs_t) (RootEvidence, error) {
	switch fs.Type {
	case unix.EXT4_SUPER_MAGIC:
		e.Filesystem = "ext4"
	case unix.XFS_SUPER_MAGIC:
		e.Filesystem = "xfs"
	case unix.BTRFS_SUPER_MAGIC:
		e.Filesystem = "btrfs"
	default:
		return e, ErrInvalid
	}
	if fs.Bsize <= 0 || fs.Bavail > math.MaxUint64/uint64(fs.Bsize) {
		return e, ErrInvalid
	}
	e.FreeBytes = fs.Bavail * uint64(fs.Bsize)
	e.FreeInodes = fs.Ffree
	return e, nil
}

// ProbeRoot performs the ordinary effects beneath a retained approved root.
func ProbeRoot(ctx context.Context, root string) (e RootEvidence, err error) {
	if err = ctx.Err(); err != nil {
		return e, err
	}
	held, err := RetainSQLiteRoot(ctx, root)
	if err != nil {
		return e, err
	}
	defer func() { err = errors.Join(err, held.Close()) }()
	return held.Probe(ctx)
}

func (h *SQLiteRootHandle) Probe(ctx context.Context) (e RootEvidence, err error) {
	e, err = h.Evidence(ctx)
	if err != nil {
		return e, err
	}
	first, err := sqliteRootProbeName(".brine-probe-")
	if err != nil {
		return e, err
	}
	second := first + "-renamed"
	f, err := sqliteRootOpenProbe(h.file, first)
	if err != nil {
		return e, err
	}
	name := first
	defer func() { err = errors.Join(err, sqliteRootRemoveFile(h.file, name, f), f.Close(), h.file.Sync()) }()
	if err = sqliteRootProbeLock(h.file, first, f); err != nil {
		return e, err
	}
	e.POSIXLocks = true
	if err = ctx.Err(); err != nil {
		return e, err
	}
	if _, err = f.Write([]byte("brine-fsync-probe-v1")); err != nil {
		return e, err
	}
	if err = f.Sync(); err != nil {
		return e, err
	}
	if err = sqliteRootFileSame(h.file, first, f); err != nil {
		return e, err
	}
	if err = unix.Renameat(int(h.file.Fd()), first, int(h.file.Fd()), second); err != nil {
		return e, err
	}
	name = second
	if err = sqliteRootFileSame(h.file, second, f); err != nil {
		return e, err
	}
	if err = h.file.Sync(); err != nil {
		return e, err
	}
	if err = h.Recheck(ctx); err != nil {
		return e, err
	}
	e.DurableRename = true
	return e, nil
}

func sqliteRootProbeLock(parent *os.File, name string, f *os.File) error {
	if err := sqliteRootFileSame(parent, name, f); err != nil {
		return err
	}
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: 0, Len: 1}
	if err := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &lock); err != nil {
		return err
	}
	other, err := unix.Openat(int(parent.Fd()), name, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	duplicate := os.NewFile(uintptr(other), name)
	same := sqliteRootFileSame(parent, name, duplicate)
	conflict := unix.FcntlFlock(duplicate.Fd(), unix.F_OFD_SETLK, &lock)
	closeErr := duplicate.Close()
	if same != nil || closeErr != nil {
		return errors.Join(same, closeErr)
	}
	if !errors.Is(conflict, unix.EAGAIN) && !errors.Is(conflict, unix.EACCES) {
		return ErrInvalid
	}
	return sqliteRootFileSame(parent, name, f)
}
