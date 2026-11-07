//go:build linux

package replication

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"golang.org/x/sys/unix"
)

type stoppedRecorder struct {
	calls   []string
	running bool
}

func (r *stoppedRecorder) Execute(_ context.Context, c localexec.Command) (localexec.Result, error) {
	line := c.Path + " " + strings.Join(c.Args, " ")
	r.calls = append(r.calls, line)
	if c.Path != "/usr/bin/systemctl" {
		return localexec.Result{}, errors.New("unexpected executable")
	}
	if len(c.Args) == 2 && c.Args[1] == "daemon-reload" {
		return localexec.Result{}, nil
	}
	if len(c.Args) != 4 || c.Args[1] != "show" {
		return localexec.Result{}, errors.New("forbidden unit effect")
	}
	if r.running {
		return localexec.Result{Stdout: "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=23\nControlPID=0\nControlGroup=/replica\nJob=\n"}, nil
	}
	return localexec.Result{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\nMainPID=0\nControlPID=0\nControlGroup=\nJob=\n"}, nil
}
func TestSQLiteChangeStoppedReplacementNeverStarts(t *testing.T) {
	p, before := publisherFixture(t)
	if err := p.Publish(t.Context(), before); err != nil {
		t.Fatal(err)
	}
	after := before
	after.Service = append([]byte{}, before.Service...)
	after.Service = append(after.Service, []byte("EnvironmentFile=/private/new-epoch.env\n")...)
	recorder := &stoppedRecorder{}
	session, err := localexec.NewSession(recorder, uint32(os.Geteuid()), "/", time.Minute) //nolint:gosec // Test UID.
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = p.ReplaceStopped(t.Context(), session, before, after); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range recorder.calls {
		if strings.Contains(call, " show ") || strings.HasSuffix(call, " daemon-reload") {
			continue
		}
		t.Fatalf("forbidden effect %q", call)
	}
	raw, err := os.ReadFile(after.ServicePath)
	if err != nil || string(raw) != string(after.Service) {
		t.Fatal("wrong installed bytes", err)
	}
	recorder.running = true
	if err = p.ReplaceStopped(t.Context(), session, before, after); err == nil {
		t.Fatal("running replica admitted")
	}
}

func TestSQLiteChangeAdoptedUnitRequiresFileThenParentSync(t *testing.T) {
	p, a := publisherFixture(t)
	if err := p.Publish(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(a.Service)
	beforeHash := hex.EncodeToString(sum[:])
	for fault := 1; fault <= 2; fault++ {
		seen := []bool{}
		p.sync = sqliteChangeFailSync(&seen, fault)
		if err := p.ReplaceService(t.Context(), a, beforeHash); err == nil {
			t.Fatal("sync fault ignored", fault)
		}
		if len(seen) != fault || !seen[0] || fault == 2 && seen[1] {
			t.Fatal("adoption did not sync file before parent", seen)
		}
	}
}

func sqliteChangeFailSync(seen *[]bool, fault int) func(int) error {
	return func(fd int) error {
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			return err
		}
		*seen = append(*seen, stat.Mode&unix.S_IFMT == unix.S_IFREG)
		if len(*seen) == fault {
			return unix.EIO
		}
		return unix.Fsync(fd)
	}
}
