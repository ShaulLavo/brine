package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A host command blocked on stdin must still end on SIGHUP. Only client
// commands that own a ControlMaster session observe the hangup, and they
// re-raise it after closing the session.
func TestBinaryHostCommandStillEndsOnHangup(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	defer func() { _ = writer.Close() }()
	cmd := exec.Command(commandTestBinary, "host", "enrollment")
	cmd.Stdin = reader
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	finished := false
	defer func() {
		if !finished {
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	// A partial request keeps ReadAll blocked with the writer still open.
	if _, err := writer.Write([]byte("{")); err != nil {
		t.Fatal(err)
	}
	waitConsumed(t, reader)
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		finished = true
		var exit *exec.ExitError
		status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
		if !errors.As(err, &exit) || !ok || !status.Signaled() || status.Signal() != syscall.SIGHUP {
			t.Fatalf("host command did not end by SIGHUP: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("host command blocked on stdin survived SIGHUP")
	}
}

// waitConsumed waits until the child has read everything written so far.
func waitConsumed(t *testing.T, reader *os.File) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pending, err := unix.IoctlGetInt(int(reader.Fd()), unix.TIOCINQ)
		if err != nil {
			t.Fatal(err)
		}
		if pending == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("host command never started reading stdin")
}
