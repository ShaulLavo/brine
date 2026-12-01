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
	err := privateRegularFile(filepath.Join(dir, controlFilename))
	if errors.Is(err, os.ErrNotExist) {
		entries, readErr := os.ReadDir(dir)
		if readErr != nil || len(entries) != 0 {
			return nil, errors.Join(ErrInvalid, readErr)
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	snapshot, cleanup, err := copyControlSnapshot(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cleanup() }()
	state, err := OpenReadOnly(ctx, snapshot)
	if err != nil {
		return nil, err
	}
	var proof BootstrapProof
	err = state.db.QueryRowContext(ctx, "SELECT generation,store_revision FROM target WHERE singleton=1").Scan(&proof.Generation, &proof.Revision)
	if err := errors.Join(err, state.Close()); err != nil {
		return nil, err
	}
	dbStamp, err := readBootstrapStamp(filepath.Join(dir, bootstrapFiles[0]))
	if err != nil {
		return nil, err
	}
	proof.Files[0] = dbStamp
	missingLock := false
	for index := 1; index < len(bootstrapFiles); index++ {
		stamp, err := readBootstrapStamp(filepath.Join(dir, bootstrapFiles[index]))
		if errors.Is(err, os.ErrNotExist) {
			missingLock = true
			continue
		}
		if err != nil {
			return nil, err
		}
		proof.Files[index] = stamp
	}
	if missingLock {
		if proof.Generation != 0 || proof.Revision != 0 {
			return nil, os.ErrNotExist
		}
		if err := validateBootstrapEntries(dir, false); err != nil {
			return nil, err
		}
		proof.Partial = true
		return &proof, nil
	}
	if proof.Generation == 0 && proof.Revision == 0 {
		if err := validateBootstrapEntries(dir, false); err != nil {
			return nil, err
		}
	}
	return &proof, nil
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
	if actual == nil || *actual != expected {
		return ErrConflict
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != len(bootstrapFiles) {
		return ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, name := range bootstrapFiles {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	// #nosec G304 -- Verified private control-store directory opened only to fsync removals.
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
