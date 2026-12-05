//go:build linux

package host

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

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

// lockDescription opens a fresh description of the admission lock file, as an
// updater does before it asks for the exclusive lease.
func lockDescription(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Open(filepath.Join(admissionRoot, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// updaterLease takes the exclusive admission lease the way the root updater
// does and returns the locked description it hands the staging child.
func updaterLease(t *testing.T) *os.File {
	t.Helper()
	f := lockDescription(t)
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal("updater could not take the exclusive lease", err)
	}
	return f
}

// inherit duplicates a description the way fork hands it to a child.
func inherit(t *testing.T, f *os.File) *os.File {
	t.Helper()
	fd, err := unix.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	child := os.NewFile(uintptr(fd), "inherited lease")
	t.Cleanup(func() { _ = child.Close() })
	return child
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
	lease := updaterLease(t)
	if err := stageUpgradeStore(t.Context(), dir, int(lease.Fd())); !errors.Is(err, ErrUpgradeUnfenced) {
		t.Fatal("staged with admission open", err)
	}
	assertNoStage(t, dir)
}

func TestStageUpgradeStoreRefusesWithoutTheHandedLease(t *testing.T) {
	dir := stagingStore(t)
	setAdmissionMarker(t, false)
	if err := stageUpgradeStore(t.Context(), dir, 1000); !errors.Is(err, ErrUpgradeUnfenced) {
		t.Fatal("staged with no descriptor handed", err)
	}
	if err := stageUpgradeStore(t.Context(), dir, int(lockDescription(t).Fd())); !errors.Is(err, ErrUpgradeUnfenced) {
		t.Fatal("staged on an unlocked lock-file descriptor", err)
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
	if err := stageUpgradeStore(t.Context(), dir, int(lockDescription(t).Fd())); !errors.Is(err, ErrUpgradeUnfenced) {
		t.Fatal("staged under a worker's shared lease", err)
	}
	assertNoStage(t, dir)
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stageUpgradeStore(t.Context(), dir, int(updaterLease(t).Fd())); err != nil {
		t.Fatal("fenced staging failed", err)
	}
}

// Updater A hands its locked lease to a staging child and is killed before the
// child runs. The child keeps the lease, so retry updater B cannot take it and
// no child B can stage until the stale child has finished and exited; a child
// handed any description B could open meanwhile is refused and leaves the
// stale child's staging files alone. What B publishes was staged under B's own
// lease.
func TestStaleStageChildCannotInterleaveWithRetry(t *testing.T) {
	dir := stagingStore(t)
	setAdmissionMarker(t, false)
	updaterA := updaterLease(t)
	childA := inherit(t, updaterA)
	if err := updaterA.Close(); err != nil {
		t.Fatal(err)
	}
	updaterB := lockDescription(t)
	if err := unix.Flock(int(updaterB.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatal("retry took the lease while the stale child held it", err)
	}
	stage := filepath.Join(dir, store.UpgradeStageName)
	if err := os.WriteFile(stage, []byte("stale stage in progress"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := stageUpgradeStore(t.Context(), dir, int(inherit(t, updaterB).Fd())); !errors.Is(err, ErrUpgradeUnfenced) {
		t.Fatal("retry child staged beside the stale child", err)
	}
	raw, err := os.ReadFile(stage) // #nosec G304 -- This test's private store directory.
	if err != nil || string(raw) != "stale stage in progress" {
		t.Fatal("retry child touched the stale child's files", string(raw), err)
	}
	if err := os.Remove(stage); err != nil {
		t.Fatal(err)
	}
	if err := stageUpgradeStore(t.Context(), dir, int(childA.Fd())); err != nil {
		t.Fatal("stale child with the inherited lease failed", err)
	}
	if err := childA.Close(); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(updaterB.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal("retry could not take the lease after the stale child exited", err)
	}
	if err := stageUpgradeStore(t.Context(), dir, int(inherit(t, updaterB).Fd())); err != nil {
		t.Fatal("retry child with the retry's lease failed", err)
	}
}
