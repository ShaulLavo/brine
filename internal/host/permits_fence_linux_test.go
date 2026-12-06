//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"

	"github.com/ShaulLavo/brine/internal/admission"
	"github.com/ShaulLavo/brine/internal/replication"
)

// setUpgradeFence closes or reopens the admission marker the way the host
// upgrade does, through admission.Directory.SetOpen as root.
func setUpgradeFence(t *testing.T, open bool) {
	t.Helper()
	original := os.Geteuid()
	if err := syscall.Seteuid(0); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syscall.Seteuid(original); err != nil {
			t.Fatal(err)
		}
	}()
	directory, err := admission.OpenDirectory(admissionRoot)
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(directory.SetOpen(context.Background(), open), directory.Close())
	if err != nil {
		t.Fatal(err)
	}
}

// A persistent app's ExecStartPre writer permit opens the store through the
// admission gate. While an upgrade holds the fence, a restart fails closed;
// once the upgrade reopens admission, an explicit start is permitted again.
func TestUpgradeFenceRefusesWriterPermitUntilReopen(t *testing.T) {
	r := newSQLitePrepRig(t, []string{"v1", "v2"}, "v2")
	t.Cleanup(func() { setUpgradeFence(t, true) })
	permit := func() error {
		runtime, err := openPermits(t.Context(), r.root, sqlitePrepWriterEvidence{})
		if err != nil {
			return err
		}
		defer func() { _ = runtime.Close() }()
		return replication.WriterPermit(t.Context(), runtime.Reader, string(r.database.IncarnationID))
	}
	if err := permit(); err != nil {
		t.Fatal("open admission refused the committed writer", err)
	}
	setUpgradeFence(t, false)
	if err := permit(); !errors.Is(err, replication.ErrPermit) {
		t.Fatal("writer permitted while the upgrade fence is up", err)
	}
	setUpgradeFence(t, true)
	if err := permit(); err != nil {
		t.Fatal("writer refused after the upgrade reopened admission", err)
	}
}
