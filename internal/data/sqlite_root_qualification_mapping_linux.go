//go:build linux

package data

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// SQLiteMappingProbe owns only its private child and exact exchange inode.
// Container observations must refer to these held objects, never later names.
type SQLiteMappingProbe struct {
	root      *SQLiteRootHandle
	name      string
	directory *os.File
	file      *os.File
	location  SQLiteRootLocation
	inode     uint64
}

func (h *SQLiteRootHandle) NewMappingProbe(ctx context.Context) (*SQLiteMappingProbe, error) {
	if err := h.Recheck(ctx); err != nil {
		return nil, err
	}
	name, err := sqliteRootProbeName(".brine-mapping-")
	if err != nil {
		return nil, err
	}
	if err = unix.Mkdirat(int(h.file.Fd()), name, 0700); err != nil {
		return nil, err
	}
	p := &SQLiteMappingProbe{root: h, name: name}
	if err = p.open(); err != nil {
		return nil, errors.Join(err, p.Close())
	}
	if err = p.Recheck(ctx); err != nil {
		return nil, errors.Join(err, p.Close())
	}
	return p, nil
}
func (p *SQLiteMappingProbe) open() error {
	fd, err := unix.Openat(int(p.root.file.Fd()), p.name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	p.directory = os.NewFile(uintptr(fd), p.name)
	p.location, err = SQLiteRootFileLocation(p.directory)
	if err != nil || p.location.Device != p.root.location.Device || p.location.MountID != p.root.location.MountID {
		return errors.Join(ErrInvalid, err)
	}
	p.file, err = sqliteRootOpenProbe(p.directory, "probe")
	if err != nil {
		return err
	}
	var stat unix.Stat_t
	if err = unix.Fstat(int(p.file.Fd()), &stat); err != nil {
		return err
	}
	p.inode = stat.Ino
	_, err = p.file.Write([]byte("host"))
	return err
}
func (p *SQLiteMappingProbe) Path() string           { return filepath.Join(p.root.path, p.name) }
func (p *SQLiteMappingProbe) Device() uint64         { return p.location.Device }
func (p *SQLiteMappingProbe) DirectoryInode() uint64 { return p.location.Inode }
func (p *SQLiteMappingProbe) FileInode() uint64      { return p.inode }
func (p *SQLiteMappingProbe) Recheck(ctx context.Context) error {
	if err := p.root.Recheck(ctx); err != nil {
		return err
	}
	l, err := SQLiteRootFileLocation(p.directory)
	if err != nil || l != p.location {
		return errors.Join(ErrInvalid, err)
	}
	if err = sqliteRootNamedDirectory(int(p.root.file.Fd()), p.name, p.directory); err != nil {
		return err
	}
	return sqliteRootFileSame(p.directory, "probe", p.file)
}
func (p *SQLiteMappingProbe) VerifyExchange(ctx context.Context) error {
	if err := p.Recheck(ctx); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.NewSectionReader(p.file, 0, 16))
	if err != nil || string(raw) != "container" {
		return errors.Join(ErrInvalid, err)
	}
	if _, err = p.file.WriteAt([]byte("verified!"), 0); err != nil {
		return err
	}
	if err = p.file.Sync(); err != nil {
		return err
	}
	return p.Recheck(ctx)
}
func (p *SQLiteMappingProbe) Close() (err error) {
	if p.file != nil {
		err = errors.Join(sqliteRootRemoveFile(p.directory, "probe", p.file), p.file.Close())
	}
	if p.directory == nil {
		return errors.Join(err, ErrInvalid)
	}
	check := sqliteRootNamedDirectory(int(p.root.file.Fd()), p.name, p.directory)
	if check == nil {
		check = unix.Unlinkat(int(p.root.file.Fd()), p.name, unix.AT_REMOVEDIR)
	}
	return errors.Join(err, check, p.directory.Close(), p.root.file.Sync())
}
