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
// call. In "default" and "ignored" modes it reports ready once installed and
// waits for its parent's SIGHUP. In "closing" mode it tears down normally and
// reports ready from inside Close, which then waits for the parent's release.
func TestCloseOnHangupHelper(t *testing.T) {
	if !slices.Contains(os.Args, "BRINE_HANGUP_HELPER=1") {
		return
	}
	marker := os.Args[len(os.Args)-1]
	if slices.Contains(os.Args, "ignored") {
		signal.Ignore(syscall.SIGHUP)
	}
	closing := slices.Contains(os.Args, "closing")
	closeNow := closeOnHangup(func() error {
		if closing {
			reportHelperReady(marker)
			awaitHelperRelease(marker)
		}
		// #nosec G703 -- The parent passes an exact marker under its t.TempDir.
		return os.WriteFile(marker, []byte("closed"), 0600)
	})
	if closing {
		_ = closeNow()
		os.Exit(0)
	}
	reportHelperReady(marker)
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func reportHelperReady(marker string) {
	// #nosec G703 -- The parent passes an exact marker under its t.TempDir.
	if err := os.WriteFile(marker+".ready", nil, 0600); err != nil {
		os.Exit(2)
	}
}

// awaitHelperRelease blocks Close until the parent creates the release file.
func awaitHelperRelease(marker string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		// #nosec G703 -- The parent passes an exact marker under its t.TempDir.
		if _, err := os.Stat(marker + ".release"); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	os.Exit(3)
}

type hangupHelper struct {
	cmd    *exec.Cmd
	marker string
	done   chan error
}

func TestCloseOnHangupClosesThenEndsBySignal(t *testing.T) {
	helper := startHangupHelper(t, "default")
	if err := helper.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	helper.assertClosedThenHungUp(t)
}

// A hangup while normal teardown is closing the session must wait for Close
// to finish, then still end the process by SIGHUP.
func TestCloseOnHangupDuringCloseFinishesClose(t *testing.T) {
	helper := startHangupHelper(t, "closing")
	// The helper reported ready from inside Close, so this hangup lands mid-Close.
	if err := helper.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	// Give the signal time to arrive; an unhandled SIGHUP would end the helper
	// here, before Close writes the closed marker.
	time.Sleep(200 * time.Millisecond)
	if err := os.WriteFile(helper.marker+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	helper.assertClosedThenHungUp(t)
}

func TestCloseOnHangupKeepsInheritedIgnore(t *testing.T) {
	helper := startHangupHelper(t, "ignored")
	if err := helper.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err, ended := helper.waitFor(300 * time.Millisecond); ended {
		t.Fatal("ignored SIGHUP ended the helper", err)
	}
	if _, err := os.Stat(helper.marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ignored SIGHUP closed the session", err)
	}
}

func (h *hangupHelper) assertClosedThenHungUp(t *testing.T) {
	t.Helper()
	err, ended := h.waitFor(5 * time.Second)
	if !ended {
		t.Fatal("helper survived SIGHUP")
	}
	status, ok := h.cmd.ProcessState.Sys().(syscall.WaitStatus)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !ok || !status.Signaled() || status.Signal() != syscall.SIGHUP {
		t.Fatalf("helper did not end by SIGHUP: %v", err)
	}
	// #nosec G304 -- Exact disposable marker under t.TempDir.
	if data, err := os.ReadFile(h.marker); err != nil || string(data) != "closed" {
		t.Fatal("SIGHUP ended the helper before the session closed", err)
	}
}

// startHangupHelper starts the helper with one Wait owner, so cleanup always
// kills and reaps it, even when readiness never arrives.
func startHangupHelper(t *testing.T, mode string) *hangupHelper {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "closed")
	// #nosec G204 G702 -- Re-executes this test binary with a fixed helper selection.
	cmd := exec.Command(os.Args[0], "-test.run=^TestCloseOnHangupHelper$", "--", "BRINE_HANGUP_HELPER=1", mode, marker)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	helper := &hangupHelper{cmd: cmd, marker: marker, done: make(chan error, 1)}
	exited := make(chan struct{})
	go func() {
		helper.done <- cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker + ".ready"); err == nil {
			return helper
		}
		if time.Now().After(deadline) {
			t.Fatal("helper never reported ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitFor reports whether the helper exited within limit. Its exit status is
// delivered once, so only one wait may observe the exit.
func (h *hangupHelper) waitFor(limit time.Duration) (error, bool) {
	select {
	case err := <-h.done:
		return err, true
	case <-time.After(limit):
		return nil, false
	}
}
