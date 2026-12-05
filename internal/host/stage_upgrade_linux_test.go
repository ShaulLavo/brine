//go:build linux

package host

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ShaulLavo/brine/internal/admission"
	"github.com/ShaulLavo/brine/internal/store"
)

var upgradeStageFiles = []string{store.UpgradeStageName, store.UpgradeStageName + "-wal", store.UpgradeStageName + "-shm"}

// setAdmissionMarker writes the namespace's admission marker as root.
func setAdmissionMarker(t *testing.T, open bool) {
	t.Helper()
	original := os.Geteuid()
	if err := syscall.Seteuid(0); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"version":1,"open":false}`)
	if open {
		raw = []byte(`{"version":1,"open":true}`)
	}
	err := writeAdmissionFixture(raw)
	if restoreErr := syscall.Seteuid(original); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func stagingStore(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	s, err := openInitializedStore(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { setAdmissionMarker(t, true) })
	return dir
}

func exclusiveLease(t *testing.T) *admission.Lease {
	t.Helper()
	directory, err := admission.OpenDirectory(admissionRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = directory.Close() }()
	lease, err := directory.AcquireExclusive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return lease
}

func assertNoStage(t *testing.T, dir string) {
	t.Helper()
	for _, name := range upgradeStageFiles {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("refused staging touched", name, err)
		}
	}
}

func TestStageUpgradeStoreRefusesOpenAdmission(t *testing.T) {
	dir := stagingStore(t)
	if err := stageUpgradeStore(t.Context(), dir); !errors.Is(err, ErrUpgradeUnfenced) {
		t.Fatal("staged with admission open", err)
	}
	assertNoStage(t, dir)
}

func TestStageUpgradeStoreRefusesHeldLeases(t *testing.T) {
	dir := stagingStore(t)
	// An admitted worker holds a shared lease when admission closes.
	directory, err := admission.OpenDirectory(admissionRoot)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := directory.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_ = directory.Close()
	setAdmissionMarker(t, false)
	if err := stageUpgradeStore(t.Context(), dir); !errors.Is(err, ErrUpgradeUnfenced) {
		t.Fatal("staged under a worker's shared lease", err)
	}
	assertNoStage(t, dir)
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stageUpgradeStore(t.Context(), dir); err != nil {
		t.Fatal("fenced staging failed", err)
	}
}

// A stage still running for a killed updater holds the exclusive lease, so a
// retried stage refuses and cannot replace the first one's staging files.
func TestConcurrentStageCannotClobberStagingFiles(t *testing.T) {
	dir := stagingStore(t)
	setAdmissionMarker(t, false)
	first := exclusiveLease(t)
	stage := filepath.Join(dir, store.UpgradeStageName)
	if err := os.WriteFile(stage, []byte("first stage in progress"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := stageUpgradeStore(t.Context(), dir); !errors.Is(err, ErrUpgradeUnfenced) {
		t.Fatal("second stage ran beside the first", err)
	}
	raw, err := os.ReadFile(stage) // #nosec G304 -- This test's private store directory.
	if err != nil || string(raw) != "first stage in progress" {
		t.Fatal("second stage touched the first one's files", string(raw), err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stageUpgradeStore(t.Context(), dir); err != nil {
		t.Fatal("stage after the first released failed", err)
	}
}
