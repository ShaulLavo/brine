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

// firstOwned indexes the first path component Brine owns: the store
// directory itself, then each app directory below it. Owned directories must
// be runner-owned and private, with no default ACL.
var firstOwned = strings.Count(Directory, "/")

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

// Store operates under one home directory. Every operation walks the store
// path one component at a time and refuses a symlink or non-directory at any
// level, then works only inside the verified directory.
type Store struct {
	Home string
	// syncDirectory makes a directory's entries durable. Tests inject faults.
	syncDirectory func(dir *os.File) error
}

// Publish writes every file into the app directory with mode 0444 and no ACL.
// An existing sealed entry with the right bytes is kept; any other entry is
// replaced atomically. Every directory on the path is synced into its parent
// on each publish, so a unit staged after Publish never outlives its bind
// source across a crash, even when an earlier attempt failed after mkdir.
func (s Store) Publish(ctx context.Context, app string, files []policy.File) error {
	if len(files) == 0 {
		return nil
	}
	if !appPattern.MatchString(app) {
		return ErrInvalid
	}
	directory, _, err := s.walk(append(strings.Split(Directory, "/"), app), true)
	if err != nil {
		return err
	}
	defer func() { _ = directory.Close() }()
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := publishOne(directory, f); err != nil {
			return err
		}
	}
	return s.sync(directory)
}

func publishOne(directory *os.Root, f policy.File) error {
	if !digestPattern.MatchString(f.SHA256) || digest(f.Content) != f.SHA256 || len(f.Content) > spec.MaxFileBytes {
		return ErrInvalid
	}
	name := strings.TrimPrefix(f.SHA256, "sha256:")
	if entry, found := readEntry(directory, name); found && entry.Sealed && entry.Digest == f.SHA256 {
		return nil
	}
	temporary := "." + rand.Text() + ".tmp"
	if err := writeTemporary(directory, temporary, f.Content); err != nil {
		_ = directory.Remove(temporary)
		return err
	}
	if err := directory.Rename(temporary, name); err != nil {
		_ = directory.Remove(temporary)
		return err
	}
	return nil
}

func writeTemporary(directory *os.Root, name string, content []byte) error {
	file, err := directory.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(content); err != nil {
		return err
	}
	// An inherited access ACL can deny a container uid that mode 0444 admits.
	if err := clearACL(file, accessACL); err != nil {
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

// Entry is one measured store entry. Sealed reports the state Publish leaves:
// a regular file with one link, owned by this process's user, mode 0444 and
// no access ACL, in private runner-owned store and app directories, so any
// container uid can read it and nobody else can write or replace it.
// Digest is the SHA-256 of a sealed entry's content and empty otherwise.
// Unreadable reports an entry whose state could not be observed.
type Entry struct {
	Name       string
	Digest     string
	Sealed     bool
	Unreadable bool
}

// readEntry measures one entry without following a final symlink. Publish
// and Inspect share it, so drift reports exactly what publication repairs.
// found is false only when the entry does not exist.
func readEntry(directory *os.Root, name string) (Entry, bool) {
	info, err := directory.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return Entry{}, false
	}
	entry := Entry{Name: name}
	if err != nil {
		entry.Unreadable = true
		return entry, true
	}
	if !sealedMetadata(info) {
		return entry, true
	}
	digest, sealed, err := readSealed(directory, name, info)
	if err != nil {
		entry.Unreadable = true
		return entry, true
	}
	if sealed {
		entry.Digest, entry.Sealed = digest, true
	}
	return entry, true
}

// readSealed reads an entry whose metadata already seals it. It refuses a
// swapped inode, an access ACL and oversized content.
func readSealed(directory *os.Root, name string, info fs.FileInfo) (string, bool, error) {
	file, err := directory.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return "", false, err
	}
	if !os.SameFile(info, opened) || !sealedMetadata(opened) {
		return "", false, ErrInvalid
	}
	acl, err := hasACL(file, accessACL)
	if err != nil || acl {
		return "", false, err
	}
	content, err := io.ReadAll(io.LimitReader(file, spec.MaxFileBytes+1))
	if err != nil {
		return "", false, err
	}
	return digest(content), len(content) <= spec.MaxFileBytes, nil
}

func sealedMetadata(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && info.Mode().Perm() == 0o444 && st.Nlink == 1 && int(st.Uid) == os.Geteuid() && info.Size() <= spec.MaxFileBytes
}

// Inspect measures every content-addressed entry of app, sorted by name, each
// on its own: one bad entry never hides another. Entries in a store or app
// directory that is not private are unsealed. A missing store is empty.
// Other names are not store entries and are skipped.
func (s Store) Inspect(ctx context.Context, app string) ([]Entry, error) {
	if !appPattern.MatchString(app) {
		return nil, ErrInvalid
	}
	directory, private, err := s.walk(append(strings.Split(Directory, "/"), app), false)
	if errors.Is(err, fs.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = directory.Close() }()
	names, err := readDirectory(directory)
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
		entry, found := readEntry(directory, name)
		if !found {
			continue
		}
		if !private && entry.Sealed {
			entry.Digest, entry.Sealed = "", false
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
	if !appPattern.MatchString(app) {
		return ErrInvalid
	}
	directory, _, err := s.walk(append(strings.Split(Directory, "/"), app), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = directory.Close() }()
	if err := prune(ctx, directory, keep); err != nil {
		return err
	}
	return s.sync(directory)
}

// Remove prunes every entry of app after its unit is gone, then removes the
// directory if nothing else remains in it.
func (s Store) Remove(ctx context.Context, app string) error {
	if !appPattern.MatchString(app) {
		return ErrInvalid
	}
	store, _, err := s.walk(strings.Split(Directory, "/"), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	directory, err := openDirectory(store, app)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	err = prune(ctx, directory, nil)
	_ = directory.Close()
	if err != nil {
		return err
	}
	err = removeDirectory(store, app)
	if err == nil {
		return s.sync(store)
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	return err
}

func prune(ctx context.Context, directory *os.Root, keep []string) error {
	retained := map[string]bool{}
	for _, d := range keep {
		retained[strings.TrimPrefix(d, "sha256:")] = true
	}
	names, err := readDirectory(directory)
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
		if err := removeRegular(directory, name); err != nil {
			return err
		}
	}
	return nil
}

func storeName(name string) bool {
	return entryPattern.MatchString(name) || temporaryPattern.MatchString(name)
}

// removeRegular unlinks name only when it is a regular file.
func removeRegular(directory *os.Root, name string) error {
	info, err := directory.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	err = directory.Remove(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func readDirectory(directory *os.Root) ([]string, error) {
	dir, err := directory.Open(".")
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

// walk opens components below Home one at a time. Each must be a real
// directory, never a symlink. With create, a missing component is made 0700,
// and every parent is synced after its child exists, new or not, so a retry
// re-establishes durability that a failed earlier attempt left unproven.
// Owned components are then made private (see secureDirectory). private
// reports whether every owned component is runner-owned with mode 0700.
func (s Store) walk(components []string, create bool) (*os.Root, bool, error) {
	current, err := os.OpenRoot(s.Home)
	if err != nil {
		return nil, false, err
	}
	private := true
	for i, component := range components {
		next, err := s.step(current, component, create)
		_ = current.Close()
		if err != nil {
			return nil, false, err
		}
		current = next
		if i < firstOwned {
			continue
		}
		owned, err := ownedDirectory(current, create)
		if err != nil {
			_ = current.Close()
			return nil, false, err
		}
		private = private && owned
	}
	return current, private, nil
}

func (s Store) step(parent *os.Root, name string, create bool) (*os.Root, error) {
	if !create {
		return openDirectory(parent, name)
	}
	if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	child, err := openDirectory(parent, name)
	if err != nil {
		return nil, err
	}
	if err := s.sync(parent); err != nil {
		_ = child.Close()
		return nil, err
	}
	return child, nil
}

// openDirectory opens name under parent only if it is a directory and the
// opened directory is the one inspected, so a symlink swapped in is refused.
func openDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrInvalid
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = child.Close()
		return nil, errors.Join(ErrInvalid, err)
	}
	return child, nil
}

func (s Store) sync(directory *os.Root) error {
	dir, err := directory.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if s.syncDirectory != nil {
		return s.syncDirectory(dir)
	}
	return dir.Sync()
}

// ownedDirectory reports whether directory is runner-owned with mode 0700.
// With secure, a group- or world-accessible mode is reset to 0700 and any
// default ACL is cleared, through the open descriptor; a directory owned by
// another user is refused, since its owner could replace any bind source.
func ownedDirectory(directory *os.Root, secure bool) (bool, error) {
	dir, err := directory.Open(".")
	if err != nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat()
	if err != nil {
		return false, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	runner := ok && int(st.Uid) == os.Geteuid()
	private := runner && info.Mode().Perm() == 0o700
	if !secure || private && !hasDefaultACL(dir) {
		return private, nil
	}
	if !runner {
		return false, ErrInvalid
	}
	if err := dir.Chmod(0o700); err != nil {
		return false, err
	}
	return true, clearACL(dir, defaultACL)
}

func hasDefaultACL(dir *os.File) bool {
	acl, err := hasACL(dir, defaultACL)
	return acl || err != nil
}

func digest(content []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(content)) }
