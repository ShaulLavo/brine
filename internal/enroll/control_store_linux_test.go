//go:build linux

package enroll

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
)

type controlStoreRunner struct {
	stateDir  string
	initCalls int
	undoCalls int
}

func (r *controlStoreRunner) Execute(ctx context.Context, spec localexec.Command) (localexec.Result, error) {
	if filepath.Base(spec.Path) != "runuser" || len(spec.Args) < 6 || spec.Args[4] != "host" || spec.Args[5] != "init-store" {
		return localexec.Result{}, errors.New("unexpected command")
	}
	rest := spec.Args[6:]
	if len(rest) == 1 && rest[0] == "--inspect" {
		proof, err := store.InspectInitializedStore(ctx, r.stateDir)
		if err != nil {
			return localexec.Result{}, err
		}
		raw, err := json.Marshal(proof)
		if err != nil {
			return localexec.Result{}, err
		}
		return localexec.Result{Stdout: string(raw)}, nil
	}
	if len(rest) == 0 {
		r.initCalls++
		return localexec.Result{}, store.Initialize(ctx, r.stateDir)
	}
	if len(rest) == 2 && rest[0] == "--undo-proof" {
		r.undoCalls++
		var proof store.BootstrapProof
		if err := json.Unmarshal([]byte(rest[1]), &proof); err != nil {
			return localexec.Result{}, err
		}
		return localexec.Result{}, store.RemoveInitializedStore(ctx, r.stateDir, proof)
	}
	return localexec.Result{}, errors.New("unsupported init-store args")
}

type memoryJournalHost struct {
	*host
	saved []Journal
}

func (m *memoryJournalHost) Save(j Journal) error {
	m.r.Journal = j
	m.saved = append(m.saved, j)
	return nil
}

func newControlStoreTestHost(t *testing.T) (*host, *controlStoreRunner, string, string) {
	t.Helper()
	homeDir := t.TempDir()
	stateDir := filepath.Join(homeDir, ".local", "state", "brine")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	runner := &controlStoreRunner{stateDir: stateDir}
	h := &host{
		exec: runner,
		r: hostRecord{
			ID:      "fixture",
			Dirs:    map[string]ownedDir{homeDir: {}},
			Files:   map[string]ownedFile{},
			Journal: Journal{Intents: map[string]bool{}},
		},
	}
	return h, runner, homeDir, stateDir
}

func controlStoreStep(h *host) []Step {
	return []Step{{Name: "control-store", Check: h.checkControlStore, Apply: h.initializeControlStore, Undo: h.undoControlStore}}
}

func TestFreshEnrollmentControlStoreUndoSucceedsAndRefusesAdvancedRevision(t *testing.T) {
	ctx := t.Context()
	t.Run("untouched", func(t *testing.T) {
		h, runner, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatal(err)
		}
		if h.r.ControlStore == nil || runner.initCalls != 1 {
			t.Fatalf("missing bootstrap proof after apply: %+v calls=%d", h.r.ControlStore, runner.initCalls)
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
			t.Fatalf("untouched control store refused undo preflight: %v", err)
		}
		if err := Undo(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatalf("undo control store failed: %v", err)
		}
		if runner.undoCalls != 1 || h.r.ControlStore != nil {
			t.Fatalf("undo did not clear control store: calls=%d proof=%+v", runner.undoCalls, h.r.ControlStore)
		}
		entries, err := os.ReadDir(stateDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("state dir not empty after undo: %v %v", entries, err)
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
			t.Fatalf("post-undo home check failed: %v", err)
		}
	})

	t.Run("advanced_revision_refused", func(t *testing.T) {
		h, runner, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatal(err)
		}
		opened, err := store.OpenReadWrite(ctx, stateDir)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = opened.CreateOperation(ctx, ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "token"}, "fixture", "advance-rev")
		if err := errors.Join(err, opened.Close()); err != nil {
			t.Fatal(err)
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err == nil {
			t.Fatal("advanced control store passed undo preflight")
		}
		if err := Undo(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err == nil {
			t.Fatal("advanced control store passed undo deletion")
		}
		if runner.undoCalls != 1 || h.r.ControlStore == nil {
			t.Fatalf("refused undo cleared proof: calls=%d proof=%+v", runner.undoCalls, h.r.ControlStore)
		}
		proof, err := store.InspectInitializedStore(ctx, stateDir)
		if err != nil || proof == nil || proof.Revision != 1 {
			t.Fatalf("refused undo damaged store: %+v %v", proof, err)
		}
	})
}

func TestEnrollmentControlStoreResumesPartialBootstrapAndLostProof(t *testing.T) {
	ctx := t.Context()
	t.Run("partial_missing_locks", func(t *testing.T) {
		h, runner, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		if err := store.Initialize(ctx, stateDir); err != nil {
			t.Fatal(err)
		}
		for _, lock := range []string{"mutation.lock", "launch.lock"} {
			if err := os.Remove(filepath.Join(stateDir, lock)); err != nil {
				t.Fatal(err)
			}
		}
		h.r.Journal = Journal{Phase: Applying, Intents: map[string]bool{"control-store": true}}
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatalf("partial bootstrap failed to resume: %v", err)
		}
		if runner.initCalls != 1 || h.r.ControlStore == nil || h.r.ControlStore.Partial {
			t.Fatalf("resumed partial bootstrap did not record full proof: calls=%d proof=%+v", runner.initCalls, h.r.ControlStore)
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
			t.Fatalf("resumed bootstrap failed undo preflight: %v", err)
		}
	})

	t.Run("lost_response_after_all_files_exist", func(t *testing.T) {
		h, runner, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		if err := store.Initialize(ctx, stateDir); err != nil {
			t.Fatal(err)
		}
		h.r.Journal = Journal{Phase: Applying, Intents: map[string]bool{"control-store": true}}
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatalf("lost-proof bootstrap failed to resume: %v", err)
		}
		if runner.initCalls != 0 || h.r.ControlStore == nil || h.r.ControlStore.Partial {
			t.Fatalf("lost-proof bootstrap did not adopt untouched proof: calls=%d proof=%+v", runner.initCalls, h.r.ControlStore)
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
			t.Fatalf("adopted proof failed undo preflight: %v", err)
		}
	})

	t.Run("refuses_foreign_file", func(t *testing.T) {
		h, _, _, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		if err := store.Initialize(ctx, stateDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(stateDir, "launch.lock")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "stranger.txt"), []byte("foreign"), 0600); err != nil {
			t.Fatal(err)
		}
		h.r.Journal = Journal{Phase: Applying, Intents: map[string]bool{"control-store": true}}
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err == nil {
			t.Fatal("partial bootstrap accepted foreign file")
		}
	})

	t.Run("refuses_store_with_durable_activity", func(t *testing.T) {
		for _, dropLocks := range []bool{false, true} {
			h, _, _, stateDir := newControlStoreTestHost(t)
			h.save = func(Journal) error { return nil }
			if err := store.Initialize(ctx, stateDir); err != nil {
				t.Fatal(err)
			}
			opened, err := store.OpenReadWrite(ctx, stateDir)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = opened.CreateOperation(ctx, ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "token"}, "fixture", "active")
			if err := errors.Join(err, opened.Close()); err != nil {
				t.Fatal(err)
			}
			if dropLocks {
				if err := os.Remove(filepath.Join(stateDir, "launch.lock")); err != nil {
					t.Fatal(err)
				}
			}
			h.r.Journal = Journal{Phase: Applying, Intents: map[string]bool{"control-store": true}}
			storeMem := &memoryJournalHost{host: h}
			if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err == nil {
				t.Fatalf("enrollment adopted store with durable activity (dropLocks=%v)", dropLocks)
			}
		}
	})
}
