//go:build linux

package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

// A dispatcher of build A can pass the source check, stall, and reach the
// lease only after the updater renamed build B over the installed path and
// reopened admission. It must not touch B's store.
func TestDispatcherThatOutlivedAnUpgradeRefusesUnderTheLease(t *testing.T) {
	gateDirectory(t)
	dir := gateStateDir(t)
	if err := store.Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	running := filepath.Join(bin, "brine.a")
	installed := filepath.Join(bin, "brine")
	writeExecutable(t, running)
	if err := os.Link(running, installed); err != nil {
		t.Fatal(err)
	}
	original := executables
	executables.running, executables.installed = running, installed
	t.Cleanup(func() { executables = original })

	state, err := openState(t.Context(), dir, stateMutating)
	if err != nil {
		t.Fatal("build A while installed:", err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	replacement := filepath.Join(bin, "brine.b")
	writeExecutable(t, replacement)
	if err := os.Rename(replacement, installed); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []stateMode{stateMutating, stateReadOnly, stateSnapshot, statePreview} {
		state, err := openState(t.Context(), dir, mode)
		if state != nil || result.Classify(err).Code() != result.HostVersionMismatch {
			t.Fatalf("mode %d after the swap: %v %v", mode, state, err)
		}
		assertGateLock(t, "lock", false)
	}
	if _, err := readControlInventory(t.Context(), dir); result.Classify(err).Code() != result.HostVersionMismatch {
		t.Fatal("inventory after the swap:", err)
	}
	assertGateLock(t, "lock", false)
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o755); err != nil { // #nosec G306 -- Stand-in executable in a test directory.
		t.Fatal(err)
	}
}
