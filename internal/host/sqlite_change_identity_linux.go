//go:build linux && (amd64 || arm64)

package host

import (
	"encoding/hex"
	"os"
	"unsafe"

	"github.com/ShaulLavo/brine/internal/data"
	"golang.org/x/sys/unix"
)

// sqliteChangeCaptureFileIdentity observes only an already-held read-only file
// or directory. Control retains the descriptor across every kernel read, even
// when the caller concurrently closes its os.File. Mount IDs are not retained.
func sqliteChangeCaptureFileIdentity(file *os.File) (data.SQLiteFileIdentity, error) {
	if file == nil {
		return data.SQLiteFileIdentity{}, errSQLiteStagingLimit
	}
	connection, err := file.SyscallConn()
	if err != nil {
		return data.SQLiteFileIdentity{}, errSQLiteStagingLimit
	}
	var identity data.SQLiteFileIdentity
	var observationErr error
	err = connection.Control(func(fd uintptr) {
		identity, observationErr = sqliteChangeFileIdentity(int(fd)) //nolint:gosec // Control supplies an open process descriptor, representable as int.
	})
	if err != nil || observationErr != nil {
		return data.SQLiteFileIdentity{}, errSQLiteStagingLimit
	}
	return identity, nil
}

// The caller must retain the os.File's Control reference throughout this read.
func sqliteChangeFileIdentity(fd int) (data.SQLiteFileIdentity, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return data.SQLiteFileIdentity{}, err
	}
	kind := stat.Mode & unix.S_IFMT
	if kind != unix.S_IFREG && kind != unix.S_IFDIR {
		return data.SQLiteFileIdentity{}, errSQLiteStagingLimit
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0) //nolint:gosec // fd is supplied by the held Control reference.
	if err != nil {
		return data.SQLiteFileIdentity{}, err
	}
	if flags&unix.O_PATH != 0 || flags&unix.O_ACCMODE != unix.O_RDONLY {
		return data.SQLiteFileIdentity{}, errSQLiteStagingLimit
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return data.SQLiteFileIdentity{}, err
	}
	profile, err := sqliteChangeIdentityProfile(fs.Type)
	if err != nil {
		return data.SQLiteFileIdentity{}, err
	}
	uuid, err := sqliteChangeGetFSUUID(fd)
	if err != nil {
		return data.SQLiteFileIdentity{}, err
	}
	// AT_EMPTY_PATH selects this exact FD. The ordinary int mount output is
	// current-only and discarded. In particular, no MNT_ID_UNIQUE flag is used.
	handle, _, err := unix.NameToHandleAt(fd, "", unix.AT_EMPTY_PATH)
	if err != nil {
		return data.SQLiteFileIdentity{}, err
	}
	return sqliteChangeEncodeFileIdentity(profile, uuid, handle)
}

func sqliteChangeIdentityProfile(magic int64) (data.SQLiteFileIdentityProfile, error) {
	switch magic {
	case unix.EXT4_SUPER_MAGIC:
		return data.SQLiteFileIdentityExt4LE, nil
	case unix.XFS_SUPER_MAGIC:
		return data.SQLiteFileIdentityXFSLE, nil
	default:
		return "", errSQLiteStagingLimit
	}
}

func sqliteChangeEncodeFileIdentity(profile data.SQLiteFileIdentityProfile, uuid [16]byte, handle unix.FileHandle) (data.SQLiteFileIdentity, error) {
	if handle.Size() != 8 && handle.Size() != 12 {
		return data.SQLiteFileIdentity{}, errSQLiteStagingLimit
	}
	identity := data.SQLiteFileIdentity{Profile: profile, FilesystemUUID: hex.EncodeToString(uuid[:]), HandleType: handle.Type(), HandleHex: hex.EncodeToString(handle.Bytes())}
	if identity.Validate() != nil {
		return data.SQLiteFileIdentity{}, errSQLiteStagingLimit
	}
	return identity, nil
}

// fsuuid2 is one length byte followed by exactly sixteen UUID bytes. The ioctl
// command is _IOR(0x15, 0, fsuuid2), identical on admitted amd64 and arm64 Linux.
// Keep this typed read local: x/sys v0.48.0 has no binding for FS_IOC_GETFSUUID.
type sqliteChangeFSUUID struct {
	Length uint8
	UUID   [16]byte
}

const sqliteChangeGetFSUUIDCommand = uintptr(2<<30 | 17<<16 | 0x15<<8)

func sqliteChangeGetFSUUID(fd int) ([16]byte, error) {
	var value sqliteChangeFSUUID
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), sqliteChangeGetFSUUIDCommand, uintptr(unsafe.Pointer(&value))) //nolint:gosec // Fixed metadata-only ioctl on the retained descriptor, not a caller-selected operation.
	if errno != 0 {
		return [16]byte{}, errno
	}
	return value.bytes()
}

func (value sqliteChangeFSUUID) bytes() ([16]byte, error) {
	if value.Length != 16 {
		return [16]byte{}, errSQLiteStagingLimit
	}
	return value.UUID, nil
}
