//go:build linux && (amd64 || arm64)

package host

import (
	"errors"
	"os"

	"github.com/ShaulLavo/brine/internal/data"
	"golang.org/x/sys/unix"
)

// Initial profile/kernel absence is separate from malformed metadata or an IO,
// permission, descriptor or cancellation failure. The existing change observer
// deliberately collapses errors, so use its raw fixed metadata read here only.
func sqlitePreparationInitialIdentity(file *os.File) (data.SQLiteFileIdentity, bool, error) {
	connection, err := file.SyscallConn()
	if err != nil {
		return data.SQLiteFileIdentity{}, false, err
	}
	var key data.SQLiteFileIdentity
	var unsupported bool
	var observedErr error
	err = connection.Control(func(fd uintptr) {
		key, unsupported, observedErr = sqlitePreparationInitialFD(int(fd)) //nolint:gosec // Control pins a representable process descriptor.
	})
	return key, unsupported, errors.Join(err, observedErr)
}

func sqlitePreparationInitialFD(fd int) (data.SQLiteFileIdentity, bool, error) {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return data.SQLiteFileIdentity{}, false, err
	}
	if fs.Type != unix.XFS_SUPER_MAGIC && fs.Type != unix.EXT4_SUPER_MAGIC {
		return data.SQLiteFileIdentity{}, true, nil
	}
	key, err := sqliteChangeFileIdentity(fd)
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.ENOSYS) {
		return data.SQLiteFileIdentity{}, true, nil
	}
	return key, false, err
}
