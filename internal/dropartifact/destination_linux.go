//go:build linux

package dropartifact

import (
	"errors"
	"io"
	"os"
	"sort"

	"golang.org/x/sys/unix"
)

type destination struct {
	*os.File
	dev   uint64
	mount uint64
}

func openDestination(root *os.Root) (*destination, error) {
	f, err := root.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, filesystem(err)
	}
	d := &destination{File: f}
	if err = d.initialize(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return d, nil
}
func (d *destination) initialize() error {
	var st unix.Stat_t
	if err := unix.Fstat(int(d.Fd()), &st); err != nil {
		return filesystem(err)
	}
	if int64(st.Uid) != int64(os.Geteuid()) || st.Mode&07777 != 0700 || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return refuse("artifact.destination")
	}
	d.dev = uint64(st.Dev)
	var sx unix.Statx_t
	if err := unix.Statx(int(d.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &sx); err != nil {
		return filesystem(err)
	}
	if sx.Mask&unix.STATX_MNT_ID == 0 {
		return refuse("artifact.destination")
	}
	d.mount = sx.Mnt_id
	_, err := d.Readdirnames(1)
	if !errors.Is(err, io.EOF) {
		return refuse("artifact.destination")
	}
	// Probe the kernel guarantee even for an otherwise empty archive.
	probe, err := d.open(".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	return probe.Close()
}
func (d *destination) check(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return filesystem(err)
	}
	var sx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &sx); err != nil {
		return filesystem(err)
	}
	if uint64(st.Dev) != d.dev || sx.Mask&unix.STATX_MNT_ID == 0 || sx.Mnt_id != d.mount {
		return refuse("artifact.mount")
	}
	if int64(st.Uid) != int64(os.Geteuid()) {
		return refuse("artifact.destination")
	}
	return nil
}
func (d *destination) open(name string, flags uint64, mode uint64) (*os.File, error) {
	fd, err := unix.Openat2(int(d.Fd()), name, &unix.OpenHow{Flags: flags | unix.O_CLOEXEC | unix.O_NOFOLLOW, Mode: mode, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return nil, filesystem(err)
	}
	if err = d.check(fd); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "artifact"), nil
}
func (d *destination) create(name string) (*os.File, error) {
	return d.open(name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
}
func (d *destination) mkdir(name string) error {
	// The staging root is exclusive. Mkdirat creates only the final component;
	// its parent is opened with the same kernel no-link/no-mount guarantee.
	parent, base := splitParent(name)
	f, err := d.open(parent, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err = unix.Mkdirat(int(f.Fd()), base, 0700); err != nil {
		return filesystem(err)
	}
	child, err := d.open(name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	return child.Close()
}
func (s *extraction) seal() error {
	names := make([]string, 0, len(s.dirs))
	for name := range s.dirs {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	for _, name := range names {
		if err := s.syncDirectory(name); err != nil {
			return err
		}
	}
	for _, file := range s.files {
		if err := s.sealFile(file.Path); err != nil {
			return err
		}
	}
	for _, name := range names {
		if err := s.sealDirectory(name); err != nil {
			return err
		}
	}
	return nil
}
func (s *extraction) sealDirectory(name string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if name == "" {
		name = "."
	}
	f, err := s.root.open(name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err = f.Sync(); err != nil {
		return filesystem(err)
	}
	if err = f.Chmod(0555); err != nil {
		return filesystem(err)
	}
	if err = f.Sync(); err != nil {
		return filesystem(err)
	}
	return nil
}

func (s *extraction) syncDirectory(name string) error {
	if name == "" {
		name = "."
	}
	f, err := s.root.open(name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err = f.Sync(); err != nil {
		return filesystem(err)
	}
	return nil
}
func (s *extraction) sealFile(name string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	f, err := s.root.open(name, unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err = f.Chmod(0444); err != nil {
		return filesystem(err)
	}
	if err = f.Sync(); err != nil {
		return filesystem(err)
	}
	return nil
}
