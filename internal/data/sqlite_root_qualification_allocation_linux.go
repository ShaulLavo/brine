//go:build linux

package data

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// PrepareDirectory creates only the fixed managed chain beneath the retained
// approved root. Every mkdir and fsync uses a held parent, never a later path.
func (h *SQLiteRootHandle) PrepareDirectory(ctx context.Context, b SQLiteDatabaseBinding) (*SQLiteRootDirectory, error) {
	relative, err := RelativeDirectory(b.IncarnationID, b.DatabaseID)
	if err != nil || relative != b.RelativeDirectory || b.Root != PersistentRoot(h.path) {
		return nil, ErrInvalid
	}
	if err = h.Recheck(ctx); err != nil {
		return nil, err
	}
	d := &SQLiteRootDirectory{root: h}
	for _, name := range strings.Split(relative, "/") {
		if err = d.prepareComponent(ctx, name); err != nil {
			return nil, errors.Join(err, d.Close())
		}
	}
	if err = d.Recheck(ctx); err != nil {
		return nil, errors.Join(err, d.Close())
	}
	return d, nil
}
func (d *SQLiteRootDirectory) prepareComponent(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parent := d.root.file
	if len(d.files) > 0 {
		parent = d.File()
	}
	err := unix.Mkdirat(int(parent.Fd()), name, 0700)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	if err = d.retain(name); err != nil {
		return err
	}
	return parent.Sync()
}

// CaptureAllocation observes empty names on this exact held directory. A fresh
// directory generation is retained from its creation through qualified recording.
func (d *SQLiteRootDirectory) CaptureAllocation(ctx context.Context, b SQLiteDatabaseBinding) (AllocationReceipt, error) {
	var receipt AllocationReceipt
	relative, err := RelativeDirectory(b.IncarnationID, b.DatabaseID)
	if err != nil || relative != b.RelativeDirectory || relative != strings.Join(d.names, "/") || b.Root != PersistentRoot(d.root.path) {
		return receipt, ErrInvalid
	}
	if err = d.Recheck(ctx); err != nil {
		return receipt, err
	}
	if err = sqliteRootDirectoryEmpty(d.File()); err != nil {
		return receipt, err
	}
	root, directory := d.root.location, d.Location()
	receipt = AllocationReceipt{DatabaseID: b.DatabaseID, IncarnationID: b.IncarnationID, RootDevice: root.Device, RootInode: root.Inode, DirectoryDevice: directory.Device, DirectoryInode: directory.Inode, AllocatedAt: time.Now().UTC()}
	if !receipt.Valid() {
		return receipt, ErrInvalid
	}
	return receipt, d.Recheck(ctx)
}
func sqliteRootDirectoryEmpty(directory *os.File) error {
	fd, err := unix.Openat(int(directory.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), "allocated-directory")
	entries, err := file.ReadDir(1)
	closeErr := file.Close()
	if len(entries) != 0 || !errors.Is(err, io.EOF) {
		return errors.Join(ErrInvalid, err, closeErr)
	}
	return closeErr
}
