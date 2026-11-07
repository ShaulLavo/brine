//go:build linux

package host

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const sqliteChangeSandboxTestArg = "__sqlite-change-sandbox-test"
const sqliteChangeMemoryTestArg = "__sqlite-change-memory-test"

func init() {
	if len(os.Args) != 2 || os.Args[1] != sqliteChangeSandboxTestArg && os.Args[1] != sqliteChangeMemoryTestArg {
		return
	}
	in := sqliteChangeHelperInput{Filename: "app.sqlite", Limits: sqliteChangeTestLimits()}
	if err := sqliteChangeCloseUnexpectedFDs(); err != nil {
		os.Exit(1)
	}
	if _, err := sqliteChangeHelperFiles(in); err != nil {
		os.Exit(2)
	}
	if os.Args[1] == sqliteChangeSandboxTestArg {
		fd, err := unix.Openat(4, "foreign", unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
		if err != nil {
			os.Exit(23)
		}
		_ = unix.Close(fd)
	}
	if err := sqliteChangeSandbox(in.Limits, 5, 6, 7); err != nil {
		os.Exit(3)
	}
	if os.Args[1] == sqliteChangeMemoryTestArg {
		os.Exit(sqliteChangeMemoryFixture())
	}
	os.Exit(sqliteChangeSandboxFixture())
}
func sqliteChangeSandboxFixture() int {
	if _, err := unix.Write(8, []byte("inherited writable descriptor")); !errors.Is(err, unix.EBADF) {
		return 4
	}
	if _, err := unix.Write(5, []byte("read-only output descriptor")); !errors.Is(err, unix.EBADF) {
		return 5
	}
	actions := []func() error{
		func() error {
			fd, err := unix.Openat(3, "app.sqlite", unix.O_WRONLY|unix.O_CLOEXEC, 0)
			if err == nil {
				_ = unix.Close(fd)
			}
			return err
		},
		func() error { return unix.Unlinkat(3, "app.sqlite", 0) },
		func() error { return unix.Renameat(3, "app.sqlite", 4, "renamed") },
		func() error {
			fd, err := unix.Openat(4, "outside", unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
			if err == nil {
				_ = unix.Close(fd)
			}
			return err
		},
		func() error { return unix.Unlinkat(4, "foreign", 0) },
		func() error {
			fd, err := unix.Openat(4, "foreign", unix.O_WRONLY|unix.O_TRUNC|unix.O_CLOEXEC, 0)
			if err == nil {
				_ = unix.Close(fd)
			}
			return err
		},
	}
	for i, action := range actions {
		if !sqliteChangeDenied(action()) {
			return 10 + i
		}
	}
	// Existing sibling threads are confined too, not just the syscall thread.
	done := make(chan error, 1)
	go func() { done <- unix.Unlinkat(4, "foreign", 0) }()
	if !sqliteChangeDenied(<-done) {
		return 20
	}
	fd, err := unix.Openat(4, "app.sqlite", unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 21
	}
	defer func() { _ = unix.Close(fd) }()
	_, err = unix.Pwrite(fd, []byte("x"), sqliteChangeWritableBytes(sqliteChangeTestLimits()))
	if !errors.Is(err, unix.EFBIG) {
		return 22
	}
	return 0
}
func sqliteChangeDenied(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM)
}
func sqliteChangeMemoryFixture() int {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return 1
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec("PRAGMA temp_store=MEMORY"); err != nil {
		return 2
	}
	raw, readErr := os.ReadFile("/proc/self/statm")
	fields := strings.Fields(string(raw))
	if readErr != nil || len(fields) != 7 {
		return 4
	}
	pages, parseErr := strconv.ParseUint(fields[0], 10, 64)
	if parseErr != nil {
		return 5
	}
	maximum := pages*uint64(os.Getpagesize()) + 32<<20 //nolint:gosec // Kernel page size is positive.
	if err = sqliteChangeMemoryLimit(maximum); err != nil {
		return 6
	}
	_, _ = os.Stdout.WriteString("memory-admitted\n")
	var size int64
	err = db.QueryRow("SELECT length(hex(zeroblob(67108864)))").Scan(&size)
	if err == nil {
		return 3
	}
	_, _ = os.Stdout.WriteString("memory-refused\n")
	return 0
}

func TestSQLiteChangeSandboxExactInodesAndInheritedFDs(t *testing.T) {
	sqliteChangeRunSandboxFixture(t, sqliteChangeSandboxTestArg)
}
func TestSQLiteChangeSQLiteMemoryExhaustion(t *testing.T) {
	sqliteChangeRunSandboxFixture(t, sqliteChangeMemoryTestArg)
}
func sqliteChangeRunSandboxFixture(t *testing.T, arg string) {
	t.Helper()
	sourceDir := sqliteChangePrivateDir(t)
	sqliteChangeMigration(t, filepath.Join(sourceDir, "app.sqlite"))
	source, err := openPathNoFollow(sourceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	dir, err := openPathNoFollow(sqliteChangePrivateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	c, err := sqliteChangeCreate(dir, "app.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	// The extra writable descriptor must be closed before confinement.
	foreign, err := os.OpenFile(filepath.Join(sourceDir, "extra-inherited"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600) //nolint:gosec // Owned temporary inherited-descriptor fixture.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreign.Close() }()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), executable, arg) //nolint:gosec // This test executable and one of two closed fixture argv values.
	command.Env = []string{}
	private := sqliteChangePrivateFixture(t, source, "app.sqlite")
	command.ExtraFiles = []*os.File{private.construction.dir, dir, c.files[0].file, c.files[1].file, private.shm, foreign}
	// The child injects a foreign target sibling after its ordinary entry check.
	// The kernel must still refuse it when a later actor inserts that inode.
	output := &sqliteChangeOutput{}
	command.Stdout, command.Stderr = output, output
	err = command.Run()
	if arg == sqliteChangeMemoryTestArg && strings.Contains(string(output.raw), "memory-admitted") {
		var exited *exec.ExitError
		if err == nil || errors.As(err, &exited) && exited.ExitCode() == 2 {
			return
		}
	}
	if err != nil {
		t.Fatal("sandbox fixture", arg, err, string(output.raw))
	}
}

func TestSQLiteChangeHelperStrictProtocolAndCancellation(t *testing.T) {
	if RunSQLiteChangeHelper(t.Context(), strings.NewReader(`{"unexpected":true}`), os.Stdout) == 0 {
		t.Fatal("unknown input accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sourcePath := filepath.Join(sqliteChangePrivateDir(t), "app.sqlite")
	m := sqliteChangeMigration(t, sourcePath)
	source, err := openPathNoFollow(filepath.Dir(sourcePath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	dir, err := openPathNoFollow(sqliteChangePrivateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	c, err := sqliteChangeCreate(dir, "app.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	if _, err = sqliteChangeLaunch(ctx, sqliteChangePrivateFixture(t, source, "app.sqlite"), dir, c.files, sqliteChangeHelperInput{Filename: "app.sqlite", Limits: sqliteChangeTestLimits(), Migration: m}); err == nil {
		t.Fatal("cancelled child admitted")
	}
}

func TestSQLiteChangeCancellationDrainsStartedChild(t *testing.T) {
	path := filepath.Join(sqliteChangePrivateDir(t), "app.sqlite")
	m := sqliteChangeMigration(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<10000) INSERT INTO items(name) SELECT printf('%01024d',x) FROM n")
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	source, err := openPathNoFollow(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	dir, err := openPathNoFollow(sqliteChangePrivateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	c, err := sqliteChangeCreate(dir, "app.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	private := sqliteChangePrivateFixture(t, source, "app.sqlite")
	go func() {
		_, err := sqliteChangeLaunch(ctx, private, dir, c.files, sqliteChangeHelperInput{Filename: "app.sqlite", Limits: sqliteChangeTestLimits(), Migration: m})
		done <- err
	}()
	pid := sqliteChangeWaitChild(t, done)
	cancel()
	if err = <-done; err == nil {
		t.Fatal("cancelled child reported success")
	}
	if err = unix.Kill(pid, 0); !errors.Is(err, unix.ESRCH) {
		t.Fatal("child not drained", pid, err)
	}
	if err = c.cleanup(); err != nil {
		t.Fatal(err)
	}
}

func sqliteChangeWaitChild(t *testing.T, done <-chan error) int {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			t.Fatal("child ended before cancellation control", err)
		case <-deadline.C:
			t.Fatal("helper did not start")
		case <-ticker.C:
		}
		pid := sqliteChangeChildPID()
		if pid != 0 {
			return pid
		}
	}
}
func sqliteChangeChildPID() int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		if sqliteChangeIsChild(pid) {
			return pid
		}
	}
	return 0
}
func sqliteChangeIsChild(pid int) bool {
	base := filepath.Join("/proc", strconv.Itoa(pid))
	cmd, err := os.ReadFile(base + "/cmdline") //nolint:gosec // Numeric procfs PID inspected only for this test's child.
	if err != nil || !strings.Contains(string(cmd), "\x00"+sqliteChangeHelperArg+"\x00") {
		return false
	}
	raw, err := os.ReadFile(base + "/status") //nolint:gosec // Numeric procfs PID.
	return err == nil && strings.Contains(string(raw), "PPid:\t"+strconv.Itoa(os.Getpid())+"\n")
}

type sqliteChangeOutput struct {
	mu       sync.Mutex
	raw      []byte
	exceeded bool
}

func (o *sqliteChangeOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(p) > 8192-len(o.raw) {
		o.exceeded = true
		return len(p), nil
	}
	o.raw = append(o.raw, p...)
	return len(p), nil
}
