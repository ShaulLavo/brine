//go:build linux

package dropops

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

func TestRealShortWriteThenJournaledContinuation(t *testing.T) {
	e := newExecutor(t)
	data := []byte("payload")
	upload, done := startUpload(t, e, data)
	if _, err := e.Store.BeginDropChunk(t.Context(), upload, e.Jobs.Requester, store.DropChunk{Offset: 0, Length: 7, Digest: hash(data)}); err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestDropShortWriteProcess$")
	child.Env = append(os.Environ(), "BRINE_DROP_SHORT_WRITE=1", "BRINE_DROP_INPUT="+filepath.Join(e.Files.root.Name(), "uploads", upload, "input"))
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatal(string(output), err)
	}
	u, err := e.Store.ReadDropUpload(t.Context(), upload)
	if err != nil || u.CommittedLength != 0 {
		t.Fatal("short write committed", u, err)
	}
	files, err := e.uploadFiles(t.Context(), upload)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := e.Files.archive(upload, files)
	if err != nil {
		t.Fatal(err)
	}
	info, err := archive.Stat()
	_ = archive.Close()
	if err != nil || info.Size() != 3 {
		t.Fatal("no real short tail", info, err)
	}
	if _, err = e.Chunk(t.Context(), upload, e.Jobs.Requester, 0, data, hash(data)); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}
func TestDropShortWriteProcess(t *testing.T) {
	if os.Getenv("BRINE_DROP_SHORT_WRITE") != "1" {
		return
	}
	fd, err := unix.Open(os.Getenv("BRINE_DROP_INPUT"), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(fd), "owned-upload")
	defer func() { _ = file.Close() }()
	signal.Ignore(unix.SIGXFSZ)
	if err = unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: 3, Max: 3}); err != nil {
		t.Fatal(err)
	}
	// Some filesystems reject an oversized pwrite atomically. Force the actual
	// durable prefix first, then have the kernel reject the remainder. The task
	// ledger must still be uncommitted across this partial-append failure.
	n, err := file.WriteAt([]byte("pay"), 0)
	if n != 3 || err != nil {
		t.Fatal(n, err)
	}
	n, err = file.WriteAt([]byte("load"), 3)
	if n != 0 || !errors.Is(err, unix.EFBIG) {
		t.Fatal("kernel did not reject append remainder", n, err)
	}
	if err = file.Sync(); err != nil {
		t.Fatal(err)
	}
}
