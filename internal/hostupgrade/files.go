package hostupgrade

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func readPrivate(path string, limit int64) ([]byte, error) {
	// #nosec G304 -- Fixed root-owned upgrade paths.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errInvalidRecord
	}
	return raw, nil
}

func writeFileSynced(path string, raw []byte, mode os.FileMode) error {
	if err := removeFile(path); err != nil {
		return err
	}
	// #nosec G304 -- Fixed temporary names inside the root-owned upgrade directory.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	return errors.Join(err, f.Chmod(mode), f.Sync(), f.Close())
}

// copySynced copies src to a fresh temporary beside dst, sets its owner and
// mode, syncs it and renames it over dst. The caller syncs dst's directory.
func copySynced(src, dst string, mode os.FileMode, uid, gid int) error {
	staged := filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+".new")
	if err := removeFile(staged); err != nil {
		return err
	}
	// #nosec G304 -- Callers pass fixed Brine binary and store paths.
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	// #nosec G304 -- Fixed temporary name beside a fixed destination.
	out, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	err = errors.Join(err, out.Chown(uid, gid), out.Chmod(mode), out.Sync(), out.Close())
	if err != nil {
		return errors.Join(err, removeFile(staged))
	}
	return os.Rename(staged, dst)
}

func removeFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func syncDir(dir string) error {
	// #nosec G304 -- Fixed directories opened only to sync their entries.
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// ownedRegular reports whether path is a regular file, not a link, owned by uid.
func ownedRegular(path string, uid int) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid && st.Nlink == 1
}
