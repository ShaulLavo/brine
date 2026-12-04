// Package appfiles keeps delivered app files on the host. Entries are
// content-addressed by SHA-256 and split per app. The control database holds
// the authoritative bytes in each plan's desired input; this store is a cache
// that every publish verifies and repairs.
package appfiles

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"syscall"

	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
)

// Directory is the store, relative to the runner home. HostRoot is the same
// directory for the enrolled runner, rendered into Quadlet Volume lines,
// because Quadlet treats only absolute sources as bind paths.
const (
	Directory = ".local/share/brine/files"
	HostRoot  = "/home/brine/" + Directory
)

var (
	appPattern    = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	entryPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ErrInvalid refuses malformed app names, digests or store entries.
var ErrInvalid = errors.New("appfiles: invalid delivered file")

// HostPath is the absolute store entry for one digest.
func HostPath(app, digest string) (string, error) {
	if !appPattern.MatchString(app) || !digestPattern.MatchString(digest) {
		return "", ErrInvalid
	}
	return path.Join(HostRoot, app, strings.TrimPrefix(digest, "sha256:")), nil
}

// IsHostPath reports whether p names a store entry of app.
func IsHostPath(app, p string) bool {
	directory, name := path.Split(p)
	return appPattern.MatchString(app) && directory == HostRoot+"/"+app+"/" && entryPattern.MatchString(name)
}

// Store operates under one home directory through os.Root confinement.
type Store struct{ Home string }

func (s Store) open(app string) (*os.Root, string, error) {
	if !appPattern.MatchString(app) {
		return nil, "", ErrInvalid
	}
	root, err := os.OpenRoot(s.Home)
	if err != nil {
		return nil, "", err
	}
	return root, path.Join(Directory, app), nil
}

// Publish writes every file into the app directory with mode 0444. An existing
// entry with the right bytes is kept; a wrong one is replaced atomically.
func (s Store) Publish(ctx context.Context, app string, files []policy.File) error {
	if len(files) == 0 {
		return nil
	}
	root, directory, err := s.open(app)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := ensureDirectory(root, directory); err != nil {
		return err
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := publishOne(root, directory, f); err != nil {
			return err
		}
	}
	return syncDirectory(root, directory)
}

func publishOne(root *os.Root, directory string, f policy.File) error {
	if !digestPattern.MatchString(f.SHA256) || digest(f.Content) != f.SHA256 || len(f.Content) > spec.MaxFileBytes {
		return ErrInvalid
	}
	name := path.Join(directory, strings.TrimPrefix(f.SHA256, "sha256:"))
	if current, err := readEntry(root, name); err == nil && digest(current) == f.SHA256 {
		return nil
	}
	temporary := path.Join(directory, "."+rand.Text()+".tmp")
	if err := writeTemporary(root, temporary, f.Content); err != nil {
		_ = root.Remove(temporary)
		return err
	}
	if err := root.Rename(temporary, name); err != nil {
		_ = root.Remove(temporary)
		return err
	}
	return nil
}

func writeTemporary(root *os.Root, name string, content []byte) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(content); err != nil {
		return err
	}
	// Any container uid reads the inode; nobody writes it.
	if err := file.Chmod(0o444); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}

// readEntry reads a regular, bounded entry without following a final symlink.
func readEntry(root *os.Root, name string) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > spec.MaxFileBytes {
		return nil, ErrInvalid
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(io.LimitReader(file, spec.MaxFileBytes+1))
}

// Prune removes entries of app outside keep (digests), including abandoned
// temporary files. A missing app directory is already pruned.
func (s Store) Prune(ctx context.Context, app string, keep []string) error {
	root, directory, err := s.open(app)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	retained := map[string]bool{}
	for _, d := range keep {
		retained[strings.TrimPrefix(d, "sha256:")] = true
	}
	entries, err := readDirectory(root, directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if retained[entry.Name()] {
			continue
		}
		if err := root.RemoveAll(path.Join(directory, entry.Name())); err != nil {
			return err
		}
	}
	return syncDirectory(root, directory)
}

// Remove deletes the app's whole directory after its unit is gone.
func (s Store) Remove(_ context.Context, app string) error {
	root, directory, err := s.open(app)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(directory); err != nil {
		return err
	}
	return syncDirectory(root, Directory)
}

func readDirectory(root *os.Root, directory string) ([]fs.DirEntry, error) {
	info, err := root.Lstat(directory)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrInvalid
	}
	dir, err := root.Open(directory)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return dir.ReadDir(-1)
}

// ensureDirectory creates each store component as a private directory and
// refuses symlinks or other file types on the way.
func ensureDirectory(root *os.Root, directory string) error {
	current := ""
	for _, component := range strings.Split(directory, "/") {
		current = path.Join(current, component)
		err := root.Mkdir(current, 0o700)
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return ErrInvalid
		}
	}
	return root.Chmod(directory, 0o700)
}

func syncDirectory(root *os.Root, directory string) error {
	dir, err := root.Open(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func digest(content []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(content)) }
