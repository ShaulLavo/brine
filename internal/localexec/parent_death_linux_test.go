package localexec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestStartProcessOwnerHelper starts one owned process the way a ControlMaster
// is started, then blocks until its own parent kills it.
func TestStartProcessOwnerHelper(t *testing.T) {
	if !slices.Contains(os.Args, "BRINE_OWNER_HELPER=1") {
		return
	}
	pidfile := os.Args[len(os.Args)-1]
	_, err := (ExecRunner{}).StartProcess(context.Background(), Command{
		Path:        "/bin/sh",
		Args:        []string{"-c", `echo $$ > "$0"; exec sleep 30`, pidfile},
		OutputLimit: 256,
	})
	if err != nil {
		os.Exit(2)
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestStartProcessStopsWhenOwnerIsKilled(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "pid")
	// #nosec G204 G702 -- Re-executes this test binary with a fixed helper selection.
	owner := exec.Command(os.Args[0], "-test.run=^TestStartProcessOwnerHelper$", "--", "BRINE_OWNER_HELPER=1", pidfile)
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = owner.Process.Kill()
		_ = owner.Wait()
	})
	pid := waitOwnedPID(t, pidfile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if !processRunning(t, pid) {
		t.Fatal("owned process was not running before its owner died")
	}
	// SIGKILL skips every deferred cleanup, like an OOM kill.
	if err := owner.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = owner.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for processRunning(t, pid) {
		if time.Now().After(deadline) {
			t.Fatal("owned process outlived its killed owner")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitOwnedPID(t *testing.T, pidfile string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		// #nosec G304 -- Exact disposable helper PID file under t.TempDir.
		raw, err := os.ReadFile(pidfile)
		if err == nil && strings.HasSuffix(string(raw), "\n") {
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || pid <= 0 {
				t.Fatal("invalid owned process ID", string(raw))
			}
			return pid
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("owner helper did not start its process")
	return 0
}
