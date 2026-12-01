//go:build linux

package store

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func previewReadOwned(ctx context.Context, path string, ownerUID int) (_ []byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, ErrPreviewUnavailable
	}
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { err = errors.Join(err, file.Close()) }()
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return nil, err
	}
	if int64(before.Uid) != int64(ownerUID) || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Mode&0077 != 0 || before.Nlink != 1 || before.Size > maxPreviewBytes {
		return nil, ErrPreviewUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(file, maxPreviewBytes+1))
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil {
		return nil, err
	}
	if before.Size != int64(len(body)) || before.Size != after.Size || before.Ctim != after.Ctim || before.Mtim != after.Mtim {
		return nil, ErrPreviewUnavailable
	}
	return body, nil
}
