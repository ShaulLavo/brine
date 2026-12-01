package localexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStartProcessKillReapsAndBoundsStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell fixture")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "hold.sh")
	body := "#!/bin/sh\nprintf '%s' '" + strings.Repeat("x", 200) + "TAIL' >&2\n/bin/sleep 30\n"
	// #nosec G306 -- Private executable shell fixture inside t.TempDir.
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	proc, err := (ExecRunner{}).StartProcess(context.Background(), Command{
		Path:        script,
		OutputLimit: 32,
		StderrTail:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.HasSuffix(string(proc.Stderr()), "TAIL") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := string(proc.Stderr()); len(got) > 32 || !strings.HasSuffix(got, "TAIL") {
		_ = proc.Kill()
		t.Fatalf("stderr tail = %q (len=%d)", got, len(got))
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-proc.Done():
	default:
		t.Fatal("process not reaped after Kill")
	}
	if err := proc.Wait(); err == nil {
		t.Fatal("killed process reported nil Wait error")
	}
}

func TestStartProcessValidatesLimitAndContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (ExecRunner{}).StartProcess(context.Background(), Command{Path: "/bin/true"}); !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("expected ErrOutputLimit, got %v", err)
	}
	if _, err := (ExecRunner{}).StartProcess(ctx, Command{Path: "/bin/true", OutputLimit: 64}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
