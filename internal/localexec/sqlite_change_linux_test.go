//go:build linux

package localexec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func init() {
	if len(os.Args) != 2 || os.Args[1] != SQLiteChangeHelperArgument {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, SQLiteChangeHelperInputLimit+1))
	if err != nil || os.Getenv("BRINE_AUTHENTICATED") != "" {
		os.Exit(6)
	}
	switch string(raw) {
	case "short":
		_, _ = os.Stdout.WriteString("{")
	case "fail":
		_, _ = os.Stdout.WriteString("refused")
		os.Exit(9)
	case "overflow":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), 8193))
	case "block":
		time.Sleep(time.Minute)
	default:
		_, _ = os.Stdout.WriteString("ok")
	}
	os.Exit(0)
}
func sqliteChangeCapabilitiesFixture(t *testing.T) SQLiteChangeCapabilities {
	t.Helper()
	input, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	output, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := make([]*os.File, 3)
	for i, name := range []string{"candidate", "journal", "shm"} {
		files[i], err = os.OpenFile(filepath.Join(t.TempDir(), name), os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0600) //nolint:gosec // Owned temporary descriptor fixture.
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = input.Close()
		_ = output.Close()
		for _, f := range files {
			_ = f.Close()
		}
	})
	return SQLiteChangeCapabilities{Input: input, Output: output, Candidate: files[0], Journal: files[1], SHM: files[2]}
}
func TestSQLiteChangeLauncherClosedCapabilitiesAndOutput(t *testing.T) {
	c := sqliteChangeCapabilitiesFixture(t)
	t.Setenv("BRINE_AUTHENTICATED", "not-authority")
	for _, payload := range []string{"ok", "short", "fail", "overflow"} {
		output, err := SQLiteChangeHelper(t.Context(), c, []byte(payload))
		sqliteChangeCheckLauncherOutput(t, payload, output.Capture, err)
	}
	if _, err := SQLiteChangeHelper(t.Context(), SQLiteChangeCapabilities{}, []byte("ok")); err == nil {
		t.Fatal("missing descriptors accepted")
	}
	if _, err := SQLiteChangeHelper(t.Context(), c, make([]byte, SQLiteChangeHelperInputLimit+1)); err == nil {
		t.Fatal("oversized stdin accepted")
	}
}
func sqliteChangeCheckLauncherOutput(t *testing.T, payload string, output Capture, err error) {
	t.Helper()
	switch payload {
	case "ok":
		if err != nil || output.Stdout != "ok" {
			t.Fatal(output, err)
		}
	case "short":
		if err != nil || output.Stdout != "{" {
			t.Fatal("short stdout discarded", output, err)
		}
	case "fail":
		if err == nil || output.Stdout != "refused" {
			t.Fatal("failure lost", output, err)
		}
	case "overflow":
		if err == nil || !output.Overflow || len(output.Stdout) > 8192 {
			t.Fatal("truncation admitted", output, err)
		}
	}
}
func TestSQLiteChangeLauncherCancellationAndWritableFDRefusal(t *testing.T) {
	c := sqliteChangeCapabilitiesFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := SQLiteChangeHelper(ctx, c, []byte("block")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	writable, err := os.OpenFile(filepath.Join(t.TempDir(), "write"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writable.Close() }()
	c.Journal = writable
	if _, err = SQLiteChangeHelper(t.Context(), c, []byte("ok")); err == nil {
		t.Fatal("inherited writable file accepted")
	}
}
