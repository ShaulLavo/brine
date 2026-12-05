package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	controlFilename      = "control.db"
	controlStageFilename = ".control.db.init"
)

// lockWait is SQLite's busy timeout for every control store connection. The
// connection that closes last checkpoints the WAL while holding the database
// file's exclusive lock, so any open or read can meet that short lock: an
// operation poll as its run-op worker finishes, a worker as its launcher
// closes. Readers wait it out as long as writers do instead of failing.
const lockWait = 5 * time.Second

var (
	bootstrapLocks    = [...]string{"mutation.lock", "launch.lock"}
	controlSidecars   = [...]string{controlFilename + "-wal", controlFilename + "-shm"}
	controlStageFiles = [...]string{controlStageFilename, controlStageFilename + "-wal", controlStageFilename + "-shm"}
	expectedTables    = [...]string{
		"apps",
		"backup_points",
		"databases",
		"events",
		"operations",
		"plans",
		"releases",
		"secrets",
		"target",
		"udp_reservations",
	}
)

type catalogQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Initialize installs the baseline into a private, owned control directory.
func Initialize(ctx context.Context, stateDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	if err := readOnlyDirectory(dir); err != nil {
		return err
	}
	if err := inspectBootstrap(ctx, dir); err != nil {
		return err
	}
	if err := ensureBootstrapDatabase(ctx, dir); err != nil {
		return err
	}
	return ensureBootstrapLocks(ctx, dir)
}

// CheckInitialized verifies an enrolled v38 control store and its lock files
// without mutating database contents or imposing the preview snapshot byte cap.
// Checkpointed stores without control.db-wal are checked immutably with zero
// sidecars; when control.db-wal is already present, opening read-only can
// rebuild SQLite's control.db-shm index.
func CheckInitialized(ctx context.Context, stateDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	if err := readOnlyDirectory(dir); err != nil {
		return err
	}
	if err := privateRegularFile(filepath.Join(dir, controlFilename)); err != nil {
		return err
	}
	walExists := true
	for _, name := range controlSidecars {
		err := privateRegularFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			if name == controlFilename+"-wal" {
				walExists = false
			}
			continue
		}
		if err != nil {
			return err
		}
	}
	for _, name := range bootstrapLocks {
		if err := privateRegularFile(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return verifyInitializedCatalog(ctx, dir, walExists)
}

func openInitializedCheckDB(dir string, walExists bool) (*sql.DB, error) {
	if !walExists {
		return openImmutableControlDB(dir)
	}
	if err := rejectLegacyWALHeader(dir); err != nil {
		return nil, err
	}
	return openControlDB(dir, false)
}

func verifyInitializedCatalog(ctx context.Context, dir string, walExists bool) error {
	db, err := openInitializedCheckDB(dir, walExists)
	if err != nil {
		return err
	}
	err = verifyCatalog(ctx, db)
	return errors.Join(err, db.Close())
}

func rejectLegacyWALHeader(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	version, ok := headerUserVersion(root)
	if ok && version != 0 && version != uint32(schemaVersion) {
		return &SchemaError{Version: int(version)}
	}
	return nil
}

func inspectBootstrap(ctx context.Context, dir string) error {
	controlPath := filepath.Join(dir, controlFilename)
	err := privateRegularFile(controlPath)
	if errors.Is(err, os.ErrNotExist) {
		return validateBootstrapEntries(dir, false, true)
	}
	if err != nil {
		return err
	}
	version, err := snapshotCatalogVersion(ctx, dir)
	if err != nil {
		return err
	}
	if version == schemaVersion {
		return nil
	}
	if version != 0 {
		return &SchemaError{Version: version}
	}
	// Only a 0-byte empty control.db (from an interrupted non-atomic create) may be resumed.
	info, err := os.Lstat(controlPath)
	if err != nil {
		return err
	}
	if info.Size() != 0 {
		return ErrInvalid
	}
	return validateBootstrapEntries(dir, true, true)
}

func snapshotCatalogVersion(ctx context.Context, dir string) (int, error) {
	snap, cleanup, err := copyControlSnapshot(ctx, dir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = cleanup() }()
	db, err := openControlDB(snap, false)
	if err != nil {
		return 0, err
	}
	version, err := controlCatalogVersion(ctx, db)
	if err == nil && version == schemaVersion {
		err = verifyCatalog(ctx, db)
	}
	return version, errors.Join(err, db.Close())
}

func validateBootstrapEntries(dir string, allowSidecars, allowStage bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !allowedBootstrapEntry(entry.Name(), allowSidecars, allowStage) {
			return ErrInvalid
		}
		if err := privateRegularFile(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func allowedBootstrapEntry(name string, allowSidecars, allowStage bool) bool {
	switch name {
	case controlFilename, bootstrapLocks[0], bootstrapLocks[1]:
		return true
	case controlSidecars[0], controlSidecars[1]:
		return allowSidecars
	case controlStageFiles[0], controlStageFiles[1], controlStageFiles[2]:
		return allowStage
	default:
		return false
	}
}

func ensureBootstrapDatabase(ctx context.Context, dir string) error {
	path := filepath.Join(dir, controlFilename)
	err := privateRegularFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return publishStagedBaseline(ctx, dir)
	}
	if err != nil {
		return err
	}
	version, err := snapshotCatalogVersion(ctx, dir)
	if err != nil {
		return err
	}
	if version == schemaVersion {
		return removeNamedFiles(dir, controlStageFiles[:])
	}
	if version != 0 {
		return &SchemaError{Version: version}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Size() != 0 {
		return ErrInvalid
	}
	if err := removeNamedFiles(dir, controlSidecars[:]); err != nil {
		return err
	}
	return publishStagedBaseline(ctx, dir)
}

func publishStagedBaseline(ctx context.Context, dir string) (retErr error) {
	if err := removeNamedFiles(dir, controlStageFiles[:]); err != nil {
		return err
	}
	stagePath := filepath.Join(dir, controlStageFilename)
	// #nosec G304 -- Path is fixed controlStageFilename inside the verified private state directory.
	f, err := os.OpenFile(stagePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			_ = removeNamedFiles(dir, controlStageFiles[:])
		}
	}()
	if err := stageBaselineSchema(ctx, stagePath); err != nil {
		return err
	}
	if err := syncFile(stagePath); err != nil {
		return err
	}
	if err := removeNamedFiles(dir, controlStageFiles[1:]); err != nil {
		return err
	}
	if err := os.Rename(stagePath, filepath.Join(dir, controlFilename)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func stageBaselineSchema(ctx context.Context, stagePath string) error {
	db, err := openControlFile(stagePath, true)
	if err != nil {
		return err
	}
	err = installBaseline(ctx, db)
	if err == nil {
		err = checkpointTruncate(ctx, db)
	}
	return errors.Join(err, db.Close())
}

func checkpointTruncate(ctx context.Context, db *sql.DB) error {
	var busy, logFrames, checkpointed int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 || logFrames != checkpointed {
		return ErrConflict
	}
	return nil
}

func removeNamedFiles(dir string, names []string) error {
	for _, name := range names {
		path := filepath.Join(dir, name)
		err := privateRegularFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func syncFile(path string) error {
	// #nosec G304 -- Path is fixed controlStageFilename inside the verified private state directory.
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func syncDirectory(dir string) error {
	// #nosec G304 -- Verified private control-store directory opened only to fsync directory entries.
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func installBaseline(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return ErrInvalid
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	version, err := controlCatalogVersion(ctx, tx)
	if err != nil {
		return err
	}
	switch version {
	case 0:
		if _, err := tx.ExecContext(ctx, schemaV38); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return migrate(ctx, db, migrations)
	case schemaVersion:
		return nil
	default:
		return &SchemaError{Version: version}
	}
}

func ensureBootstrapLocks(ctx context.Context, dir string) error {
	snapshot, cleanup, err := copyControlSnapshot(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { _ = cleanup() }()
	db, err := openControlDB(snapshot, false)
	if err != nil {
		return err
	}
	var generation, revision int64
	err = db.QueryRowContext(ctx, "SELECT generation,store_revision FROM target WHERE singleton=1").Scan(&generation, &revision)
	if err := errors.Join(err, db.Close()); err != nil {
		return err
	}
	for _, name := range bootstrapLocks {
		path := filepath.Join(dir, name)
		if err := ensureBootstrapLock(path, generation == 0 && revision == 0); err != nil {
			return err
		}
	}
	return nil
}

func ensureBootstrapLock(path string, fresh bool) error {
	err := privateRegularFile(path)
	if !fresh || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := openPrivateFile(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func controlCatalogVersion(ctx context.Context, q catalogQuery) (int, error) {
	var version int
	var hasSchema, hasLegacy bool
	err := q.QueryRowContext(ctx, `SELECT user_version,
        EXISTS (SELECT 1 FROM sqlite_schema),
        EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='schema_version')
        FROM pragma_user_version`).Scan(&version, &hasSchema, &hasLegacy)
	if err != nil {
		return 0, err
	}
	if hasLegacy {
		if err := q.QueryRowContext(ctx, "SELECT version FROM schema_version").Scan(&version); err != nil {
			return 0, err
		}
		return version, &SchemaError{Version: version}
	}
	if version == 0 && hasSchema {
		return 0, &SchemaError{Version: version}
	}
	return version, nil
}

func privateRegularFile(path string) error {
	if err := readOnlyOwner(path); err != nil {
		return err
	}
	// #nosec G703 -- Caller supplies a fixed control filename inside an already validated private directory.
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return ErrInvalid
	}
	return nil
}

func openControlDB(dir string, write bool) (*sql.DB, error) {
	return openControlFile(filepath.Join(dir, controlFilename), write)
}

func openControlFile(path string, write bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	if write {
		q.Set("mode", "rw")
		q.Set("_txlock", "immediate")
		q.Add("_pragma", "synchronous(FULL)")
		q.Add("_pragma", "foreign_keys(ON)")
	} else {
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(ON)")
	}
	q.Add("_pragma", "busy_timeout("+strconv.FormatInt(lockWait.Milliseconds(), 10)+")")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

func openImmutableControlDB(dir string) (*sql.DB, error) {
	return openImmutableControlFile(filepath.Join(dir, controlFilename))
}

func openImmutableControlFile(path string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("immutable", "1")
	q.Add("_pragma", "query_only(ON)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

func headerUserVersion(root *os.Root) (uint32, bool) {
	f, err := root.Open(controlFilename)
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	var header [100]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return 0, false
	}
	if string(header[:16]) != "SQLite format 3\x00" {
		return 0, false
	}
	return binary.BigEndian.Uint32(header[60:64]), true
}

func classifyLiveSchemaWithoutSidecars(ctx context.Context, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	_, walErr := root.Lstat(controlFilename + "-wal")
	if errors.Is(walErr, os.ErrNotExist) {
		return inspectImmutableSchema(ctx, dir)
	}
	if walErr != nil {
		return walErr
	}
	if version, ok := headerUserVersion(root); ok && version == uint32(schemaVersion) {
		return nil
	}
	return inspectSnapshotSchema(ctx, dir)
}

func verifyCatalog(ctx context.Context, db *sql.DB) error {
	return verifyCatalogAt(ctx, db, schemaVersion)
}

func verifyCatalogAt(ctx context.Context, db *sql.DB, want int) error {
	version, err := controlCatalogVersion(ctx, db)
	if err != nil {
		return err
	}
	if version != want {
		return &SchemaError{Version: version}
	}
	if err := verifyTables(ctx, db); err != nil {
		return err
	}
	var generation, revision int64
	err = db.QueryRowContext(ctx, "SELECT generation,store_revision FROM target WHERE singleton=1").Scan(&generation, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalid
	}
	return err
}

func verifyTables(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT type, name FROM sqlite_schema
		WHERE type='trigger' OR (type='table' AND substr(name, 1, 7) <> 'sqlite_')
		ORDER BY type, name`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	index := 0
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return err
		}
		if kind != "table" || index >= len(expectedTables) || name != expectedTables[index] {
			return ErrInvalid
		}
		index++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if index != len(expectedTables) {
		return ErrInvalid
	}
	return nil
}

func inspectImmutableSchema(ctx context.Context, dir string) error {
	db, err := openImmutableControlDB(dir)
	if err != nil {
		return err
	}
	err = verifyCatalog(ctx, db)
	return errors.Join(err, db.Close())
}

func inspectSnapshotSchema(ctx context.Context, dir string) error {
	snap, cleanup, err := copyControlSnapshot(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { _ = cleanup() }()
	db, err := openControlDB(snap, false)
	if err != nil {
		return err
	}
	err = verifyCatalog(ctx, db)
	return errors.Join(err, db.Close())
}
