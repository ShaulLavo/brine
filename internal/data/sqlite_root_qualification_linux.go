//go:build linux

package data

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// SQLiteRootHandle retains the approved read-only root across probes and Store
// recording. It adds no kernel lock; its caller already owns the host lock.
type SQLiteRootHandle struct {
	path     string
	file     *os.File
	location SQLiteRootLocation
}

func RetainSQLiteRoot(ctx context.Context, root string) (*SQLiteRootHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := InspectRoot(root); err != nil {
		return nil, err
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	h := &SQLiteRootHandle{path: root, file: os.NewFile(uintptr(fd), root)}
	h.location, err = SQLiteRootFileLocation(h.file)
	if err == nil {
		err = h.Recheck(ctx)
	}
	if err != nil {
		return nil, errors.Join(err, h.Close())
	}
	return h, nil
}

// File is the retained RO descriptor for the fixed metadata-only observer.
func (h *SQLiteRootHandle) File() *os.File               { return h.file }
func (h *SQLiteRootHandle) Location() SQLiteRootLocation { return h.location }
func (h *SQLiteRootHandle) Close() error                 { return h.file.Close() }

func SQLiteRootFileLocation(file *os.File) (SQLiteRootLocation, error) {
	if file == nil {
		return SQLiteRootLocation{}, ErrInvalid
	}
	var s unix.Statx_t
	err := unix.Statx(int(file.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &s)
	if err != nil || s.Mode&unix.S_IFMT != unix.S_IFDIR {
		return SQLiteRootLocation{}, errors.Join(ErrInvalid, err)
	}
	l := SQLiteRootLocation{Device: unix.Mkdev(s.Dev_major, s.Dev_minor), Inode: s.Ino, MountID: s.Mnt_id, UID: s.Uid, GID: s.Gid, Mode: uint32(s.Mode & 07777)}
	if !l.Valid() || !sqliteRootRunnerOwner(l.UID, l.GID) {
		return SQLiteRootLocation{}, ErrInvalid
	} //nolint:gosec // Kernel UID/GID values.
	return l, nil
}

func (h *SQLiteRootHandle) Recheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := verifyRootAncestors(h.path); err != nil {
		return err
	}
	got, err := SQLiteRootFileLocation(h.file)
	if err != nil || got != h.location {
		return errors.Join(ErrInvalid, err)
	}
	return sqliteRootNamedDirectory(unix.AT_FDCWD, h.path, h.file)
}

func sqliteRootNamedDirectory(parent int, name string, file *os.File) error {
	var named, held unix.Statx_t
	flags := unix.STATX_BASIC_STATS | unix.STATX_MNT_ID
	if err := unix.Statx(parent, name, unix.AT_SYMLINK_NOFOLLOW, flags, &named); err != nil {
		return err
	}
	if err := unix.Statx(int(file.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, flags, &held); err != nil {
		return err
	}
	if named.Ino != held.Ino || named.Mnt_id != held.Mnt_id || named.Dev_major != held.Dev_major || named.Dev_minor != held.Dev_minor || named.Mode != held.Mode || named.Uid != held.Uid || named.Gid != held.Gid || held.Mode&unix.S_IFMT != unix.S_IFDIR {
		return ErrInvalid
	}
	return nil
}

// SQLiteRootDirectory pins every member of the fixed managed directory chain.
type SQLiteRootDirectory struct {
	root      *SQLiteRootHandle
	files     []*os.File
	names     []string
	locations []SQLiteRootLocation
}

func (h *SQLiteRootHandle) RetainDirectory(binding SQLiteDatabaseBinding) (*SQLiteRootDirectory, error) {
	relative, err := RelativeDirectory(binding.IncarnationID, binding.DatabaseID)
	if err != nil || relative != binding.RelativeDirectory || binding.Root != PersistentRoot(h.path) {
		return nil, ErrInvalid
	}
	d := &SQLiteRootDirectory{root: h}
	for _, name := range strings.Split(relative, "/") {
		if err = d.retain(name); err != nil {
			return nil, errors.Join(err, d.Close())
		}
	}
	return d, nil
}
func (d *SQLiteRootDirectory) retain(name string) error {
	parent := d.root.file
	if len(d.files) > 0 {
		parent = d.files[len(d.files)-1]
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	l, err := SQLiteRootFileLocation(file)
	root := d.root.location
	if err != nil || l.Device != root.Device || l.MountID != root.MountID || l.UID != root.UID || l.GID != root.GID {
		return errors.Join(ErrInvalid, err, file.Close())
	}
	d.files = append(d.files, file)
	d.names = append(d.names, name)
	d.locations = append(d.locations, l)
	return nil
}
func (d *SQLiteRootDirectory) File() *os.File               { return d.files[len(d.files)-1] }
func (d *SQLiteRootDirectory) Location() SQLiteRootLocation { return d.locations[len(d.locations)-1] }
func (d *SQLiteRootDirectory) Recheck(ctx context.Context) error {
	if err := d.root.Recheck(ctx); err != nil {
		return err
	}
	parent := d.root.file
	for i, file := range d.files {
		got, err := SQLiteRootFileLocation(file)
		if err != nil || got != d.locations[i] {
			return errors.Join(ErrInvalid, err)
		}
		if err = sqliteRootNamedDirectory(int(parent.Fd()), d.names[i], file); err != nil {
			return err
		}
		parent = file
	}
	return nil
}
func (d *SQLiteRootDirectory) Close() (err error) {
	for _, file := range d.files {
		err = errors.Join(err, file.Close())
	}
	return err
}

func (h *SQLiteRootHandle) Evidence(ctx context.Context) (RootEvidence, error) {
	if err := h.Recheck(ctx); err != nil {
		return RootEvidence{}, err
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(h.file.Fd()), &fs); err != nil {
		return RootEvidence{}, err
	}
	e, err := sqliteRootFilesystemEvidence(RootEvidence{Root: PersistentRoot(h.path), Device: h.location.Device, Inode: h.location.Inode, ObservedAt: time.Now().UTC()}, fs)
	if err != nil {
		return e, err
	}
	return e, h.Recheck(ctx)
}

func sqliteRootProbeName(prefix string) (string, error) {
	id, err := NewID()
	return prefix + id, err
}
func sqliteRootFileSame(parent *os.File, name string, file *os.File) error {
	var a, b unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &a, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if err := unix.Fstat(int(file.Fd()), &b); err != nil {
		return err
	}
	if a.Dev != b.Dev || a.Ino != b.Ino || a.Mode != b.Mode || a.Mode&unix.S_IFMT != unix.S_IFREG || a.Mode&07777 != 0600 || a.Nlink != 1 || b.Nlink != 1 || a.Uid != b.Uid || a.Gid != b.Gid || !sqliteRootRunnerOwner(a.Uid, a.Gid) {
		return ErrInvalid
	} //nolint:gosec // Kernel UID/GID values.
	return nil
}
func sqliteRootRemoveFile(parent *os.File, name string, file *os.File) error {
	var named, held unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if err := unix.Fstat(int(file.Fd()), &held); err != nil {
		return err
	}
	if named.Dev != held.Dev || named.Ino != held.Ino || held.Mode&unix.S_IFMT != unix.S_IFREG || named.Nlink != 1 || held.Nlink != 1 || !sqliteRootRunnerOwner(held.Uid, held.Gid) {
		return ErrInvalid
	} //nolint:gosec // Kernel UID/GID values.
	return unix.Unlinkat(int(parent.Fd()), name, 0)
}

func sqliteRootOpenProbe(parent *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Base(name)), nil
}

func sqliteRootRunnerOwner(uid, gid uint32) bool {
	runnerUID := uint32(os.Geteuid()) //nolint:gosec // Linux kernel UID is an unsigned 32-bit value.
	runnerGID := uint32(os.Getegid()) //nolint:gosec // Linux kernel GID is an unsigned 32-bit value.
	return uid == runnerUID && gid == runnerGID
}
