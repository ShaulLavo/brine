//go:build unix

package cli

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// TestCloseOnHangupHelper installs the handler with a closer that records its
// call, then waits for its parent to send SIGHUP.
func TestCloseOnHangupHelper(t *testing.T) {
	if !slices.Contains(os.Args, "BRINE_HANGUP_HELPER=1") {
		return
	}
	marker := os.Args[len(os.Args)-1]
	if slices.Contains(os.Args, "ignored") {
		signal.Ignore(syscall.SIGHUP)
	}
	// #nosec G703 -- The parent passes an exact marker under its t.TempDir.
	closeOnHangup(func() error { return os.WriteFile(marker, []byte("closed"), 0600) })
	// #nosec G703 -- The parent passes an exact marker under its t.TempDir.
	if err := os.WriteFile(marker+".ready", nil, 0600); err != nil {
		os.Exit(2)
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestCloseOnHangupClosesThenEndsBySignal(t *testing.T) {
	cmd, marker := startHangupHelper(t, "default")
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	err := waitHelper(t, cmd)
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !ok || !status.Signaled() || status.Signal() != syscall.SIGHUP {
		t.Fatalf("helper did not end by SIGHUP: %v", err)
	}
	// #nosec G304 -- Exact disposable marker under t.TempDir.
	if data, err := os.ReadFile(marker); err != nil || string(data) != "closed" {
		t.Fatal("SIGHUP ended the helper before the session closed", err)
	}
}

func TestCloseOnHangupKeepsInheritedIgnore(t *testing.T) {
	cmd, marker := startHangupHelper(t, "ignored")
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err, ended := waitFor(cmd, 300*time.Millisecond); ended {
		t.Fatal("ignored SIGHUP ended the helper", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ignored SIGHUP closed the session", err)
	}
}

func startHangupHelper(t *testing.T, mode string) (*exec.Cmd, string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "closed")
	// #nosec G204 G702 -- Re-executes this test binary with a fixed helper selection.
	cmd := exec.Command(os.Args[0], "-test.run=^TestCloseOnHangupHelper$", "--", "BRINE_HANGUP_HELPER=1", mode, marker)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The waitFor goroutine reaps the helper once it is killed.
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker + ".ready"); err == nil {
			return cmd, marker
		}
		if time.Now().After(deadline) {
			t.Fatal("helper never installed its hangup handler")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitHelper(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	err, ended := waitFor(cmd, 5*time.Second)
	if !ended {
		t.Fatal("helper survived SIGHUP")
	}
	return err
}

// waitFor reports whether the helper exited within limit.
func waitFor(cmd *exec.Cmd, limit time.Duration) (error, bool) {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err, true
	case <-time.After(limit):
		return nil, false
	}
}
