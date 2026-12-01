//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ShaulLavo/brine/internal/admission"
	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

func gateDirectory(t *testing.T) *admission.Directory {
	t.Helper()
	original := os.Geteuid()
	if err := syscall.Seteuid(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := syscall.Seteuid(original); err != nil {
			t.Error(err)
		}
	})
	// The administrative tests create root-owned stores below the synthetic
	// root-owned temp ancestor, not below a bound user-owned /work ancestor.
	t.Setenv("TMPDIR", "/tmp")
	t.Setenv("GOTMPDIR", "/tmp")
	directory, err := admission.OpenDirectory(admissionRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := directory.Close(); err != nil {
			t.Error(err)
		}
		if err := writeAdmissionFixture([]byte(`{"version":1,"open":true}`)); err != nil {
			t.Error(err)
		}
	})
	return directory
}

func closeGate(t *testing.T) {
	t.Helper()
	if err := writeAdmissionFixture([]byte(`{"version":1,"open":false}`)); err != nil {
		t.Fatal(err)
	}
}

func gateStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil { // #nosec G302 -- Private state directory, not a file.
		t.Fatal(err)
	}
	return dir
}

func TestAdmissionClosedRefusesEveryStoreMode(t *testing.T) {
	gateDirectory(t)
	closeGate(t)
	assertClosedGateModes(t, gateStateDir(t))
}

func assertClosedGateModes(t *testing.T, dir string) {
	t.Helper()
	for _, mode := range []stateMode{stateMutating, stateReadOnly, stateSnapshot, statePreview} {
		state, err := openState(t.Context(), dir, mode)
		if state != nil || !errors.Is(err, admission.ErrClosed) {
			t.Fatalf("mode %d: %v %v", mode, state, err)
		}
	}
	assertEmptyGateState(t, dir)
}

func TestAdmissionUnavailableDoesNotInitialize(t *testing.T) {
	for _, raw := range []string{"", `{"version":1,"open":true,"unknown":true}`} {
		testUnavailableGate(t, raw)
	}
}

func testUnavailableGate(t *testing.T, raw string) {
	t.Helper()
	directory := gateDirectory(t)
	_ = directory
	if err := os.WriteFile(filepath.Join(admissionRoot, "state.json"), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	} // #nosec G306 -- Protected namespace fixture.
	dir := gateStateDir(t)
	state, err := openState(t.Context(), dir, stateMutating)
	if state != nil || !errors.Is(err, admission.ErrUnavailable) {
		t.Fatal(state, err)
	}
	assertEmptyGateState(t, dir)
}

func TestAdmissionMissingStateAndLockFailClosed(t *testing.T) {
	for _, name := range []string{"state.json", "lock"} {
		testMissingGateArtifact(t, name)
	}
}

func testMissingGateArtifact(t *testing.T, name string) {
	t.Helper()
	gateDirectory(t)
	path := filepath.Join(admissionRoot, name)
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Rename(path+".saved", path); err != nil {
			t.Error(err)
		}
	}()
	dir := gateStateDir(t)
	state, err := openState(t.Context(), dir, stateMutating)
	if state != nil || !errors.Is(err, admission.ErrUnavailable) {
		t.Fatal(state, err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("gate recreated missing artifact", err)
	}
	assertEmptyGateState(t, dir)
}

func TestAdmissionStoreLifetimeRetainsLeaseThroughCancellation(t *testing.T) {
	gateDirectory(t)
	dir := gateStateDir(t)
	if err := store.Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	state, err := openState(ctx, dir, stateMutating)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	cancel()
	assertGateLock(t, "lock", true)
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	assertGateLock(t, "lock", false)
}

func assertGateLock(t *testing.T, name string, held bool) {
	t.Helper()
	fd, err := unix.Open(filepath.Join(admissionRoot, name), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	if held && !errors.Is(err, unix.EWOULDBLOCK) || !held && err != nil {
		t.Fatalf("%s held=%v: %v", name, held, err)
	}
}

func assertEmptyGateState(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("state files created", entries, err)
	}
}

func TestAdmissionInventoryEmptyAndClosed(t *testing.T) {
	gateDirectory(t)
	dir := gateStateDir(t)
	collector := inventoryCollector(make([]byte, 32), dir)
	value, err := collector.StateInventory(t.Context())
	if err != nil || value.Generation != 0 || value.Apps == nil || len(value.Apps) != 0 {
		t.Fatal(value, err)
	}
	assertEmptyGateState(t, dir)
	closeGate(t)
	if _, err := collector.StateInventory(t.Context()); !errors.Is(err, admission.ErrClosed) {
		t.Fatal(err)
	}
	assertEmptyGateState(t, dir)
}

func TestAdmissionUDPInitialStateRemainsExact(t *testing.T) {
	gateDirectory(t)
	dir := gateStateDir(t)
	held, err := readUDPGrantHeld(t.Context(), dir, "hello")
	if err != nil || held {
		t.Fatal(held, err)
	}
	assertEmptyGateState(t, dir)
	lock := filepath.Join(dir, "mutation.lock")
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if held, err = readUDPGrantHeld(t.Context(), dir, "hello"); err != nil || held {
		t.Fatal(held, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unknown"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = readUDPGrantHeld(t.Context(), dir, "hello"); err == nil {
		t.Fatal("unknown initial contents admitted")
	}
	closeGate(t)
	if _, err = readUDPGrantHeld(t.Context(), dir, "hello"); !errors.Is(err, admission.ErrClosed) {
		t.Fatal(err)
	}
}

func TestAdmissionClosedMetadataAndDiagnosticComposition(t *testing.T) {
	gateDirectory(t)
	closeGate(t)
	dir := gateStateDir(t)
	if _, err := (metadataStatus{dir: dir}).Operation(t.Context(), strings.Repeat("b", 32), 0); !errors.Is(err, admission.ErrClosed) {
		t.Fatal(err)
	}
	diagnostic, _ := diagnosticReaders(dir, nil)
	reader := diagnostic.(diagnose.Reader)
	if _, err := reader.Store.AppNames(t.Context()); !errors.Is(err, admission.ErrClosed) {
		t.Fatal(err)
	}
	value, err := (readinessControl{dir: dir}).Control(t.Context())
	if err != nil || value.State != "preview_unavailable" || value.QuickCheck.Value != nil {
		t.Fatal(value, err)
	}
	assertEmptyGateState(t, dir)
}

func TestAdmissionExclusiveBlocksUndoUntilRestrictedReaderCloses(t *testing.T) {
	ctx := t.Context()
	directory := gateDirectory(t)
	dir := gateStateDir(t)
	if err := store.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	proof, err := store.InspectInitializedStore(ctx, dir)
	if err != nil || proof == nil || proof.Partial {
		t.Fatalf("unexpected proof: %+v %v", proof, err)
	}

	// Open a real admitted restricted reader and hold a live SQLite read handle.
	reader, err := openState(ctx, dir, stateReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if _, err := reader.InventoryState(ctx); err != nil {
		t.Fatal(err)
	}

	// While the restricted reader holds its admission lease, undo's exclusive lease must refuse.
	if exclusive, err := directory.AcquireExclusive(ctx); exclusive != nil || !errors.Is(err, admission.ErrClosed) {
		if exclusive != nil {
			_ = exclusive.Close()
		}
		t.Fatalf("AcquireExclusive succeeded while restricted reader was open: %v %v", exclusive, err)
	}
	// Reader remains fully operational on the intact store.
	if _, err := reader.InventoryState(ctx); err != nil {
		t.Fatalf("reader failed after refused exclusive drain: %v", err)
	}

	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	exclusive, err := directory.AcquireExclusive(ctx)
	if err != nil {
		t.Fatalf("AcquireExclusive failed after reader closed: %v", err)
	}
	defer func() { _ = exclusive.Close() }()
	if err := store.RemoveInitializedStore(ctx, dir, *proof); err != nil {
		t.Fatalf("RemoveInitializedStore failed under exclusive admission lease: %v", err)
	}
	assertEmptyGateState(t, dir)
}
