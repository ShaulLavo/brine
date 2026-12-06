//go:build linux

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestInitializeBaseline(t *testing.T) {
	dir := bootstrapTestDirectory(t)
	for range 2 {
		if err := Initialize(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range bootstrapLocks {
		if err := privateRegularFile(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	db, err := openControlDB(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	version, err := controlCatalogVersion(t.Context(), db)
	if err != nil || version != SchemaVersion {
		t.Fatalf("catalog version = %d, err = %v", version, err)
	}
	requireBaselineCatalog(t, db)
	var generation, revision int
	err = db.QueryRowContext(t.Context(), "SELECT generation,store_revision FROM target").Scan(&generation, &revision)
	if err != nil || generation != 0 || revision != 0 {
		t.Fatalf("fresh generation = %d, revision = %d, err = %v", generation, revision, err)
	}
}

func requireBaselineCatalog(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type IN ('table','trigger') ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	got := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		got = append(got, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{"apps", "backup_points", "databases", "events", "operations", "plans", "releases", "secrets", "target", "udp_reservations"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("catalog has %v, want %v", got, want)
	}
}

func TestInitializeRefusesNonemptyLegacyCatalog(t *testing.T) {
	for _, candidate := range []struct {
		name    string
		ddl     string
		version int
	}{
		{"legacy v37", "CREATE TABLE schema_version (version INTEGER); INSERT INTO schema_version VALUES (37);", 37},
		{"legacy v37 with user_version", fmt.Sprintf("PRAGMA user_version=%d; CREATE TABLE schema_version (version INTEGER); INSERT INTO schema_version VALUES (37);", SchemaVersion), 37},
		{"nonempty unversioned", "CREATE TABLE old_data (id INTEGER);", 0},
	} {
		t.Run(candidate.name, func(t *testing.T) { requireResetWithoutWrite(t, candidate.ddl, candidate.version) })
	}
}

func requireResetWithoutWrite(t *testing.T, ddl string, version int) {
	t.Helper()
	dir := bootstrapTestDirectory(t)
	path := filepath.Join(dir, controlFilename)
	// #nosec G304 -- Fixed controlFilename inside test TempDir.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), ddl); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := quickCheckFiles(t, dir)
	err = Initialize(t.Context(), dir)
	var schemaErr *SchemaError
	if !errors.As(err, &schemaErr) || schemaErr.Version != version {
		t.Fatalf("legacy store returned %v", err)
	}
	if after := quickCheckFiles(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("schema refusal changed control files")
	}
}

func TestLegacyV37WALRefusalLeavesNoSidecarsOrWrites(t *testing.T) {
	ctx := t.Context()
	dir := bootstrapTestDirectory(t)
	path := filepath.Join(dir, controlFilename)
	// #nosec G304 -- Fixed controlFilename inside test TempDir.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		_ = db.Close()
		t.Fatalf("wal mode = %q: %v", mode, err)
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE schema_version (version INTEGER); INSERT INTO schema_version VALUES (37);"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, lock := range bootstrapLocks {
		if err := os.WriteFile(filepath.Join(dir, lock), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, sidecar := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + sidecar); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("checkpointed v37 fixture started with sidecar %s: %v", sidecar, err)
		}
	}
	before := quickCheckFiles(t, dir)
	for _, attempt := range []struct {
		name string
		run  func() error
	}{
		{"Initialize", func() error { return Initialize(ctx, dir) }},
		{"OpenReadOnly", func() error {
			s, err := OpenReadOnly(ctx, dir)
			if s != nil {
				_ = s.Close()
			}
			return err
		}},
		{"OpenReadWrite", func() error {
			s, err := OpenReadWrite(ctx, dir)
			if s != nil {
				_ = s.Close()
			}
			return err
		}},
	} {
		err := attempt.run()
		var schemaErr *SchemaError
		if !errors.As(err, &schemaErr) || schemaErr.Version != 37 {
			t.Fatalf("%s returned %v, want SchemaError{Version: 37}", attempt.name, err)
		}
		if after := quickCheckFiles(t, dir); !reflect.DeepEqual(before, after) {
			t.Fatalf("%s mutated legacy v37 directory: before=%v after=%v", attempt.name, mapKeys(before), mapKeys(after))
		}
	}
}

func mapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func bootstrapTestDirectory(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestStoreRevisionTracksCommittedChanges(t *testing.T) {
	dir := bootstrapTestDirectory(t)
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := Store{dir: dir, db: db}
	insert := func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO apps (id,name) VALUES ('one','hello') ON CONFLICT(id) DO NOTHING")
		return err
	}
	for range 2 {
		if err := store.withWrite(t.Context(), insert); err != nil {
			t.Fatal(err)
		}
	}
	err = store.withWrite(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), "UPDATE apps SET name='rolled-back' WHERE id='one'"); err != nil {
			return err
		}
		return ErrConflict
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	var name string
	var revision int
	err = db.QueryRowContext(t.Context(), "SELECT name,store_revision FROM apps CROSS JOIN target WHERE apps.id='one'").Scan(&name, &revision)
	if err != nil || name != "hello" || revision != 1 {
		t.Fatalf("name = %q, revision = %d, err = %v", name, revision, err)
	}
}

func TestV38ReleasePlanRoundTrip(t *testing.T) {
	dir := bootstrapTestDirectory(t)
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := Store{dir: dir, db: db}
	input := fixture(t)
	planned, err := plan.Build(input)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		id, err := store.SavePlan(t.Context(), planned, input.Desired)
		if err != nil || id != planned.Hash {
			t.Fatalf("saved %q, wanted %q: %v", id, planned.Hash, err)
		}
	}
	got, _, err := store.LoadPlan(t.Context(), planned.Hash)
	if err != nil || !reflect.DeepEqual(got.DecisionInput(), planned.DecisionInput()) {
		t.Fatalf("plan decision input changed: %v", err)
	}
	foreign := planned
	foreign.Target.ID = "foreign-target"
	if _, err := store.SavePlan(t.Context(), foreign, input.Desired); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign target returned %v", err)
	}
	var revision int
	if err := db.QueryRowContext(t.Context(), "SELECT store_revision FROM target").Scan(&revision); err != nil || revision != 1 {
		t.Fatalf("idempotent plan changed revision %d: %v", revision, err)
	}
}

func TestV38OperationAdmissionAndCAS(t *testing.T) {
	dir := bootstrapTestDirectory(t)
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := Store{dir: dir, db: db}
	intent := ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "token"}
	op, replay, err := store.CreateOperation(t.Context(), intent, "fixture", "key")
	if err != nil || replay || op.State != ops.Queued {
		t.Fatalf("initial acceptance: %+v replay=%t %v", op, replay, err)
	}
	duplicate, replay, err := store.CreateOperation(t.Context(), intent, "fixture", "key")
	if err != nil || !replay || duplicate.ID != op.ID {
		t.Fatalf("retry acceptance: %+v replay=%t %v", duplicate, replay, err)
	}
	intent.SecretRef = "foreign"
	if _, _, err := store.CreateOperation(t.Context(), intent, "fixture", "key"); !errors.Is(err, ErrConflict) {
		t.Fatalf("crossed retry returned %v", err)
	}
	completed := make(chan error, 2)
	for range 2 {
		go func() {
			completed <- store.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preparing)
		}()
	}
	a, b := <-completed, <-completed
	if a != nil && b != nil || a == nil && b == nil || !errors.Is(errors.Join(a, b), ops.ErrStateConflict) {
		t.Fatalf("CAS yielded %v and %v", a, b)
	}
	events, err := store.EventsAfter(t.Context(), op.ID, 0, 10)
	if err != nil || len(events) != 1 || events[0].State != ops.Preparing {
		t.Fatalf("journal contained %+v: %v", events, err)
	}
	var revision int
	if err := db.QueryRowContext(t.Context(), "SELECT store_revision FROM target").Scan(&revision); err != nil || revision != 2 {
		t.Fatalf("revision was %d after admission and one transition: %v", revision, err)
	}
}

func TestV38DatabaseReservationAndFence(t *testing.T) {
	dir := bootstrapTestDirectory(t)
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := Store{dir: dir, db: db}
	request := dataRequest()
	reserved, err := store.ReserveDatabase(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := store.ReserveDatabase(t.Context(), request)
	if err != nil || retry != reserved {
		t.Fatalf("reservation retry: %+v %v", retry, err)
	}
	permit, err := store.ReadReplicaPermit(t.Context(), reserved.Database.DatabaseID)
	if err != nil || permit.FenceState != "unfenced" || permit.Database != reserved.Database {
		t.Fatalf("unfenced reservation: %+v %v", permit, err)
	}
	intent := ops.Intent{Kind: ops.SQLitePrepare, App: request.App, SecretRef: strings.Repeat("a", 64)}
	op, _, err := store.CreateOperation(t.Context(), intent, "fixture", "prepare")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	fence, err := store.HoldDataFence(t.Context(), permit.Database.DatabaseID, op.ID)
	if err != nil || fence.OperationID != op.ID {
		t.Fatalf("held preparation fence: %+v %v", fence, err)
	}
	retryFence, err := store.HoldDataFence(t.Context(), permit.Database.DatabaseID, op.ID)
	if err != nil || retryFence != fence {
		t.Fatalf("fence retry: %+v %v", retryFence, err)
	}
	if err := store.ReleaseDataFence(t.Context(), fence.ID, op.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("generic fence release returned %v", err)
	}
	read, err := store.ReadReplicaPermit(t.Context(), permit.Database.DatabaseID)
	if err != nil || read.FenceState != "held" || len(read.Fences) != 1 || read.Fences[0] != fence {
		t.Fatalf("fence readback: %+v %v", read, err)
	}
}

func TestReadOnlyStoreAcceptsWALVisibleBaseline(t *testing.T) {
	dir := bootstrapTestDirectory(t)
	path := filepath.Join(dir, controlFilename)
	// #nosec G304 -- Fixed controlFilename inside test TempDir.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := installBaseline(t.Context(), db); err != nil {
		t.Fatal(err)
	}

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.ExecContext(t.Context(), "UPDATE target SET store_revision=5"); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReadOnly(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	var revision int
	err = reader.db.QueryRowContext(t.Context(), "SELECT store_revision FROM target").Scan(&revision)
	if err != nil || revision != 0 {
		t.Fatalf("reader observed revision %d during an uncommitted write: %v", revision, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	err = reader.db.QueryRowContext(t.Context(), "SELECT store_revision FROM target").Scan(&revision)
	if err != nil || revision != 5 {
		t.Fatalf("reader missed committed WAL revision %d: %v", revision, err)
	}
}

func TestV38BootstrapUndoRequiresExactUntouchedIdentity(t *testing.T) {
	dir := bootstrapTestDirectory(t)
	before, err := InspectInitializedStore(t.Context(), dir)
	if err != nil || before != nil {
		t.Fatalf("empty fixture returned %+v: %v", before, err)
	}
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	owned, err := InspectInitializedStore(t.Context(), dir)
	if err != nil || owned == nil {
		t.Fatalf("initialized fixture returned %+v: %v", owned, err)
	}
	foreign := *owned
	foreign.Files[0].Inode++
	if err := RemoveInitializedStore(t.Context(), dir, foreign); !errors.Is(err, ErrConflict) {
		t.Fatalf("crossed ownership returned %v", err)
	}
	if err := RemoveInitializedStore(t.Context(), dir, *owned); err != nil {
		t.Fatal(err)
	}
	after, err := InspectInitializedStore(t.Context(), dir)
	if err != nil || after != nil {
		t.Fatalf("undone fixture returned %+v: %v", after, err)
	}
}

func TestV38BootstrapUndoRefusesAdvancedRevision(t *testing.T) {
	dir := bootstrapTestDirectory(t)
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	expected, err := InspectInitializedStore(t.Context(), dir)
	if err != nil || expected == nil {
		t.Fatalf("initialized fixture returned %+v: %v", expected, err)
	}
	state, err := OpenReadWrite(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = state.CreateOperation(t.Context(), ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "token"}, "fixture", "key")
	if err := errors.Join(err, state.Close()); err != nil {
		t.Fatal(err)
	}
	if err := RemoveInitializedStore(t.Context(), dir, *expected); !errors.Is(err, ErrConflict) {
		t.Fatalf("edited store undo returned %v", err)
	}
	unchanged, err := InspectInitializedStore(t.Context(), dir)
	if err != nil || unchanged == nil || unchanged.Revision != 1 {
		t.Fatalf("refused undo changed the fixture %+v: %v", unchanged, err)
	}
}

func TestV38BootstrapUndoAllowsLiveReadSidecarsAndCheckInitialized(t *testing.T) {
	ctx := t.Context()
	dir := bootstrapTestDirectory(t)
	if err := Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	owned, err := InspectInitializedStore(ctx, dir)
	if err != nil || owned == nil || owned.Partial {
		t.Fatalf("initialized fixture returned %+v: %v", owned, err)
	}
	if err := CheckInitialized(ctx, dir); err != nil {
		t.Fatalf("CheckInitialized failed: %v", err)
	}
	for _, sidecar := range controlSidecars {
		if _, err := os.Lstat(filepath.Join(dir, sidecar)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("CheckInitialized created sidecar %s: %v", sidecar, err)
		}
	}

	// Simulate enrollment's restricted inventory live read leaving WAL/SHM sidecars.
	reader, err := OpenReadOnly(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.InventoryState(ctx); err != nil {
		_ = reader.Close()
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	// Ensure both sidecars exist on disk to cover both -wal and -shm cleanup.
	for _, sidecar := range controlSidecars {
		p := filepath.Join(dir, sidecar)
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(p, nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Foreign file must still be refused even when sidecars are allowed.
	foreignPath := filepath.Join(dir, "foreign.txt")
	if err := os.WriteFile(foreignPath, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveInitializedStore(ctx, dir, *owned); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign file with sidecars returned %v, want ErrInvalid", err)
	}
	if err := os.Remove(foreignPath); err != nil {
		t.Fatal(err)
	}

	afterRead, err := InspectInitializedStore(ctx, dir)
	if err != nil || afterRead == nil || *afterRead != *owned {
		t.Fatalf("inspect after live read drifted: got=%+v want=%+v err=%v", afterRead, owned, err)
	}
	if err := RemoveInitializedStore(ctx, dir, *owned); err != nil {
		t.Fatalf("undo with live-read sidecars failed: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("directory not empty after undo: %v %v", entries, err)
	}
}

func makeUncheckpointedV38WALDir(t *testing.T) string {
	t.Helper()
	ctx := t.Context()
	src := bootstrapTestDirectory(t)
	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcRoot.Close() }()
	f, err := srcRoot.OpenFile(controlFilename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(src, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := installBaseline(ctx, db); err != nil {
		t.Fatal(err)
	}

	// Copy control.db + -wal + -shm while db is still open (uncheckpointed WAL).
	dst := bootstrapTestDirectory(t)
	root, err := os.OpenRoot(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range []string{controlFilename, controlSidecars[0], controlSidecars[1]} {
		raw, err := srcRoot.ReadFile(name)
		if err != nil {
			t.Fatalf("expected uncheckpointed file %s: %v", name, err)
		}
		if err := root.WriteFile(name, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if ver, ok := headerUserVersion(root); !ok || ver == SchemaVersion {
		t.Fatalf("expected uncheckpointed WAL header user_version!=%d, got %d (ok=%v)", SchemaVersion, ver, ok)
	}
	return dst
}

func TestV38BootstrapResumesInterruptedDatabaseCreation(t *testing.T) {
	ctx := t.Context()
	t.Run("empty_zero_byte_control_db_missing_locks", func(t *testing.T) {
		dir := bootstrapTestDirectory(t)
		if err := os.WriteFile(filepath.Join(dir, controlFilename), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, controlSidecars[0]), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, controlStageFilename), []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
		proof, err := InspectInitializedStore(ctx, dir)
		if err != nil || proof == nil || !proof.Partial {
			t.Fatalf("expected partial proof for 0-byte control.db, got %+v err=%v", proof, err)
		}
		if err := Initialize(ctx, dir); err != nil {
			t.Fatalf("Initialize failed to resume 0-byte control.db: %v", err)
		}
		full, err := InspectInitializedStore(ctx, dir)
		if err != nil || full == nil || full.Partial || full.Generation != 0 || full.Revision != 0 {
			t.Fatalf("resumed store proof invalid: %+v err=%v", full, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, controlStageFilename)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover stage file remained after Initialize: %v", err)
		}
		if err := CheckInitialized(ctx, dir); err != nil {
			t.Fatalf("CheckInitialized after resume failed: %v", err)
		}
	})

	t.Run("uncheckpointed_v38_wal_missing_locks", func(t *testing.T) {
		dir := makeUncheckpointedV38WALDir(t)
		proof, err := InspectInitializedStore(ctx, dir)
		if err != nil || proof == nil || !proof.Partial || proof.Generation != 0 || proof.Revision != 0 {
			t.Fatalf("expected partial proof for uncheckpointed v38 WAL, got %+v err=%v", proof, err)
		}
		if err := Initialize(ctx, dir); err != nil {
			t.Fatalf("Initialize failed to resume uncheckpointed v38 WAL: %v", err)
		}
		full, err := InspectInitializedStore(ctx, dir)
		if err != nil || full == nil || full.Partial || full.Generation != 0 || full.Revision != 0 {
			t.Fatalf("resumed uncheckpointed store proof invalid: %+v err=%v", full, err)
		}
		if err := CheckInitialized(ctx, dir); err != nil {
			t.Fatalf("CheckInitialized after WAL resume failed: %v", err)
		}
	})

	t.Run("leftover_stage_file_without_control_db", func(t *testing.T) {
		dir := bootstrapTestDirectory(t)
		if err := os.WriteFile(filepath.Join(dir, controlStageFilename), []byte("interrupted"), 0600); err != nil {
			t.Fatal(err)
		}
		proof, err := InspectInitializedStore(ctx, dir)
		if err != nil || proof == nil || !proof.Partial {
			t.Fatalf("expected partial proof for leftover stage file, got %+v err=%v", proof, err)
		}
		if err := Initialize(ctx, dir); err != nil {
			t.Fatalf("Initialize failed with leftover stage file: %v", err)
		}
		if err := CheckInitialized(ctx, dir); err != nil {
			t.Fatalf("CheckInitialized failed: %v", err)
		}
	})

	t.Run("refuses_foreign_and_corrupt_files", func(t *testing.T) {
		dir := bootstrapTestDirectory(t)
		if err := os.WriteFile(filepath.Join(dir, controlFilename), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stranger.db"), []byte("nope"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := InspectInitializedStore(ctx, dir); err == nil {
			t.Fatal("accepted foreign file alongside 0-byte control.db")
		}
		if err := Initialize(ctx, dir); err == nil {
			t.Fatal("Initialize accepted foreign file alongside 0-byte control.db")
		}

		corruptDir := bootstrapTestDirectory(t)
		if err := os.WriteFile(filepath.Join(corruptDir, controlFilename), []byte("not-sqlite"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := InspectInitializedStore(ctx, corruptDir); err == nil {
			t.Fatal("accepted corrupt non-empty control.db")
		}
		if err := Initialize(ctx, corruptDir); err == nil {
			t.Fatal("Initialize overwrote corrupt non-empty control.db")
		}
	})
}

func TestV38CommitPreservesReleaseAndPortOwnership(t *testing.T) {
	state := openTest(t)
	input := fixture(t)
	base, err := plan.Build(input)
	if err != nil || base.Kind != plan.Create {
		t.Fatalf("build returned %s: %v", base.Kind, err)
	}
	if _, err := state.SavePlan(t.Context(), base, input.Desired); err != nil {
		t.Fatal(err)
	}
	op, _, err := state.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: base.Hash}, "fixture", "apply")
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []ops.State{ops.Preflight, ops.Preparing, ops.Starting, ops.Checking, ops.Committing} {
		if err := state.SetOperationState(t.Context(), op.ID, phase); err != nil {
			t.Fatalf("state %s: %v", phase, err)
		}
	}
	hash := "sha256:" + strings.Repeat("a", 64)
	release := Release{
		ID: op.ID, PlanID: base.Hash, Image: base.Image, HostPort: base.HostPort, Secrets: base.Secrets,
		Units: []target.Unit{{Name: base.App + ".container", Hash: hash}}, CaddyFile: target.CaddyFile{Name: base.App + ".caddy", Hash: hash},
	}
	for range 2 {
		if err := state.CommitRelease(t.Context(), base.App, release); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.SetOperationState(t.Context(), op.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	got, err := state.CurrentRelease(t.Context(), base.App)
	if err != nil || !reflect.DeepEqual(got, release) {
		t.Fatalf("release changed: %+v %v", got, err)
	}
	control, err := state.InventoryState(t.Context())
	if err != nil || control.Generation != 1 || len(control.Apps) != 1 || control.Target == nil || *control.Target != base.Target {
		t.Fatalf("inventory lost commit: %+v %v", control, err)
	}
	port := control.Apps[0].PortReservation
	if port == nil || port.ReleaseID != op.ID || port.Port != base.HostPort {
		t.Fatalf("inventory lost port: %+v", port)
	}
}

func TestCheckInitializedAcceptsLargeStoreAndWALCommittedV38(t *testing.T) {
	ctx := t.Context()

	t.Run("large_store_above_preview_limit", func(t *testing.T) {
		dir := bootstrapTestDirectory(t)
		if err := Initialize(ctx, dir); err != nil {
			t.Fatal(err)
		}
		db, err := openControlDB(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		hash := strings.Repeat("a", 64)
		for i := range 5 {
			id := fmt.Sprintf("largeop%025d", i)
			_, err := db.ExecContext(ctx,
				`INSERT INTO operations(id,requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,input,input_hash)
				 VALUES(?,'fixture',?,'succeeded','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z','reconcile','','',zeroblob(14680064),?)`,
				id, id, hash)
			if err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
		}
		if err := checkpointTruncate(ctx, db); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := removeNamedFiles(dir, controlSidecars[:]); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(filepath.Join(dir, controlFilename))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() <= maxPreviewBytes {
			t.Fatalf("expected fixture > %d bytes, got %d", maxPreviewBytes, info.Size())
		}
		if err := CheckInitialized(ctx, dir); err != nil {
			t.Fatalf("CheckInitialized rejected valid %d-byte v38 store: %v", info.Size(), err)
		}
		for _, sidecar := range controlSidecars {
			if _, err := os.Lstat(filepath.Join(dir, sidecar)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("CheckInitialized created sidecar %s on large checkpointed store: %v", sidecar, err)
			}
		}
	})

	t.Run("uncheckpointed_wal_committed_v38", func(t *testing.T) {
		dir := bootstrapTestDirectory(t)
		// Create a fresh WAL-mode database where the entire v38 schema commit lives in control.db-wal
		// (main control.db header user_version remains 0 until checkpointed).
		if err := os.WriteFile(filepath.Join(dir, controlFilename), nil, 0600); err != nil {
			t.Fatal(err)
		}
		db, err := openControlFile(filepath.Join(dir, controlFilename), true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "PRAGMA wal_autocheckpoint=0"); err != nil {
			t.Fatal(err)
		}
		if err := installBaseline(ctx, db); err != nil {
			t.Fatal(err)
		}
		if err := ensureBootstrapLocks(ctx, dir); err != nil {
			t.Fatal(err)
		}
		walInfo, err := os.Lstat(filepath.Join(dir, controlFilename+"-wal"))
		if err != nil || walInfo.Size() == 0 {
			t.Fatalf("expected non-empty control.db-wal: %v", err)
		}
		if err := CheckInitialized(ctx, dir); err != nil {
			t.Fatalf("CheckInitialized rejected valid uncheckpointed WAL v38 store: %v", err)
		}
	})
}
