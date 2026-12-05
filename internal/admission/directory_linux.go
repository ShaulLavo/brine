//go:build linux

package admission

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Directory reads the protected marker and opens the existing lease file.
// A shared lease owns its own descriptor until Lease.Close.
type Directory struct {
	dir   *os.File
	owner uint32
}

// OpenDirectory requires root-owned, non-writable ancestors, no symlinks at any
// component, and a root-owned 0755 final directory. There is no owner override.
func OpenDirectory(path string) (*Directory, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, ErrUnavailable
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, unavailable(err)
	}
	current := os.NewFile(uintptr(fd), "/")
	for _, component := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		next, err := openChildDirectory(current, component, 0)
		closeErr := current.Close()
		if err != nil {
			return nil, errors.Join(err, unavailable(closeErr))
		}
		if closeErr != nil {
			return nil, errors.Join(unavailable(closeErr), next.Close())
		}
		current = next
	}
	return checkedDirectory(current, 0)
}

func openChildDirectory(parent *os.File, name string, owner uint32) (*os.File, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(parent.Fd()), &st); err != nil {
		return nil, unavailable(err)
	}
	if st.Uid != owner || st.Mode&0022 != 0 {
		return nil, ErrUnavailable
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, unavailable(err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

func checkedDirectory(f *os.File, owner uint32) (*Directory, error) {
	var st unix.Stat_t
	err := unix.Fstat(int(f.Fd()), &st)
	if err != nil || st.Uid != owner || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&07777 != 0755 {
		return nil, errors.Join(ErrUnavailable, err, f.Close())
	}
	return &Directory{dir: f, owner: owner}, nil
}

func (d *Directory) Close() error { return d.dir.Close() }

func (d *Directory) Read(ctx context.Context) (_ State, err error) {
	if err = ctx.Err(); err != nil {
		return State{}, err
	}
	f, err := d.openFile("state.json")
	if err != nil {
		return State{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	raw, err := io.ReadAll(io.LimitReader(f, MaxStateBytes+1))
	if err != nil {
		return State{}, unavailable(err)
	}
	if err = ctx.Err(); err != nil {
		return State{}, err
	}
	return Decode(raw)
}

func (d *Directory) openFile(name string) (*os.File, error) {
	if err := d.checkDirectory(); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(int(d.dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, unavailable(err)
	}
	f := os.NewFile(uintptr(fd), name)
	if err = d.checkFile(f, name); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func (d *Directory) checkDirectory() error {
	var st unix.Stat_t
	if err := unix.Fstat(int(d.dir.Fd()), &st); err != nil {
		return unavailable(err)
	}
	if st.Uid != d.owner || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&07777 != 0755 {
		return ErrUnavailable
	}
	return nil
}

func (d *Directory) checkFile(f *os.File, name string) error {
	var st, path unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return unavailable(err)
	}
	if st.Uid != d.owner || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07777 != 0644 || st.Nlink != 1 {
		return ErrUnavailable
	}
	if err := unix.Fstatat(int(d.dir.Fd()), name, &path, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return unavailable(err)
	}
	if st.Dev != path.Dev || st.Ino != path.Ino {
		return ErrUnavailable
	}
	return nil
}

func unavailable(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// SetOpen atomically replaces the marker and syncs the directory, so a closed
// marker stays closed across a crash or reboot. Only the directory owner,
// root in production, can write it.
func (d *Directory) SetOpen(ctx context.Context, open bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := Encode(State{Version: 1, Open: open})
	if err != nil {
		return err
	}
	if err := d.checkDirectory(); err != nil {
		return err
	}
	const staged = ".state.json.new"
	dirfd := int(d.dir.Fd())
	if err := unix.Unlinkat(dirfd, staged, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return unavailable(err)
	}
	fd, err := unix.Openat(dirfd, staged, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0644)
	if err != nil {
		return unavailable(err)
	}
	f := os.NewFile(uintptr(fd), staged)
	err = errors.Join(f.Chmod(0644), writeAll(f, raw), f.Sync(), f.Close())
	if err != nil {
		return errors.Join(unavailable(err), unix.Unlinkat(dirfd, staged, 0))
	}
	if err := unix.Renameat(dirfd, staged, dirfd, "state.json"); err != nil {
		return unavailable(err)
	}
	return unavailable(unix.Fsync(dirfd))
}

func writeAll(f *os.File, raw []byte) error {
	_, err := f.Write(raw)
	return err
}
