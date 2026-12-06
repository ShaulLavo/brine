//go:build linux

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

var bootstrapFiles = [...]string{controlFilename, "mutation.lock", "launch.lock"}

func InspectInitializedStore(ctx context.Context, dir string) (*BootstrapProof, error) {
	if err := readOnlyDirectory(dir); err != nil {
		return nil, err
	}
	controlPath := filepath.Join(dir, controlFilename)
	dbStamp, err := readBootstrapStamp(controlPath)
	if errors.Is(err, os.ErrNotExist) {
		return inspectAbsentControlStore(dir)
	}
	if err != nil {
		return nil, err
	}
	version, generation, revision, err := inspectBootstrapSnapshot(ctx, dir)
	if err != nil {
		return nil, err
	}
	if version == 0 {
		return inspectEmptyControlFile(dir, controlPath, dbStamp)
	}
	proof := BootstrapProof{Generation: generation, Revision: revision}
	proof.Files[0] = dbStamp
	missingLock, err := fillBootstrapLockStamps(dir, &proof)
	if err != nil {
		return nil, err
	}
	if missingLock {
		if proof.Generation != 0 || proof.Revision != 0 {
			return nil, os.ErrNotExist
		}
		if err := validateBootstrapOwnershipEntries(dir, true, true); err != nil {
			return nil, err
		}
		proof.Partial = true
		return &proof, nil
	}
	if proof.Generation == 0 && proof.Revision == 0 {
		if err := validateBootstrapOwnershipEntries(dir, true, false); err != nil {
			return nil, err
		}
	}
	return &proof, nil
}

func inspectAbsentControlStore(dir string) (*BootstrapProof, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	if err := validateBootstrapOwnershipEntries(dir, false, true); err != nil {
		return nil, err
	}
	return &BootstrapProof{Partial: true}, nil
}

func inspectBootstrapSnapshot(ctx context.Context, dir string) (int, uint64, uint64, error) {
	snapshot, cleanup, err := copyControlSnapshot(ctx, dir)
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = cleanup() }()
	db, err := openControlDB(snapshot, false)
	if err != nil {
		return 0, 0, 0, err
	}
	version, err := controlCatalogVersion(ctx, db)
	if err != nil {
		return 0, 0, 0, errors.Join(err, db.Close())
	}
	if version == 0 {
		return 0, 0, 0, db.Close()
	}
	if version != schemaVersion {
		return version, 0, 0, errors.Join(&SchemaError{Version: version}, db.Close())
	}
	var generation, revision uint64
	err = db.QueryRowContext(ctx, "SELECT generation,store_revision FROM target WHERE singleton=1").Scan(&generation, &revision)
	return version, generation, revision, errors.Join(err, db.Close())
}

func inspectEmptyControlFile(dir, controlPath string, dbStamp BootstrapFile) (*BootstrapProof, error) {
	info, err := os.Lstat(controlPath)
	if err != nil {
		return nil, err
	}
	if info.Size() != 0 {
		return nil, ErrInvalid
	}
	if err := validateBootstrapOwnershipEntries(dir, true, true); err != nil {
		return nil, err
	}
	proof := &BootstrapProof{Partial: true}
	proof.Files[0] = dbStamp
	return proof, nil
}

func fillBootstrapLockStamps(dir string, proof *BootstrapProof) (bool, error) {
	missingLock := false
	for index := 1; index < len(bootstrapFiles); index++ {
		stamp, err := readBootstrapStamp(filepath.Join(dir, bootstrapFiles[index]))
		if errors.Is(err, os.ErrNotExist) {
			missingLock = true
			continue
		}
		if err != nil {
			return false, err
		}
		proof.Files[index] = stamp
	}
	return missingLock, nil
}

func validateBootstrapOwnershipEntries(dir string, allowSidecars, allowStage bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !allowedBootstrapEntry(entry.Name(), allowSidecars, allowStage) {
			return ErrInvalid
		}
		if _, err := readBootstrapStamp(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func readBootstrapStamp(path string) (BootstrapFile, error) {
	if err := privateRegularFile(path); err != nil {
		return BootstrapFile{}, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return BootstrapFile{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return BootstrapFile{}, ErrInvalid
	}
	return BootstrapFile{Device: uint64(stat.Dev), Inode: stat.Ino}, nil
}

func RemoveInitializedStore(ctx context.Context, dir string, expected BootstrapProof) error {
	if expected.Partial || expected.Generation != 0 || expected.Revision != 0 {
		return ErrConflict
	}
	if err := readOnlyDirectory(dir); err != nil {
		return err
	}
	state := &Store{dir: dir, readOnly: true}
	launch, err := state.AcquireLaunchLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = launch.Release() }()
	mutation, err := state.TryAcquireHostLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = mutation.Release() }()
	return removeUntouchedStore(ctx, dir, expected)
}

func removeUntouchedStore(ctx context.Context, dir string, expected BootstrapProof) error {
	actual, err := InspectInitializedStore(ctx, dir)
	if err != nil {
		return err
	}
	if actual == nil || actual.Partial || *actual != expected {
		return ErrConflict
	}
	if err := drainUntouchedStoreReaders(ctx, dir); err != nil {
		return err
	}
	actual, err = InspectInitializedStore(ctx, dir)
	if err != nil {
		return err
	}
	if actual == nil || actual.Partial || *actual != expected {
		return ErrConflict
	}
	if err := validateBootstrapOwnershipEntries(dir, true, false); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, controlFilename)); err != nil {
		return err
	}
	if err := removeNamedFiles(dir, controlSidecars[:]); err != nil {
		return err
	}
	for _, name := range bootstrapLocks {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return syncDirectory(dir)
}

func drainUntouchedStoreReaders(ctx context.Context, dir string) error {
	db, err := openControlDB(dir, true)
	if err != nil {
		return err
	}
	err = checkpointTruncate(ctx, db)
	return errors.Join(err, db.Close())
}
