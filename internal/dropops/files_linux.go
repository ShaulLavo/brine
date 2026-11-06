//go:build linux

package dropops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/ShaulLavo/brine/internal/dropartifact"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

// Identity pins ownership, object and filesystem, including bind-mount identity.
type Identity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
	Mount  uint64 `json:"mount"`
	UID    uint32 `json:"uid"`
	Mode   uint32 `json:"mode"`
	Links  uint64 `json:"links"`
}

func identity(f *os.File) (Identity, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return Identity{}, err
	}
	var sx unix.Statx_t
	if err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &sx); err != nil {
		return Identity{}, err
	}
	if sx.Mask&unix.STATX_MNT_ID == 0 {
		return Identity{}, refuse()
	}
	links := st.Nlink
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		links = 0
	}
	return Identity{uint64(st.Dev), st.Ino, sx.Mnt_id, st.Uid, st.Mode, links}, nil
}
func hash(raw []byte) string { h := sha256.Sum256(raw); return "sha256:" + hex.EncodeToString(h[:]) }
func refuse() error          { return result.New(result.Conflict, nil) }

// PinRoot opens an existing operator-selected root without following any path
// component. It creates nothing and is not evidence of gateway installation.
func PinRoot(path string) (Identity, error) {
	f, err := openAbsolute(path)
	if err != nil {
		return Identity{}, err
	}
	defer func() { _ = f.Close() }()
	id, err := identity(f)
	if err != nil || int64(id.UID) != int64(os.Geteuid()) || id.Mode != unix.S_IFDIR|0700 {
		return Identity{}, refuse()
	}
	return id, nil
}
func openAbsolute(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, refuse()
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "drop-root"), nil
}

type Filesystem struct {
	root     *os.Root
	file     *os.File
	expected Identity
}

// OpenFilesystem requires the caller's pinned root identity. os.Root alone does
// not establish no-follow pathname acquisition, mount identity or ownership.
func OpenFilesystem(path string, expected Identity) (*Filesystem, error) {
	f, err := openAbsolute(path)
	if err != nil {
		return nil, err
	}
	got, err := identity(f)
	if err != nil || got != expected || int64(got.UID) != int64(os.Geteuid()) || got.Mode != unix.S_IFDIR|0700 {
		_ = f.Close()
		return nil, refuse()
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	fs := &Filesystem{root: root, file: f, expected: expected}
	if err = fs.checkRoot(); err != nil {
		_ = fs.Close()
		return nil, err
	}
	return fs, nil
}
func (f *Filesystem) Close() error { return errors.Join(f.root.Close(), f.file.Close()) }
func (f *Filesystem) checkRoot() error {
	held, err := f.root.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = held.Close() }()
	got, err := identity(held)
	if err != nil || got != f.expected {
		return refuse()
	}
	return nil
}
func (f *Filesystem) open(path string, flags uint64, mode uint32) (*os.File, error) {
	fd, err := unix.Openat2(int(f.file.Fd()), path, &unix.OpenHow{Flags: flags | unix.O_NOFOLLOW | unix.O_CLOEXEC, Mode: uint64(mode), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "drop-object")
	id, err := identity(file)
	if err != nil || id.Device != f.expected.Device || id.Mount != f.expected.Mount || id.UID != f.expected.UID {
		_ = file.Close()
		return nil, refuse()
	}
	return file, nil
}
func (f *Filesystem) directory(path string) error {
	err := unix.Mkdirat(int(f.file.Fd()), path, 0700)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	d, err := f.open(path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	id, err := identity(d)
	if err != nil || id.Mode != unix.S_IFDIR|0700 {
		return refuse()
	}
	return d.Sync()
}

type UploadFiles struct {
	Root      Identity `json:"root"`
	Directory Identity `json:"directory"`
	Archive   Identity `json:"archive"`
	Tree      Identity `json:"tree"`
}

func (f *Filesystem) setup(upload string) (UploadFiles, error) {
	if err := f.checkRoot(); err != nil {
		return UploadFiles{}, err
	}
	for _, p := range []string{"uploads", "content", "trash", "uploads/" + upload} {
		if err := f.directory(p); err != nil {
			return UploadFiles{}, err
		}
	}
	dir, err := f.open("uploads/"+upload, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return UploadFiles{}, err
	}
	defer func() { _ = dir.Close() }()
	archive, err := f.open("uploads/"+upload+"/input", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return UploadFiles{}, err
	}
	defer func() { _ = archive.Close() }()
	d, err := identity(dir)
	if err != nil {
		return UploadFiles{}, err
	}
	a, err := identity(archive)
	if err != nil {
		return UploadFiles{}, err
	}
	if err = errors.Join(archive.Sync(), dir.Sync(), f.file.Sync()); err != nil {
		return UploadFiles{}, err
	}
	if err = f.directory("uploads/" + upload + "/tree"); err != nil {
		return UploadFiles{}, err
	}
	tree, err := f.open("uploads/"+upload+"/tree", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return UploadFiles{}, err
	}
	ti, err := identity(tree)
	_ = tree.Close()
	if err != nil {
		return UploadFiles{}, err
	}
	if err = unix.Syncfs(int(f.file.Fd())); err != nil {
		return UploadFiles{}, err
	}
	return UploadFiles{Root: f.expected, Directory: d, Archive: a, Tree: ti}, nil
}
func (f *Filesystem) archive(upload string, expected UploadFiles) (*os.File, error) {
	if expected.Root != f.expected {
		return nil, refuse()
	}
	d, err := f.open("uploads/"+upload, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	got, err := identity(d)
	_ = d.Close()
	if err != nil || got != expected.Directory {
		return nil, refuse()
	}
	a, err := f.open("uploads/"+upload+"/input", unix.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	got, err = identity(a)
	if err != nil || got != expected.Archive || got.Mode != unix.S_IFREG|0600 || got.Links != 1 {
		_ = a.Close()
		return nil, refuse()
	}
	return a, nil
}
func (f *Filesystem) Capacity(reserveBytes, reserveInodes int64) (store.DropCapacity, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.file.Fd()), &st); err != nil {
		return store.DropCapacity{}, err
	}
	if st.Bsize <= 0 || st.Bsize > 1<<30 || st.Bavail > 1<<60 || st.Ffree > 1<<60 {
		return store.DropCapacity{}, refuse()
	}
	if st.Bavail > 1<<60/uint64(st.Bsize) {
		return store.DropCapacity{}, refuse()
	}
	key := []byte(fmt.Sprintf("brine-filesystem-v1:%d", f.expected.Device))
	return store.DropCapacity{Filesystem: hash(key), AvailableBytes: int64(st.Bavail) * st.Bsize, AvailableInodes: int64(st.Ffree), ReserveBytes: reserveBytes, ReserveInodes: reserveInodes}, nil
}

type SealMember struct {
	Path     string   `json:"path"`
	Identity Identity `json:"identity"`
	Size     int64    `json:"size"`
	Digest   string   `json:"digest,omitempty"`
}
type Seal struct {
	Root    Identity          `json:"root"`
	Upload  UploadFiles       `json:"upload"`
	Tree    dropartifact.Tree `json:"tree"`
	Members []SealMember      `json:"members"`
}

func (f *Filesystem) extract(ctx context.Context, upload string, expected UploadFiles, in store.DropUploadInput, limits dropartifact.Limits) (Seal, error) {
	a, err := f.archive(upload, expected)
	if err != nil {
		return Seal{}, err
	}
	defer func() { _ = a.Close() }()
	got, err := fileHash(ctx, a, in.InputBytes)
	if err != nil || got != in.InputSHA256 {
		return Seal{}, refuse()
	}
	path := "uploads/" + upload + "/tree"
	if err = f.cleanWorkspace(ctx, path, expected.Tree, limits.Files); err != nil {
		return Seal{}, err
	}
	// Acquisition is kernel no-follow first, then os.Root must select that inode.
	held, err := f.open(path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return Seal{}, err
	}
	defer func() { _ = held.Close() }()
	dst, err := f.root.OpenRoot(path)
	if err != nil {
		return Seal{}, err
	}
	defer func() { _ = dst.Close() }()
	check, err := dst.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return Seal{}, err
	}
	one, e1 := identity(held)
	two, e2 := identity(check)
	_ = check.Close()
	if e1 != nil || e2 != nil || one != two {
		return Seal{}, refuse()
	}
	name := in.FileName
	if name == "" {
		name = "index.html"
	}
	tree, err := dropartifact.Extract(ctx, a, in.InputBytes, dropartifact.Format(in.Format), name, dst, limits)
	if err != nil {
		return Seal{}, err
	}
	members, err := f.census(ctx, path, limits.Files)
	if err != nil {
		return Seal{}, err
	}
	root, err := identity(held)
	if err != nil {
		return Seal{}, err
	}
	return Seal{root, expected, tree, members}, nil
}
func fileHash(ctx context.Context, f *os.File, size int64) (string, error) {
	info, err := f.Stat()
	if err != nil || info.Size() != size {
		return "", refuse()
	}
	h := sha256.New()
	n, err := io.Copy(h, &boundedReader{ctx: ctx, r: io.NewSectionReader(f, 0, size)})
	if err != nil || n != size {
		return "", errors.Join(err, refuse())
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

type boundedReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *boundedReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
func (f *Filesystem) census(ctx context.Context, path string, max int) ([]SealMember, error) {
	return f.walkCensus(ctx, path, max, false)
}
func (f *Filesystem) walkCensus(ctx context.Context, path string, max int, cleanup bool) ([]SealMember, error) {
	out := []SealMember{}
	expanded := int64(0)
	pending := []string{"."}
	for len(pending) > 0 {
		rel := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entry, children, err := f.member(ctx, path, rel, cleanup)
		if err != nil {
			return nil, err
		}
		expanded += entry.Size
		if expanded > 64<<20 {
			return nil, refuse()
		}
		out = append(out, entry)
		if len(out)+len(pending)+len(children) > max+1 {
			return nil, refuse()
		}
		pending = append(pending, children...)
	}
	slices.SortFunc(out, func(a, b SealMember) int {
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	return out, nil
}
func (f *Filesystem) member(ctx context.Context, path, rel string, cleanup bool) (SealMember, []string, error) {
	file, err := f.open(path+"/"+rel, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return SealMember{}, nil, err
	}
	defer func() { _ = file.Close() }()
	id, err := identity(file)
	if err != nil {
		return SealMember{}, nil, err
	}
	m := SealMember{Path: rel, Identity: id}
	if (id.Mode == unix.S_IFREG|0444 || cleanup && id.Mode == unix.S_IFREG|0600) && id.Links == 1 {
		info, err := file.Stat()
		if err != nil {
			return m, nil, err
		}
		if info.Size() < 0 || info.Size() > 64<<20 {
			return m, nil, refuse()
		}
		m.Size = info.Size()
		m.Digest, err = fileHash(ctx, file, m.Size)
		return m, nil, err
	}
	if id.Mode != unix.S_IFDIR|0555 && (!cleanup && rel != "." || id.Mode != unix.S_IFDIR|0700) {
		return m, nil, refuse()
	}
	names, err := file.Readdirnames(10002)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	children := make([]string, len(names))
	for i, name := range names {
		children[i] = filepath.Join(rel, name)
	}
	return m, children, err
}
func (f *Filesystem) verifySeal(ctx context.Context, upload string, s Seal) error {
	if s.Upload.Root != f.expected {
		return refuse()
	}
	members, err := f.census(ctx, "uploads/"+upload+"/tree", len(s.Members))
	if err != nil {
		return err
	}
	a, _ := json.Marshal(members)
	b, _ := json.Marshal(s.Members)
	if string(a) != string(b) {
		return refuse()
	}
	return nil
}

func (f *Filesystem) materialize(ctx context.Context, upload, incarnation string, s Seal) error {
	source := "uploads/" + upload + "/tree"
	target := "content/" + incarnation
	before, err := f.census(ctx, source, len(s.Members))
	if errors.Is(err, os.ErrNotExist) {
		return f.verifyContent(ctx, upload, target, s)
	}
	if err != nil {
		return err
	}
	if !sameSealedMembers(before, s.Members) {
		return refuse()
	}
	held, err := f.open(source, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = held.Close() }()
	if err = held.Chmod(0700); err != nil {
		return err
	}
	if err = unix.Renameat2(int(f.file.Fd()), source, int(f.file.Fd()), target, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return f.verifyContent(ctx, upload, target, s)
}
func (f *Filesystem) verifyContent(ctx context.Context, upload, target string, s Seal) error {
	actual, err := f.census(ctx, target, len(s.Members))
	if err != nil {
		return err
	}
	if !sameSealedMembers(actual, s.Members) {
		return refuse()
	}
	tree, err := f.open(target, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	if err = tree.Chmod(0555); err != nil {
		_ = tree.Close()
		return err
	}
	if err = tree.Close(); err != nil {
		return err
	}
	content, err := f.open("content", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = content.Close() }()
	source, err := f.open("uploads/"+upload, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	return errors.Join(unix.Syncfs(int(f.file.Fd())), source.Sync(), content.Sync())
}

func sameSealedMembers(actual, expected []SealMember) bool {
	if len(actual) != len(expected) {
		return false
	}
	for i, entry := range actual {
		if entry.Path == "." && entry.Identity.Mode == unix.S_IFDIR|0700 {
			entry.Identity.Mode = unix.S_IFDIR | 0555
		}
		if entry != expected[i] {
			return false
		}
	}
	return true
}

func (f *Filesystem) checkAbsent(paths ...string) error {
	for _, path := range paths {
		file, err := f.open(path, unix.O_RDONLY|unix.O_NONBLOCK, 0)
		if file != nil {
			_ = file.Close()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return refuse()
		}
	}
	return nil
}
