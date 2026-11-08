//go:build linux && (amd64 || arm64)

package host

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/ShaulLavo/brine/internal/data"
	"golang.org/x/sys/unix"
)

func TestSQLiteChangeIdentityDescriptorRefusals(t *testing.T) {
	dir := sqliteIdentityTemp(t)
	name := filepath.Join(dir, "file")
	if err := os.WriteFile(name, []byte("unchanged fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	sqliteIdentityRefused(t, nil)
	closed := sqliteIdentityOpen(t, name)
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	sqliteIdentityRefused(t, closed)
	for _, flags := range []int{unix.O_PATH, unix.O_RDWR, unix.O_WRONLY} {
		sqliteIdentityRefuseFlags(t, name, flags)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = read.Close(); _ = write.Close() })
	sqliteIdentityRefused(t, read)
	sqliteIdentityRefused(t, write)
	// procfs is an existing foreign filesystem. It is only opened read-only.
	sqliteIdentityRefused(t, sqliteIdentityOpen(t, "/proc/self"))
	link := filepath.Join(dir, "link")
	if err := os.Symlink(name, link); err != nil {
		t.Fatal(err)
	}
	sqliteIdentityRefuseFlags(t, link, unix.O_PATH|unix.O_NOFOLLOW)
	// #nosec G304 -- Read back the task-owned fixture to prove refusals did not change its bytes.
	content, err := os.ReadFile(name)
	if err != nil || string(content) != "unchanged fixture" {
		t.Fatalf("fixture changed: %q, %v", content, err)
	}
	names, err := os.ReadDir(dir)
	if err != nil || len(names) != 2 {
		t.Fatalf("refusal changed namespace: %v, %v", names, err)
	}
}

func sqliteIdentityRefuseFlags(t *testing.T, name string, flags int) {
	t.Helper()
	fd, err := unix.Open(name, flags|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(fd), "owned identity fixture")
	defer func() { _ = file.Close() }()
	sqliteIdentityRefused(t, file)
}

func sqliteIdentityRefused(t *testing.T, file *os.File) {
	t.Helper()
	got, err := sqliteChangeCaptureFileIdentity(file)
	if !errors.Is(err, errSQLiteStagingLimit) || got != (data.SQLiteFileIdentity{}) {
		t.Fatalf("refusal returned partial identity or open error: %+v, %v", got, err)
	}
}

func TestSQLiteChangeIdentityEncoderControls(t *testing.T) {
	uuid := [16]byte{1}
	for _, magic := range []int64{0, unix.TMPFS_MAGIC, unix.OVERLAYFS_SUPER_MAGIC, unix.NFS_SUPER_MAGIC} {
		profile, err := sqliteChangeIdentityProfile(magic)
		if !errors.Is(err, errSQLiteStagingLimit) || profile != "" {
			t.Fatalf("foreign magic accepted: %#x", magic)
		}
	}
	for _, profile := range []data.SQLiteFileIdentityProfile{data.SQLiteFileIdentityExt4LE, data.SQLiteFileIdentityXFSLE} {
		sqliteIdentityEncoderProfile(t, profile, uuid)
	}
}

func sqliteIdentityEncoderProfile(t *testing.T, profile data.SQLiteFileIdentityProfile, uuid [16]byte) {
	t.Helper()
	for _, size := range []int{0, 1, 7, 8, 9, 11, 12, 13, 128, 129} {
		sqliteIdentityEncoderSize(t, profile, uuid, size)
	}
}

func sqliteIdentityEncoderSize(t *testing.T, profile data.SQLiteFileIdentityProfile, uuid [16]byte, size int) {
	t.Helper()
	for _, kind := range []int32{-1, 0, 1, 2, 0x81, 0x82} {
		handle := unix.NewFileHandle(kind, make([]byte, size))
		got, err := sqliteChangeEncodeFileIdentity(profile, uuid, handle)
		valid := kind == 1 && size == 8 || profile == data.SQLiteFileIdentityXFSLE && kind == 0x81 && size == 12
		sqliteIdentityEncoderResult(t, got, err, valid)
	}
}

func sqliteIdentityEncoderResult(t *testing.T, got data.SQLiteFileIdentity, err error, valid bool) {
	t.Helper()
	if valid {
		if err != nil || got.Validate() != nil {
			t.Fatalf("valid encoding refused: %+v, %v", got, err)
		}
		return
	}
	if !errors.Is(err, errSQLiteStagingLimit) || got != (data.SQLiteFileIdentity{}) {
		t.Fatalf("invalid encoding accepted: %+v, %v", got, err)
	}
}

func TestSQLiteChangeIdentityNoAliasing(t *testing.T) {
	uuid := [16]byte{1}
	handle := unix.NewFileHandle(1, []byte{1, 2, 3, 4, 0, 0, 0, 0})
	identity, err := sqliteChangeEncodeFileIdentity(data.SQLiteFileIdentityExt4LE, uuid, handle)
	if err != nil {
		t.Fatal(err)
	}
	handle.Bytes()[0] = 9
	uuid[0] = 9
	if identity.FilesystemUUID != "01000000000000000000000000000000" || identity.HandleHex != "0102030400000000" {
		t.Fatal("identity aliases input bytes")
	}
	got, err := sqliteChangeEncodeFileIdentity(data.SQLiteFileIdentityExt4LE, [16]byte{}, handle)
	sqliteIdentityEncoderResult(t, got, err, false)
	got, err = sqliteChangeEncodeFileIdentity("other", uuid, handle)
	sqliteIdentityEncoderResult(t, got, err, false)
}

func TestSQLiteChangeIdentityUUIDABI(t *testing.T) {
	var value sqliteChangeFSUUID
	if unsafe.Sizeof(value) != 17 || unsafe.Offsetof(value.UUID) != 1 {
		t.Fatal("fsuuid2 ABI drift")
	}
	if sqliteChangeGetFSUUIDCommand != 0x80111500 {
		t.Fatal("FS_IOC_GETFSUUID command drift")
	}
	for _, length := range []uint8{0, 1, 15, 17, 255} {
		value := sqliteChangeFSUUID{Length: length, UUID: [16]byte{1}}
		uuid, err := value.bytes()
		if !errors.Is(err, errSQLiteStagingLimit) || uuid != ([16]byte{}) {
			t.Fatalf("invalid UUID length accepted: %d", length)
		}
	}
	value = sqliteChangeFSUUID{Length: 16, UUID: [16]byte{1}}
	if uuid, err := value.bytes(); err != nil || uuid != value.UUID {
		t.Fatal("exact UUID changed", err)
	}
	// Exercise an actual ioctl refusal without writing or substituting an ID.
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = read.Close(); _ = write.Close() }()
	uuid, err := sqliteChangeGetFSUUID(int(read.Fd()))
	if err == nil || uuid != ([16]byte{}) {
		t.Fatalf("unsupported ioctl supplied UUID: %x, %v", uuid, err)
	}
}

func TestSQLiteChangeIdentityControlExcludesClose(t *testing.T) {
	sqliteIdentityControlExcludesClose(t, sqliteIdentityStatFD)
}

func sqliteIdentityStatFD(fd int) error {
	var stat unix.Stat_t
	return unix.Fstat(fd, &stat)
}

func sqliteIdentityControlExcludesClose(t *testing.T, read func(int) error) {
	t.Helper()
	file := sqliteIdentityOpen(t, sqliteIdentityTemp(t))
	connection, err := file.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)
	// Both reads run after Close marks the File closed. Ordinary discovery uses
	// Fstat; explicit qualification runs the production identity kernel reads.
	go func() {
		var observationErr error
		controlErr := connection.Control(func(fd uintptr) {
			close(held)
			<-release
			observationErr = read(int(fd)) //nolint:gosec // Open descriptor retained by Control.
		})
		result <- errors.Join(controlErr, observationErr)
	}()
	<-held
	closeResult := make(chan error, 1)
	go func() { closeResult <- file.Close() }()
	observedClosed := sqliteIdentityAwaitClosed(file)
	close(release)
	observationErr := <-result
	closeErr := <-closeResult
	if !observedClosed {
		t.Fatal("caller Close never marked the file closed")
	}
	if observationErr != nil || closeErr != nil {
		t.Fatalf("Control did not retain FD through Close: %v, %v", observationErr, closeErr)
	}
	sqliteIdentityRefused(t, file)
}

func sqliteIdentityAwaitClosed(file *os.File) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, err := file.Stat()
		if errors.Is(err, os.ErrClosed) {
			return true
		}
		runtime.Gosched()
	}
	return false
}
