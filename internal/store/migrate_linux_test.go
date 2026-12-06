//go:build linux

package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/ops"
)

const v38FixtureDir = "testdata/v38-populated"

// v38Expectations names the records the populated v38 fixture holds.
type v38Expectations struct {
	App             string `json:"app"`
	CurrentRelease  string `json:"current_release"`
	PreviousRelease string `json:"previous_release"`
	RetainedPlan    string `json:"retained_plan"`
	RecoveryOp      string `json:"recovery_operation"`
}

// probeMigration is a test-only step appended after production migrations
// (currently 39 -> 40). It adds an index, which the catalog check allows, so
// the real open path accepts the migrated store.
func probeMigration(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE INDEX migration_probe ON events (kind)")
	return err
}

// useMigrations replaces the migration list for one test, so tests built on
// the frozen v38 fixture run exactly their own steps whatever production
// adds. t.Setenv refuses parallel tests, which would otherwise share the
// package-level list.
func useMigrations(t *testing.T, steps ...migration) {
	t.Helper()
	t.Setenv("BRINE_TEST_MIGRATIONS", "1")
	saved, savedVersion := migrations, schemaVersion
	migrations = steps
	schemaVersion = baselineVersion + len(migrations)
	t.Cleanup(func() { migrations, schemaVersion = saved, savedVersion })
}

func TestSchemaVersionCountsMigrations(t *testing.T) {
	if schemaVersion != SchemaVersion || SchemaVersion != baselineVersion+len(migrations) {
		t.Fatal("SchemaVersion must equal the baseline plus every migration", SchemaVersion, baselineVersion, len(migrations))
	}
}

// TestWriteV38Fixture regenerates the committed fixture. It only runs on
// request and only while the build still writes v38, since later builds
// cannot produce a v38 store.
func TestWriteV38Fixture(t *testing.T) {
	if os.Getenv("BRINE_WRITE_V38_FIXTURE") != "1" {
		t.Skip("set BRINE_WRITE_V38_FIXTURE=1 to regenerate")
	}
	if SchemaVersion != 38 {
		t.Fatal("the v38 fixture can only be written by a v38 build")
	}
	s := openTest(t)
	ctx := t.Context()
	first := commitTestRelease(t, s, "hello", release(t, s, "release-0001"), "fixture-r1")
	second := commitTestRelease(t, s, "hello", first, "fixture-r2")
	planID, _ := saved(t, s)
	recovery, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: planID}, "fixture-requester", "fixture-recovery")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TransitionOperation(ctx, recovery.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(ctx, recovery.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(v38FixtureDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(v38FixtureDir, 0755); err != nil { // #nosec G301 -- Committed testdata directory, readable like the rest of the repository.
		t.Fatal(err)
	}
	// Copy while the writer is open so committed frames stay in control.db-wal.
	for _, name := range []string{"control.db", "control.db-wal"} {
		raw, err := os.ReadFile(filepath.Join(s.dir, name)) // #nosec G304 -- Fixed file name in this test's own store directory.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(v38FixtureDir, name), raw, 0644); err != nil { // #nosec G306 G703 -- Committed testdata file under a fixed name.
			t.Fatal(err)
		}
	}
	expect, err := json.MarshalIndent(v38Expectations{App: "hello", CurrentRelease: second.ID, PreviousRelease: first.ID, RetainedPlan: first.PlanID, RecoveryOp: recovery.ID}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v38FixtureDir, "expect.json"), append(expect, '\n'), 0644); err != nil { // #nosec G306 -- Committed testdata file.
		t.Fatal(err)
	}
}

func loadV38Fixture(t *testing.T) (string, v38Expectations) {
	t.Helper()
	dir := stateDir(t)
	for _, name := range []string{"control.db", "control.db-wal"} {
		raw, err := os.ReadFile(filepath.Join(v38FixtureDir, name)) // #nosec G304 -- Fixed committed fixture file.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil { // #nosec G703 -- Fixed file name in this test's private temp directory.
			t.Fatal(err)
		}
	}
	for _, name := range bootstrapLocks {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(v38FixtureDir, "expect.json"))
	if err != nil {
		t.Fatal(err)
	}
	var expect v38Expectations
	if err := json.Unmarshal(raw, &expect); err != nil {
		t.Fatal(err)
	}
	return dir, expect
}

// tableRows renders every row of every table, sorted, so two stores compare
// equal exactly when they hold the same rows.
func tableRows(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	dump := map[string][]string{}
	for _, name := range tableNames(t, db) {
		dump[name] = tableDump(t, db, "SELECT * FROM "+name)
	}
	return dump
}

func tableNames(t *testing.T, db *sql.DB) []string {
	t.Helper()
	names := []string{}
	rows, err := db.Query("SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	return names
}

func tableColumns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query("SELECT * FROM " + table + " LIMIT 0") // #nosec G202 -- table names come from sqlite_schema.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	return columns
}

// encodeValue renders one SQLite value with its storage class, losslessly.
func encodeValue(t *testing.T, value any) string {
	t.Helper()
	switch v := value.(type) {
	case nil:
		return "null"
	case int64:
		return "int:" + strconv.FormatInt(v, 10)
	case float64:
		return "real:" + strconv.FormatFloat(v, 'g', -1, 64)
	case string:
		return "text:" + strconv.Quote(v)
	case []byte:
		return "blob:" + hex.EncodeToString(v)
	case time.Time:
		return "time:" + v.Format(time.RFC3339Nano)
	}
	t.Fatalf("unexpected SQLite value %T", value)
	return ""
}

func tableDump(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		encoded := make([]string, len(values))
		for i, value := range values {
			encoded[i] = encodeValue(t, value)
		}
		out = append(out, strings.Join(encoded, ","))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func dumpFile(t *testing.T, path string) (map[string][]string, int) {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openImmutableControlFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	return tableRows(t, db), version
}

func dumpLive(t *testing.T, dir string) map[string][]string {
	t.Helper()
	snap, cleanup, err := copyControlSnapshot(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	db, err := openControlDB(snap, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	return tableRows(t, db)
}

func readFixtureRecords(t *testing.T, dir string, expect v38Expectations) {
	t.Helper()
	ctx := t.Context()
	s, err := OpenReadOnly(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	current, err := s.CurrentRelease(ctx, expect.App)
	if err != nil || current.ID != expect.CurrentRelease {
		t.Fatal("current release", current.ID, err)
	}
	previous, err := s.PreviousRelease(ctx, expect.App)
	if err != nil || previous.ID != expect.PreviousRelease {
		t.Fatal("previous release", previous.ID, err)
	}
	if _, _, err := s.LoadPlan(ctx, expect.RetainedPlan); err != nil {
		t.Fatal("retained plan", err)
	}
	op, err := s.GetOperation(ctx, expect.RecoveryOp)
	if err != nil || op.State != ops.RecoveryRequired {
		t.Fatal("recovery record", op.State, err)
	}
}

func publishStaged(t *testing.T, dir string) {
	t.Helper()
	for _, name := range controlSidecars {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := os.Rename(filepath.Join(dir, UpgradeStageName), filepath.Join(dir, controlFilename)); err != nil {
		t.Fatal(err)
	}
}

func TestV38FixtureKeepsCommittedFramesInWAL(t *testing.T) {
	info, err := os.Stat(filepath.Join(v38FixtureDir, "control.db-wal"))
	if err != nil || info.Size() == 0 {
		t.Fatal("fixture WAL is empty", err)
	}
	mainOnly, _ := dumpFile(t, filepath.Join(v38FixtureDir, "control.db"))
	if len(mainOnly["releases"]) != 0 {
		t.Fatal("fixture releases were checkpointed out of the WAL")
	}
	// The fixture is read as the v38 build it came from.
	useMigrations(t)
	dir, expect := loadV38Fixture(t)
	readFixtureRecords(t, dir, expect)
}

func TestStageUpgradeMigratesV38FixtureAndRollsBack(t *testing.T) {
	dir, expect := loadV38Fixture(t)
	before := dumpLive(t, dir)
	steps := append(slices.Clone(migrations), probeMigration)
	wantVersion := baselineVersion + len(steps)
	useMigrations(t, steps...)
	if err := StageUpgrade(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, controlFilename+"-wal")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("live WAL was not checkpointed into control.db", err)
	}
	live, version := dumpFile(t, filepath.Join(dir, controlFilename))
	if version != 38 || !equalDumps(live, before) {
		t.Fatal("staging changed the live store", version)
	}
	staged, version := dumpFile(t, filepath.Join(dir, UpgradeStageName))
	if version != wantVersion || !equalDumps(staged, before) {
		t.Fatal("migration did not preserve every row", version)
	}
	info, err := os.Stat(filepath.Join(dir, UpgradeStageName))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("staged store is not private", info, err)
	}
	// The live checkpoint is the rollback source: control.db alone holds every row.
	checkpointed, err := os.ReadFile(filepath.Join(dir, controlFilename)) // #nosec G304 -- This test's private temp store.
	if err != nil {
		t.Fatal(err)
	}
	publishStaged(t, dir)
	if err := CheckInitialized(t.Context(), dir); err != nil {
		t.Fatal("migrated store fails the open-time check", err)
	}
	readFixtureRecords(t, dir, expect)

	useMigrations(t)
	if err := os.WriteFile(filepath.Join(dir, controlFilename), checkpointed, 0600); err != nil { // #nosec G703 -- This test's private temp store.
		t.Fatal(err)
	}
	if err := CheckInitialized(t.Context(), dir); err != nil {
		t.Fatal("restored v38 store fails the v38 check", err)
	}
	readFixtureRecords(t, dir, expect)
}

// The production migration list takes the frozen v38 fixture to this
// build's schema. Every v38 row keeps every v38 column value, and the store's
// readers find the fixture's records after the stage is published.
func TestStageUpgradeMigratesV38FixtureToProductionHead(t *testing.T) {
	dir, expect := loadV38Fixture(t)
	before := dumpLive(t, dir)
	columns := liveColumns(t, dir)
	if err := StageUpgrade(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	stage, err := filepath.Abs(filepath.Join(dir, UpgradeStageName))
	if err != nil {
		t.Fatal(err)
	}
	db, err := openImmutableControlFile(stage)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatal("staged version", version, err)
	}
	for table, rows := range before {
		query := "SELECT " + strings.Join(columns[table], ", ") + " FROM " + table // #nosec G202 -- names come from the fixture's sqlite_schema.
		if got := tableDump(t, db, query); !slices.Equal(got, rows) {
			t.Fatalf("production migrations changed rows of %s", table)
		}
	}
	publishStaged(t, dir)
	readFixtureRecords(t, dir, expect)
}

func liveColumns(t *testing.T, dir string) map[string][]string {
	t.Helper()
	snap, cleanup, err := copyControlSnapshot(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	db, err := openControlDB(snap, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	columns := map[string][]string{}
	for _, name := range tableNames(t, db) {
		columns[name] = tableColumns(t, db, name)
	}
	return columns
}

func TestEncodeValueKeepsDistinctIntegers(t *testing.T) {
	if encodeValue(t, int64(1<<40)) == encodeValue(t, int64(1<<40+1)) || encodeValue(t, int64(1)) == encodeValue(t, "1") {
		t.Fatal("row encoding merges distinct values")
	}
}

func TestStageUpgradeMigrationErrorLeavesLiveStore(t *testing.T) {
	dir, expect := loadV38Fixture(t)
	before := dumpLive(t, dir)
	failed := errors.New("step failed")
	useMigrations(t, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM events"); err != nil {
			return err
		}
		return failed
	})
	if err := StageUpgrade(t.Context(), dir); !errors.Is(err, failed) {
		t.Fatal("migration error was not returned", err)
	}
	for _, name := range []string{UpgradeStageName, UpgradeStageName + "-wal", UpgradeStageName + "-shm"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("failed staging left", name, err)
		}
	}
	live, version := dumpFile(t, filepath.Join(dir, controlFilename))
	if version != 38 || !equalDumps(live, before) {
		t.Fatal("failed migration changed the live store")
	}
	useMigrations(t)
	readFixtureRecords(t, dir, expect)
}

func TestStageUpgradeReplacesLeftoverStage(t *testing.T) {
	dir, _ := loadV38Fixture(t)
	if err := os.WriteFile(filepath.Join(dir, UpgradeStageName), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := StageUpgrade(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	staged, version := dumpFile(t, filepath.Join(dir, UpgradeStageName))
	if version != SchemaVersion || len(staged["releases"]) != 2 {
		t.Fatal("leftover stage was not replaced", version, len(staged["releases"]))
	}
}

func TestStageUpgradeRefusesUnknownVersions(t *testing.T) {
	for _, version := range []int{37, SchemaVersion + 1} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			dir, _ := loadV38Fixture(t)
			db, err := openControlDB(dir, true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			var schemaErr *SchemaError
			if err := StageUpgrade(t.Context(), dir); !errors.As(err, &schemaErr) || schemaErr.Version != version {
				t.Fatal("unknown version staged", err)
			}
			if _, err := os.Lstat(filepath.Join(dir, UpgradeStageName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("refused staging left a copy", err)
			}
		})
	}
}

func TestInitializeAppliesMigrations(t *testing.T) {
	steps := append(slices.Clone(migrations), probeMigration)
	wantVersion := baselineVersion + len(steps)
	useMigrations(t, steps...)
	dir := stateDir(t)
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if err := CheckInitialized(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	_, version := dumpFile(t, filepath.Join(dir, controlFilename))
	if version != wantVersion {
		t.Fatal("fresh store skipped the migration", version)
	}
}

// A migrated v39 store preserves every committed v38 record and fails closed
// for every open/check entry point of a schema-38 binary (v0.1.76-dev, v0.1.77)
// without mutating the store directory.
func TestMigratedV39StoreFencesLegacyV38ReadersAndWriters(t *testing.T) {
	ctx := t.Context()
	dir, expect := loadV38Fixture(t)
	before := dumpLive(t, dir)
	if err := StageUpgrade(ctx, dir); err != nil {
		t.Fatal(err)
	}
	publishStaged(t, dir)
	migrated, version := dumpFile(t, filepath.Join(dir, controlFilename))
	if version != 39 || !equalDumps(migrated, before) {
		t.Fatalf("migrated store version=%d changed rows", version)
	}
	if err := CheckInitialized(ctx, dir); err != nil {
		t.Fatal("v39 CheckInitialized failed:", err)
	}
	readFixtureRecords(t, dir, expect)

	// Checkpointed v39 store (no WAL): schema-38 binary fails closed cleanly.
	assertLegacyV38Fenced(t, dir, "checkpointed")

	// Live-WAL v39 store: a v39 write leaves control.db-wal on disk while
	// schema-38 binary still fails closed without touching the store.
	writeV39LiveWAL(t, dir)
	assertLegacyV38Fenced(t, dir, "live_wal")
}

func writeV39LiveWAL(t *testing.T, dir string) {
	t.Helper()
	ctx := t.Context()
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, "PRAGMA wal_autocheckpoint=0"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE target SET store_revision = store_revision + 1 WHERE singleton = 1"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(dir, controlFilename+"-wal"))
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty live v39 WAL: info=%v err=%v", info, err)
	}
}

func assertLegacyV38Fenced(t *testing.T, dir, label string) {
	t.Helper()
	ctx := t.Context()
	t.Run(label, func(t *testing.T) {
		useMigrations(t)
		before := quickCheckFiles(t, dir)
		attempts := []struct {
			name string
			run  func() error
		}{
			{"CheckInitialized", func() error { return CheckInitialized(ctx, dir) }},
			{"OpenReadOnly", func() error { return closeOpenedStore(OpenReadOnly(ctx, dir)) }},
			{"OpenReadWrite", func() error { return closeOpenedStore(OpenReadWrite(ctx, dir)) }},
			{"OpenSnapshotReadOnly", func() error { return closeOpenedStore(OpenSnapshotReadOnly(ctx, dir)) }},
			{"OpenPreviewReadOnly", func() error { return closeOpenedStore(OpenPreviewReadOnly(ctx, dir)) }},
		}
		for _, attempt := range attempts {
			assertLegacyV38Refusal(t, attempt.name, dir, before, attempt.run)
		}
	})
}

func closeOpenedStore(s *Store, err error) error {
	if s != nil {
		return errors.Join(err, s.Close())
	}
	return err
}

func assertLegacyV38Refusal(t *testing.T, name, dir string, before map[string]string, run func() error) {
	t.Helper()
	err := run()
	var schemaErr *SchemaError
	if !errors.As(err, &schemaErr) || schemaErr.Version != 39 {
		t.Fatalf("%s returned %v, want *SchemaError{Version: 39}", name, err)
	}
	if after := quickCheckFiles(t, dir); !equalStringMaps(before, after) {
		t.Fatalf("%s mutated v39 store directory: before=%v after=%v", name, mapKeys(before), mapKeys(after))
	}
}

func equalStringMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func equalDumps(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for table, rows := range a {
		if strings.Join(rows, "\n") != strings.Join(b[table], "\n") {
			return false
		}
	}
	return true
}

func TestStageUpgradeRefusesUnfinishedOperations(t *testing.T) {
	useMigrations(t)
	dir, _ := loadV38Fixture(t)
	s, err := OpenReadWrite(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	planID, _ := saved(t, s)
	accepted, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: planID}, "late-requester", "accepted-before-fence")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before := dumpLive(t, dir)
	var unfinished *UnfinishedError
	if err := StageUpgrade(t.Context(), dir); !errors.As(err, &unfinished) || !slices.Equal(unfinished.Operations, []string{accepted.ID}) {
		t.Fatal("accepted launch did not refuse staging", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, UpgradeStageName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused staging left a copy", err)
	}
	if !equalDumps(dumpLive(t, dir), before) {
		t.Fatal("refused staging changed the live store")
	}
}
