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
	"slices"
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
	// temporaryPattern matches Publish's temporary names ("." + rand.Text() + ".tmp").
	temporaryPattern = regexp.MustCompile(`^\.[A-Z2-7]{26}\.tmp$`)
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
// sealed entry with the right bytes is kept; any other entry is replaced
// atomically. Newly created directories are synced into their parents, so a
// unit staged after Publish never outlives its bind source across a crash.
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
	if entry, err := readEntry(root, name); err == nil && entry.Sealed && entry.Digest == f.SHA256 {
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

// Entry is one measured store entry. Digest is the SHA-256 of its content.
// Sealed reports the state Publish leaves: a regular file with one link, owned
// by this process's user, with mode 0444, so any container uid can read it and
// none can write it.
type Entry struct {
	Name   string
	Digest string
	Sealed bool
}

// readEntry reads a bounded entry without following a final symlink. Publish
// and Inspect share it, so drift reports exactly what publication repairs.
func readEntry(root *os.Root, name string) (Entry, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return Entry{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > spec.MaxFileBytes {
		return Entry{}, ErrInvalid
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return Entry{}, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return Entry{}, ErrInvalid
	}
	content, err := io.ReadAll(io.LimitReader(file, spec.MaxFileBytes+1))
	if err != nil {
		return Entry{}, err
	}
	if len(content) > spec.MaxFileBytes {
		return Entry{}, ErrInvalid
	}
	return Entry{Name: path.Base(name), Digest: digest(content), Sealed: sealed(opened)}, nil
}

func sealed(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && info.Mode().Perm() == 0o444 && st.Nlink == 1 && int(st.Uid) == os.Geteuid()
}

// Inspect measures every content-addressed entry of app, sorted by name. A
// missing app directory is an empty store. Other names are not store entries
// and are skipped. Any unreadable entry fails the whole measurement.
func (s Store) Inspect(ctx context.Context, app string) ([]Entry, error) {
	root, directory, err := s.open(app)
	if errors.Is(err, fs.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	names, err := readDirectory(root, directory)
	if errors.Is(err, fs.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	entries := []Entry{}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !entryPattern.MatchString(name) {
			continue
		}
		entry, err := readEntry(root, path.Join(directory, name))
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// Prune removes the app's content-addressed entries outside keep (digests) and
// abandoned temporary files. Cleanup removes only regular files under store
// names and never recurses, so unrelated data in the directory survives. A
// missing app directory is already pruned.
func (s Store) Prune(ctx context.Context, app string, keep []string) error {
	root, directory, err := s.open(app)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := prune(ctx, root, directory, keep); err != nil {
		return err
	}
	return syncDirectory(root, directory)
}

// Remove prunes every entry of app after its unit is gone, then removes the
// directory if nothing else remains in it.
func (s Store) Remove(ctx context.Context, app string) error {
	root, directory, err := s.open(app)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := prune(ctx, root, directory, nil); err != nil {
		return err
	}
	err = root.Remove(directory)
	if err == nil {
		return syncDirectory(root, Directory)
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		return nil
	}
	return err
}

func prune(ctx context.Context, root *os.Root, directory string, keep []string) error {
	retained := map[string]bool{}
	for _, d := range keep {
		retained[strings.TrimPrefix(d, "sha256:")] = true
	}
	names, err := readDirectory(root, directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if retained[name] || !storeName(name) {
			continue
		}
		if err := removeRegular(root, path.Join(directory, name)); err != nil {
			return err
		}
	}
	return nil
}

func storeName(name string) bool {
	return entryPattern.MatchString(name) || temporaryPattern.MatchString(name)
}

// removeRegular unlinks name only when it is a regular file.
func removeRegular(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	err = root.Remove(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func readDirectory(root *os.Root, directory string) ([]string, error) {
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
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// ensureDirectory creates each store component as a private directory and
// refuses symlinks or other file types on the way. A component it creates is
// synced into its parent before the next one.
func ensureDirectory(root *os.Root, directory string) error {
	current := ""
	for _, component := range strings.Split(directory, "/") {
		parent := current
		current = path.Join(current, component)
		created, err := mkdir(root, current)
		if err != nil {
			return err
		}
		if !created {
			continue
		}
		if err := syncDirectory(root, path.Join(".", parent)); err != nil {
			return err
		}
	}
	return root.Chmod(directory, 0o700)
}

func mkdir(root *os.Root, name string) (bool, error) {
	err := root.Mkdir(name, 0o700)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return false, err
	}
	info, statErr := root.Lstat(name)
	if statErr != nil {
		return false, statErr
	}
	if !info.IsDir() {
		return false, ErrInvalid
	}
	return err == nil, nil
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
