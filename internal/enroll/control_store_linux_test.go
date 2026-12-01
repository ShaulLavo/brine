//go:build linux

package enroll

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/ShaulLavo/brine/internal/admission"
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
	if len(rest) == 1 && rest[0] == "--check" {
		return localexec.Result{}, store.CheckInitialized(ctx, r.stateDir)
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

	t.Run("after_live_read_inventory_sidecars", func(t *testing.T) {
		h, runner, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatal(err)
		}
		// Run a real live read (as restricted inventory does at the end of enrollment).
		read, err := store.OpenReadOnly(ctx, stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := read.InventoryState(ctx); err != nil {
			_ = read.Close()
			t.Fatal(err)
		}
		if err := read.Close(); err != nil {
			t.Fatal(err)
		}
		for _, sidecar := range []string{"control.db-wal", "control.db-shm"} {
			p := filepath.Join(stateDir, sidecar)
			if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
				if err := os.WriteFile(p, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
			t.Fatalf("undo preflight refused live-read WAL sidecars: %v", err)
		}
		if err := Undo(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatalf("undo failed after live read left WAL sidecars: %v", err)
		}
		if runner.undoCalls != 1 || h.r.ControlStore != nil {
			t.Fatalf("undo did not clear control store: calls=%d proof=%+v", runner.undoCalls, h.r.ControlStore)
		}
		entries, err := os.ReadDir(stateDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("state dir not empty after undo: %v %v", entries, err)
		}
	})

	t.Run("after_same_schema_binary_swap_and_init_store_check", func(t *testing.T) {
		h, runner, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatal(err)
		}
		// Simulate operator same-schema binary swap verified by verifyUndoFilesWith + real host init-store --check.
		files := map[string]ownedFile{binaryPath: {Hash: hash([]byte("original binary")), Mode: 0755}}
		read := func(string) ([]byte, error) { return []byte("swapped same-schema binary"), nil }
		if err := verifyUndoFilesWith(files, read, func() ([]byte, error) { return []byte(defaultOperatorPolicy), nil }, func(ownedFile) error { return nil }); err != nil {
			t.Fatalf("same-schema binary swap refused by undo files check: %v", err)
		}
		if _, err := h.run(ctx, false, "runuser", "-u", "brine", "--", binaryPath, "host", "init-store", "--check"); err != nil {
			t.Fatalf("host init-store --check failed: %v", err)
		}
		for _, sidecar := range []string{"control.db-wal", "control.db-shm"} {
			if _, err := os.Lstat(filepath.Join(stateDir, sidecar)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("init-store --check left sidecar %s: %v", sidecar, err)
			}
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
			t.Fatalf("undo preflight failed after same-schema binary swap + check: %v", err)
		}
		if err := Undo(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatalf("undo failed after same-schema binary swap + check: %v", err)
		}
		if runner.undoCalls != 1 || h.r.ControlStore != nil {
			t.Fatalf("undo did not clear control store: calls=%d proof=%+v", runner.undoCalls, h.r.ControlStore)
		}
		entries, err := os.ReadDir(stateDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("state dir not empty after undo: %v %v", entries, err)
		}
	})

	t.Run("foreign_file_refused_with_sidecars", func(t *testing.T) {
		h, _, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "control.db-wal"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "stranger.txt"), []byte("foreign"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err == nil {
			t.Fatal("undo preflight accepted foreign file alongside WAL sidecar")
		}
		if err := Undo(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err == nil {
			t.Fatal("undo deleted store with foreign file")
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

	t.Run("empty_zero_byte_control_db_missing_locks", func(t *testing.T) {
		h, runner, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		if err := os.WriteFile(filepath.Join(stateDir, "control.db"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "control.db-wal"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		h.r.Journal = Journal{Phase: Applying, Intents: map[string]bool{"control-store": true}}
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatalf("empty 0-byte control.db failed to resume: %v", err)
		}
		if runner.initCalls != 1 || h.r.ControlStore == nil || h.r.ControlStore.Partial {
			t.Fatalf("resumed 0-byte bootstrap missing proof: calls=%d proof=%+v", runner.initCalls, h.r.ControlStore)
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
			t.Fatalf("resumed 0-byte store failed undo preflight: %v", err)
		}
	})

	t.Run("uncheckpointed_v38_wal_missing_locks", func(t *testing.T) {
		h, runner, homeDir, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		// Initialize a fresh v38 store in a separate dir, hold a write handle while rewriting user_version in WAL,
		// or capture an actual uncheckpointed WAL snapshot of v38 without locks.
		srcDir := filepath.Join(t.TempDir(), "src")
		if err := os.Mkdir(srcDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := store.Initialize(ctx, srcDir); err != nil {
			t.Fatal(err)
		}
		u := url.URL{Scheme: "file", Path: filepath.Join(srcDir, "control.db")}
		q := u.Query()
		q.Set("mode", "rw")
		u.RawQuery = q.Encode()
		db, err := sql.Open("sqlite", u.String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.ExecContext(ctx, "PRAGMA wal_autocheckpoint=0"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "UPDATE target SET store_revision=0 WHERE singleton=1"); err != nil {
			t.Fatal(err)
		}
		srcRoot, err := os.OpenRoot(srcDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = srcRoot.Close() }()
		dstRoot, err := os.OpenRoot(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dstRoot.Close() }()
		for _, name := range []string{"control.db", "control.db-wal", "control.db-shm"} {
			raw, err := srcRoot.ReadFile(name)
			if err != nil {
				t.Fatalf("expected WAL file %s: %v", name, err)
			}
			if err := dstRoot.WriteFile(name, raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		h.r.Journal = Journal{Phase: Applying, Intents: map[string]bool{"control-store": true}}
		storeMem := &memoryJournalHost{host: h}
		if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
			t.Fatalf("uncheckpointed v38 WAL with missing locks failed to resume: %v", err)
		}
		if runner.initCalls != 1 || h.r.ControlStore == nil || h.r.ControlStore.Partial {
			t.Fatalf("resumed uncheckpointed WAL missing proof: calls=%d proof=%+v", runner.initCalls, h.r.ControlStore)
		}
		if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
			t.Fatalf("resumed uncheckpointed WAL failed undo preflight: %v", err)
		}
	})

	t.Run("refuses_partial_without_enrollment_intent", func(t *testing.T) {
		h, _, _, stateDir := newControlStoreTestHost(t)
		h.save = func(Journal) error { return nil }
		if err := os.WriteFile(filepath.Join(stateDir, "control.db"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := h.checkControlStore(ctx); err == nil {
			t.Fatal("accepted 0-byte control.db without durable enrollment intent")
		}
	})
}

func TestUndoRefusesWhileAdmittedReaderHoldsTransaction(t *testing.T) {
	ctx := t.Context()
	h, _, homeDir, stateDir := newControlStoreTestHost(t)
	h.save = func(Journal) error { return nil }
	lockDir := t.TempDir()
	lockRoot, err := os.OpenRoot(lockDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lockRoot.Close() }()
	if err := lockRoot.WriteFile("admission.lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	h.r.Admission = &admissionIdentity{}
	h.acquireAdmission = func(context.Context) (io.Closer, error) {
		f, err := lockRoot.Open("admission.lock")
		if err != nil {
			return nil, err
		}
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = f.Close()
			if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
				return nil, admission.ErrClosed
			}
			return nil, err
		}
		return f, nil
	}

	storeMem := &memoryJournalHost{host: h}
	if err := Apply(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
		t.Fatal(err)
	}

	// Simulate an admitted restricted reader holding a shared admission flock
	// and an active SQLite read transaction on control.db.
	readerLease, err := lockRoot.Open("admission.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readerLease.Close() }()
	if err := unix.Flock(int(readerLease.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(stateDir, "control.db")}
	q := u.Query()
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(ON)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var gen int64
	if err := tx.QueryRowContext(ctx, "SELECT generation FROM target WHERE singleton=1").Scan(&gen); err != nil {
		t.Fatal(err)
	}

	// While the reader holds its admission lease, undo must refuse without unlinking control.db.
	if err := h.acquireUndoAdmission(ctx); !errors.Is(err, admission.ErrClosed) {
		t.Fatalf("acquireUndoAdmission succeeded with active reader: %v", err)
	}
	if err := h.undoControlStore(ctx); !errors.Is(err, admission.ErrClosed) {
		t.Fatalf("undoControlStore succeeded with active reader: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stateDir, "control.db")); err != nil {
		t.Fatalf("control.db unlinked despite active reader: %v", err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT generation FROM target WHERE singleton=1").Scan(&gen); err != nil {
		t.Fatalf("active reader transaction broken after refused undo: %v", err)
	}

	// Closing the reader transaction and releasing its admission lease lets undo succeed.
	if err := errors.Join(tx.Rollback(), db.Close(), readerLease.Close()); err != nil {
		t.Fatal(err)
	}
	if err := h.acquireUndoAdmission(ctx); err != nil {
		t.Fatalf("acquireUndoAdmission failed after reader closed: %v", err)
	}
	defer func() { _ = h.releaseUndoAdmission() }()
	if err := h.checkUndoHomeDir(ctx, homeDir); err != nil {
		t.Fatalf("checkUndoHomeDir failed after reader closed: %v", err)
	}
	if err := Undo(ctx, storeMem, &h.r.Journal, controlStoreStep(h)); err != nil {
		t.Fatalf("Undo failed after reader closed: %v", err)
	}
	for _, name := range []string{"control.db", "control.db-wal", "control.db-shm", "mutation.lock", "launch.lock"} {
		if _, err := os.Lstat(filepath.Join(stateDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("bootstrap file %s survived undo: %v", name, err)
		}
	}
}
