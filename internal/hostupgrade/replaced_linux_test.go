//go:build linux

package hostupgrade

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

const (
	staleHelperRootEnv   = "BRINE_STALE_HELPER_ROOT"
	staleHelperBinaryEnv = "BRINE_STALE_HELPER_BINARY"
	staleHelperIgnoreEnv = "BRINE_STALE_HELPER_IGNORE_TERM"
	staleWriteKey        = "stale-v0177-write"
)

// TestStaleV0177HelperProcess simulates an already-started pre-D2b dispatcher
// parked before its first admission lease. Once the binary at its path is
// replaced, it polls for admission to reopen without checking its own inode
// and attempts to write to the replacement store.
func TestStaleV0177HelperProcess(t *testing.T) {
	root := os.Getenv(staleHelperRootEnv)
	if root == "" {
		t.Skip("helper process")
	}
	if os.Getenv(staleHelperIgnoreEnv) == "1" {
		signal.Ignore(syscall.SIGTERM)
	}
	binaryPath := os.Getenv(staleHelperBinaryEnv)
	if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
		t.Fatal(err)
	}
	waitForBinaryReplace(t, binaryPath)
	attemptStaleStoreWrite(t, &testHost{root: root})
}

func waitForBinaryReplace(t *testing.T, binaryPath string) {
	t.Helper()
	running, err := os.Stat("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	for {
		// #nosec G703 -- Test helper inspects the temp fixture binary path passed by the parent test.
		installed, err := os.Stat(binaryPath)
		if err == nil && !os.SameFile(running, installed) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func attemptStaleStoreWrite(t *testing.T, host *testHost) {
	t.Helper()
	for {
		lease, err := host.lease()
		if err != nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		s, err := store.OpenReadWrite(context.Background(), host.path("state"))
		if err != nil {
			_ = lease.Close()
			t.Fatal(err)
		}
		_, _, writeErr := s.CreateOperation(context.Background(), ops.Intent{Kind: ops.Reconcile}, "deploy", staleWriteKey)
		_ = errors.Join(s.Close(), lease.Close())
		if writeErr != nil {
			t.Fatal(writeErr)
		}
		return
	}
}

func copyExecutable(t *testing.T, dst string) {
	t.Helper()
	// #nosec G304 G703 -- Copies this test binary into a test temp directory.
	in, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	// #nosec G302 G304 -- Executable test binary copy inside t.TempDir.
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(out, in)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		t.Fatal(err)
	}
}

type staleChild struct {
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
}

func startStaleV0177Child(t *testing.T, f *fixture, binaryPath string, ignoreTerm bool) *staleChild {
	t.Helper()
	copyExecutable(t, binaryPath)
	// #nosec G204 -- Executes a copy of this test binary with fixed test flags.
	cmd := exec.Command(binaryPath, "-test.run=^TestStaleV0177HelperProcess$", "-test.count=1")
	env := append(os.Environ(), staleHelperRootEnv+"="+f.host.root, staleHelperBinaryEnv+"="+binaryPath)
	if ignoreTerm {
		env = append(env, staleHelperIgnoreEnv+"=1")
	}
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child := &staleChild{cmd: cmd, done: make(chan struct{})}
	go func() {
		child.waitErr = cmd.Wait()
		close(child.done)
	}()
	t.Cleanup(func() { child.stop() })
	waitChildReady(t, stdout, child)
	return child
}

func (c *staleChild) stop() {
	select {
	case <-c.done:
		return
	default:
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	<-c.done
}

func waitChildReady(t *testing.T, stdout io.Reader, child *staleChild) {
	t.Helper()
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- line
	}()
	select {
	case line := <-ready:
		if line != "ready\n" {
			t.Fatalf("unexpected helper ready line: %q", line)
		}
	case <-child.done:
		t.Fatalf("helper exited before ready: %v", child.waitErr)
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for stale helper to start")
	}
}

func assertStaleChildSignaled(t *testing.T, child *staleChild, want syscall.Signal) {
	t.Helper()
	select {
	case <-child.done:
		var exit *exec.ExitError
		if !errors.As(child.waitErr, &exit) {
			t.Fatalf("stale child exited cleanly instead of being stopped by %v: %v", want, child.waitErr)
		}
		status, ok := exit.Sys().(syscall.WaitStatus)
		if !ok || !status.Signaled() || status.Signal() != want {
			t.Fatalf("stale child wait status=%v, want signal %v", status, want)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("stale child was not stopped by %v", want)
	}
}

func assertNoStaleWrite(t *testing.T, stateDir string) {
	t.Helper()
	s, err := store.OpenReadOnly(t.Context(), stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	unfinished, err := s.ListUnfinished(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(unfinished) != 0 {
		t.Fatalf("stale pre-upgrade process wrote to replacement store: %+v", unfinished)
	}
}

// A pre-D2b dispatcher started from the old binary before publish does not
// check its own inode on reopen. Both normal upgrade and still-closed
// Committed recovery must stop it before admission reopens.
func TestUpgradeDrainsStaleV0177ProcessBeforeReopen(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		f := setup(t, t.TempDir(), newBinary)
		child := startStaleV0177Child(t, f, f.engine.Paths.Binary, false)
		outcome, err := f.engine.Run(t.Context(), f.req)
		if err != nil || !outcome.Changed {
			t.Fatal(outcome, err)
		}
		assertStaleChildSignaled(t, child, syscall.SIGTERM)
		assertNoStaleWrite(t, f.engine.Paths.StateDir)
		assertPair(t, f, true)
	})
	t.Run("committed_recovery_closed", func(t *testing.T) {
		f := setup(t, t.TempDir(), newBinary)
		child := startStaleV0177Child(t, f, f.engine.Paths.Binary, false)
		f.engine.Fault = faultAt("journal_renamed:" + string(Committed))
		_, err := f.engine.Run(t.Context(), f.req)
		code, details := upgradeCode(t, err)
		if code != result.RecoveryRequired || details == nil || details.Step != StepVerify {
			t.Fatal("expected committed journal fault", err)
		}
		assertFencedWithBackups(t, f, Committed)
		if err := syscall.Kill(child.cmd.Process.Pid, 0); err != nil {
			t.Fatalf("stale child died before committed recovery: %v", err)
		}
		rerun := reloadStaged(t, f, newBinary)
		outcome, err := rerun.engine.Run(t.Context(), rerun.req)
		if err != nil || !outcome.Changed {
			t.Fatal("committed recovery", outcome, err)
		}
		assertStaleChildSignaled(t, child, syscall.SIGTERM)
		assertNoStaleWrite(t, rerun.engine.Paths.StateDir)
		assertPair(t, rerun, true)
	})
	t.Run("sigkill_escalation", func(t *testing.T) {
		f := setup(t, t.TempDir(), newBinary)
		f.engine.DrainTimeout = 2 * time.Second
		child := startStaleV0177Child(t, f, f.engine.Paths.Binary, true)
		outcome, err := f.engine.Run(t.Context(), f.req)
		if err != nil || !outcome.Changed {
			t.Fatal(outcome, err)
		}
		assertStaleChildSignaled(t, child, syscall.SIGKILL)
		assertNoStaleWrite(t, f.engine.Paths.StateDir)
		assertPair(t, f, true)
	})
}

func TestUpgradeFailsClosedWhenProcCannotBeInspected(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	f.host.procRoot = filepath.Join(t.TempDir(), "missing-proc")
	_, err := f.engine.Run(t.Context(), f.req)
	code, details := upgradeCode(t, err)
	if code != result.UpgradeUnverified || details == nil || details.Step != StepReopen {
		t.Fatalf("expected fail-closed reopen error, got %v", err)
	}
	assertFencedWithBackups(t, f, Committed)
	rerun := reloadStaged(t, f, newBinary)
	if _, err := rerun.engine.Run(t.Context(), rerun.req); err != nil {
		t.Fatal("rerun after /proc restored", err)
	}
	assertPair(t, rerun, true)
}

func TestDrainReplacedIgnoresUnrelatedProcesses(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	unrelated := filepath.Join(t.TempDir(), "other-service")
	child := startStaleV0177Child(t, f, unrelated, false)
	if err := os.Remove(unrelated); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.Run(t.Context(), f.req); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(child.cmd.Process.Pid, 0); err != nil {
		t.Fatalf("drainReplaced stopped an unrelated process: %v", err)
	}
	assertPair(t, f, true)
}

func TestStrictDrainReplacedFailsClosedOnRunnerExePermissionError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores mode 0000 permission error on synthetic proc fixture")
	}
	procRoot := t.TempDir()
	pidDir := filepath.Join(procRoot, "424242")
	if err := os.MkdirAll(pidDir, 0700); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	status := fmt.Sprintf("Name:\tbrine\nState:\tS (sleeping)\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	if err := os.WriteFile(filepath.Join(pidDir, "status"), []byte(status), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/local/bin/brine (deleted)", filepath.Join(pidDir, "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(pidDir, 0000); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Restores directory permissions inside t.TempDir so cleanup can remove it.
	t.Cleanup(func() { _ = os.Chmod(pidDir, 0700) })

	f := setup(t, t.TempDir(), newBinary)
	f.host.procRoot = procRoot
	f.host.strictProc = true
	_, err := f.engine.Run(t.Context(), f.req)
	code, details := upgradeCode(t, err)
	if code != result.UpgradeUnverified || details == nil || details.Step != StepReopen {
		t.Fatalf("expected fail-closed reopen error on strict proc permission error, got %v", err)
	}
	assertFencedWithBackups(t, f, Committed)
}
