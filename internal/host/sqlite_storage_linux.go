//go:build linux

package host

import (
	"context"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
)

// inspectSQLiteStorage opens only held RO metadata descriptors. The ordinary
// schema observer remains separate; this performs no SQLite or container probe.
func inspectSQLiteStorage(ctx context.Context, binding data.SQLiteDatabaseBinding) (out data.SQLiteStorageObservation, err error) {
	root, err := data.RetainSQLiteRoot(ctx, string(binding.Root))
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	directory, err := root.RetainDirectory(binding)
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	out.BootID, err = sqliteRootBootID()
	if err != nil {
		return out, err
	}
	out.RootKey, err = sqliteChangeCaptureFileIdentity(root.File())
	if err != nil {
		return out, err
	}
	out.DirectoryKey, err = sqliteChangeCaptureFileIdentity(directory.File())
	if err != nil {
		return out, err
	}
	out.Root, err = root.Evidence(ctx)
	if err != nil {
		return out, err
	}
	out.RootDirectory, out.Directory = root.Location(), directory.Location()
	if err = out.Validate(); err != nil {
		return out, err
	}
	if err = directory.Recheck(ctx); err != nil {
		return out, err
	}
	rootKey, err := sqliteChangeCaptureFileIdentity(root.File())
	if err != nil || rootKey != out.RootKey {
		return out, errors.Join(data.ErrInvalid, err)
	}
	directoryKey, err := sqliteChangeCaptureFileIdentity(directory.File())
	if err != nil || directoryKey != out.DirectoryKey {
		return out, errors.Join(data.ErrInvalid, err)
	}
	boot, err := sqliteRootBootID()
	if err != nil || boot != out.BootID {
		return out, errors.Join(data.ErrInvalid, err)
	}
	return out, directory.Recheck(ctx)
}
