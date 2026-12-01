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
)

const controlFilename = "control.db"

var bootstrapLocks = [...]string{"mutation.lock", "launch.lock"}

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

func inspectBootstrap(ctx context.Context, dir string) error {
	err := privateRegularFile(filepath.Join(dir, controlFilename))
	if errors.Is(err, os.ErrNotExist) {
		return inspectEmptyBootstrapDirectory(dir)
	}
	if err != nil {
		return err
	}
	// Classify existing bytes on a private copy, including committed WAL frames.
	snap, cleanup, err := copyControlSnapshot(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { _ = cleanup() }()
	db, err := openControlDB(snap, false)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	version, err := controlCatalogVersion(ctx, db)
	if err != nil {
		return err
	}
	if version != 0 && version != SchemaVersion {
		return &SchemaError{Version: version}
	}
	return nil
}

func inspectEmptyBootstrapDirectory(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != bootstrapLocks[0] && entry.Name() != bootstrapLocks[1] {
			return ErrInvalid
		}
		if err := privateRegularFile(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func validateBootstrapEntries(dir string, allowSidecars bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !allowedBootstrapEntry(entry.Name(), allowSidecars) {
			return ErrInvalid
		}
	}
	return nil
}

func allowedBootstrapEntry(name string, allowSidecars bool) bool {
	switch name {
	case controlFilename, bootstrapLocks[0], bootstrapLocks[1]:
		return true
	case controlFilename + "-wal", controlFilename + "-shm":
		return allowSidecars
	default:
		return false
	}
}

func ensureBootstrapDatabase(ctx context.Context, dir string) error {
	path := filepath.Join(dir, controlFilename)
	// #nosec G304 -- Path is fixed controlFilename inside the verified private state directory.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		err = f.Close()
	}
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := privateRegularFile(path); err != nil {
		return err
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	version, err := controlCatalogVersion(ctx, db)
	if err != nil {
		return err
	}
	switch version {
	case SchemaVersion:
		return nil
	case 0:
		return installBaseline(ctx, db)
	default:
		return &SchemaError{Version: version}
	}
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
		return tx.Commit()
	case SchemaVersion:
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
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, controlFilename)}
	q := u.Query()
	if write {
		q.Set("mode", "rw")
		q.Set("_txlock", "immediate")
		q.Add("_pragma", "synchronous(FULL)")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "busy_timeout(5000)")
	} else {
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(ON)")
		q.Add("_pragma", "busy_timeout(100)")
	}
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
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, controlFilename)}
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
	if version, ok := headerUserVersion(root); ok && version == SchemaVersion {
		return nil
	}
	return inspectSnapshotSchema(ctx, dir)
}

func inspectImmutableSchema(ctx context.Context, dir string) error {
	db, err := openImmutableControlDB(dir)
	if err != nil {
		return err
	}
	version, err := controlCatalogVersion(ctx, db)
	if err == nil && version != SchemaVersion {
		err = &SchemaError{Version: version}
	}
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
	version, err := controlCatalogVersion(ctx, db)
	if err == nil && version != SchemaVersion {
		err = &SchemaError{Version: version}
	}
	return errors.Join(err, db.Close())
}
