package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
)

// baselineVersion is the schema schemaV38 installs and the oldest schema an
// enrolled host can hold. Once every host is past a step, the step is squashed
// into the baseline.
const baselineVersion = 38

// UpgradeStageName is the migrated copy StageUpgrade leaves beside control.db.
const UpgradeStageName = ".control.db.upgrade"

// migration moves the store one version forward inside the caller's
// transaction. It must preserve every row: release history, recovery evidence
// and plans that client resume journals point at keep resolving.
type migration func(context.Context, *sql.Tx) error

// migrations[i] moves version baselineVersion+i to baselineVersion+i+1. A
// change that raises SchemaVersion appends its step here.
var migrations = []migration{
	// 38 -> 39: cutover fence for request binding. Pre-binding builds
	// (0.1.76-dev, 0.1.77) lack the under-lease executable-inode check, so an
	// old dispatcher frozen mid-execve at publish could wake up after admission
	// reopens. Those builds fail closed before opening or mutating any store
	// whose PRAGMA user_version != 38, so advancing user_version here fences
	// every legacy binary while rollback still restores control.db.prev (v38)
	// alongside brine.prev.
	func(context.Context, *sql.Tx) error { return nil },
}

// migrate applies the steps after the database's current version, one
// transaction per step, each setting PRAGMA user_version with its change.
func migrate(ctx context.Context, db *sql.DB, steps []migration) error {
	target := baselineVersion + len(steps)
	for {
		done, err := migrateOne(ctx, db, steps, target)
		if done || err != nil {
			return err
		}
	}
}

func migrateOne(ctx context.Context, db *sql.DB, steps []migration, target int) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	version, err := controlCatalogVersion(ctx, tx)
	if err != nil {
		return false, err
	}
	if version == target {
		return true, nil
	}
	if version < baselineVersion || version > target {
		return false, &SchemaError{Version: version}
	}
	if err := steps[version-baselineVersion](ctx, tx); err != nil {
		return false, err
	}
	// PRAGMA takes no bound parameters; version is an integer from the catalog.
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(version+1)); err != nil {
		return false, err
	}
	return false, tx.Commit()
}

// UnfinishedError refuses an upgrade while operations are not terminal. An
// operation accepted just before admission closed is one of them.
type UnfinishedError struct{ Operations []string }

func (e *UnfinishedError) Error() string { return "control store has unfinished operations" }

// refuseUnfinished reads operation states with a query every schema since the
// baseline answers, so it works before migration.
func refuseUnfinished(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "SELECT id FROM operations WHERE state NOT IN ('succeeded','failed','rolled_back','recovery_required') ORDER BY id LIMIT 33")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(ids) != 0 {
		return &UnfinishedError{Operations: ids}
	}
	return nil
}

// StageUpgrade runs as the runner while the caller holds the exclusive
// admission lease with admission closed (host.StageUpgradeStore), so no other
// connection has the store open. It refuses unfinished operations with
// *UnfinishedError, then checkpoints
// the live WAL into control.db, copies the store with VACUUM INTO to
// UpgradeStageName in the same directory, migrates the copy to SchemaVersion,
// checkpoints and closes it, and runs the open-time catalog checks on it. The
// live store keeps its rows and version; it is only checkpointed.
func StageUpgrade(ctx context.Context, stateDir string) (err error) {
	steps := migrations
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	if err := checkUpgradeSources(dir); err != nil {
		return err
	}
	stage := filepath.Join(dir, UpgradeStageName)
	stageFiles := []string{UpgradeStageName, UpgradeStageName + "-wal", UpgradeStageName + "-shm"}
	if err := removeNamedFiles(dir, stageFiles); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, removeNamedFiles(dir, stageFiles))
		}
	}()
	if err := copyLiveStore(ctx, dir, stage, baselineVersion+len(steps)); err != nil {
		return err
	}
	if err := migrateStaged(ctx, stage, steps); err != nil {
		return err
	}
	if err := errors.Join(syncFile(stage), syncDirectory(dir)); err != nil {
		return err
	}
	return checkStaged(ctx, stage, baselineVersion+len(steps))
}

func checkUpgradeSources(dir string) error {
	if err := readOnlyDirectory(dir); err != nil {
		return err
	}
	if err := privateRegularFile(filepath.Join(dir, controlFilename)); err != nil {
		return err
	}
	for _, name := range controlSidecars {
		if err := privateRegularFile(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, name := range bootstrapLocks {
		if err := privateRegularFile(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func copyLiveStore(ctx context.Context, dir, stage string, target int) (err error) {
	live, err := openControlDB(dir, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, live.Close()) }()
	version, err := controlCatalogVersion(ctx, live)
	if err != nil {
		return err
	}
	if version < baselineVersion || version > target {
		return &SchemaError{Version: version}
	}
	if err := refuseUnfinished(ctx, live); err != nil {
		return err
	}
	if err := checkpointTruncate(ctx, live); err != nil {
		return err
	}
	// VACUUM INTO needs an absent or empty file; creating it first keeps it private.
	f, err := openPrivateFile(stage)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = live.ExecContext(ctx, "VACUUM INTO ?", stage)
	return err
}

func migrateStaged(ctx context.Context, stage string, steps []migration) (err error) {
	db, err := openControlFile(stage, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return ErrInvalid
	}
	if err := migrate(ctx, db, steps); err != nil {
		return err
	}
	return checkpointTruncate(ctx, db)
}

func checkStaged(ctx context.Context, stage string, version int) (err error) {
	// The staged store is checkpointed and closed, so it is read without sidecars.
	db, err := openImmutableControlFile(stage)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := verifyCatalogAt(ctx, db, version); err != nil {
		return err
	}
	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return &IntegrityError{}
	}
	var violations int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&violations); err != nil {
		return err
	}
	if violations != 0 {
		return &IntegrityError{}
	}
	return nil
}
