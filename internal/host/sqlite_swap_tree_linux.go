//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"path"
	"strings"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/systemd"
	"golang.org/x/sys/unix"
)

var errSQLiteSwap = errors.New("host: SQLite replacement identity unavailable or changed")

// sqliteSwapTree retains every directory it has observed. A replaced namespace
// cannot redirect an effect even when the detached old inode remains accessible.
type sqliteSwapTree struct {
	rootPath   string
	root       *os.File
	dirs       map[string]*os.File
	identities map[string]sqliteprep.Location
	base       string
	operation  string
	database   data.DatabaseID
	filename   string
	rename     func(int, string, int, string, uint) error
	sync       func(*os.File) error
}

func openSQLiteSwapTree(b data.SQLiteDatabaseBinding, operation string) (*sqliteSwapTree, error) {
	relative, err := data.RelativeDirectory(b.IncarnationID, b.DatabaseID)
	if err != nil || relative != b.RelativeDirectory || !data.ValidRoot(string(b.Root)) || !sqliteChangeOperationID(operation) || b.Filename == "" || strings.ContainsAny(string(b.Filename), "/\x00") {
		return nil, errSQLiteSwap
	}
	root, err := openPathNoFollow(string(b.Root))
	if err != nil {
		return nil, err
	}
	t := &sqliteSwapTree{rootPath: string(b.Root), root: root, dirs: map[string]*os.File{".": root}, identities: map[string]sqliteprep.Location{}, base: path.Join("apps", string(b.IncarnationID)), operation: operation, database: b.DatabaseID, filename: string(b.Filename), rename: unix.Renameat2, sync: func(f *os.File) error { return f.Sync() }}
	if _, err = t.pin("."); err == nil {
		_, err = t.pin(t.base + "/databases")
	}
	if err != nil {
		return nil, errors.Join(err, t.close())
	}
	return t, nil
}

func sqliteChangeOperationID(s string) bool {
	_, err := systemd.ParseOperationID(s)
	return err == nil
}

func sqliteSwapLocation(f *os.File) (sqliteprep.Location, error) {
	s, err := statxFD(int(f.Fd()), "")
	if err != nil || s.Mode&unix.S_IFMT != unix.S_IFDIR {
		return sqliteprep.Location{}, errSQLiteSwap
	}
	l := sqliteprep.Location{Device: unix.Mkdev(s.Dev_major, s.Dev_minor), Inode: s.Ino, MountID: s.Mnt_id, UID: s.Uid, GID: s.Gid, Mode: uint32(s.Mode & 07777)}
	return l, l.Validate()
}

func (t *sqliteSwapTree) pin(relative string) (*os.File, error) {
	if f := t.dirs[relative]; f != nil {
		return f, t.checkPin(relative, f)
	}
	parent, err := t.pin(path.Dir(relative))
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(int(parent.Fd()), path.Base(relative), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), relative)
	l, err := sqliteSwapLocation(f)
	root := t.identities["."]
	if err != nil || l.Device != root.Device || l.MountID != root.MountID || l.UID != root.UID || l.GID != root.GID {
		return nil, errors.Join(errSQLiteSwap, f.Close())
	}
	t.dirs[relative], t.identities[relative] = f, l
	return f, nil
}

func (t *sqliteSwapTree) checkPin(relative string, f *os.File) error {
	l, err := sqliteSwapLocation(f)
	if err != nil {
		return err
	}
	if relative == "." && t.identities["."] == (sqliteprep.Location{}) {
		t.identities["."] = l
	}
	if l != t.identities[relative] {
		return errSQLiteSwap
	}
	if relative == "." {
		return t.checkRoot()
	}
	parent, err := t.pin(path.Dir(relative))
	if err != nil {
		return err
	}
	s, err := statxFD(int(parent.Fd()), path.Base(relative))
	if err != nil || s.Ino != l.Inode || s.Mnt_id != l.MountID || unix.Mkdev(s.Dev_major, s.Dev_minor) != l.Device || s.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errSQLiteSwap
	}
	return nil
}

func (t *sqliteSwapTree) checkRoot() error {
	f, err := openPathNoFollow(t.rootPath)
	if err != nil {
		return errSQLiteSwap
	}
	defer func() { _ = f.Close() }()
	l, err := sqliteSwapLocation(f)
	if err != nil || l != t.identities["."] {
		return errSQLiteSwap
	}
	return nil
}

func (t *sqliteSwapTree) branch(branch sqliteswap.ParentBranch) string {
	return path.Join(t.base, "sqlite-changes", t.operation, string(branch))
}
func (t *sqliteSwapTree) live() string { return t.base + "/databases" }

func (t *sqliteSwapTree) parent(branch sqliteswap.ParentBranch) (sqliteswap.Parent, error) {
	if branch == "" {
		_, err := t.pin(t.live())
		return sqliteswap.ExistingParent(t.identities[t.live()]), err
	}
	names := []string{t.base, t.base + "/sqlite-changes", path.Join(t.base, "sqlite-changes", t.operation), t.branch(branch)}
	missing := []sqliteswap.MissingFrom{sqliteswap.MissingChanges, sqliteswap.MissingOperation, sqliteswap.MissingBranch}
	for i, name := range names {
		_, err := t.pin(name)
		if err == nil {
			continue
		}
		if i == 0 || !errors.Is(err, unix.ENOENT) {
			return sqliteswap.Parent{}, err
		}
		a := sqliteswap.ParentAbsence{Ancestor: t.identities[path.Dir(name)], OperationID: t.operation, DatabaseID: t.database, Branch: branch, From: missing[i-1]} //nolint:gosec // i==0 returned above; i is bounded by the four-entry names list.
		return sqliteswap.AbsentParent(a), nil
	}
	return sqliteswap.ExistingParent(t.identities[t.branch(branch)]), nil
}

func (t *sqliteSwapTree) makePrivate(ctx context.Context, relative string) error {
	parent, err := t.pin(path.Dir(relative))
	if err != nil || ctx.Err() != nil {
		return errors.Join(errSQLiteSwap, err, ctx.Err())
	}
	if err = unix.Mkdirat(int(parent.Fd()), path.Base(relative), 0700); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	child, err := t.pin(relative)
	if err != nil || t.identities[relative].Mode != 0700 {
		return errSQLiteSwap
	}
	// Repeat these syncs for an existing link after an interrupted mkdir.
	return errors.Join(t.sync(child), t.sync(parent), t.checkPin(relative, child))
}

func (t *sqliteSwapTree) prepare(ctx context.Context) error {
	for _, name := range []string{t.base + "/sqlite-changes", path.Join(t.base, "sqlite-changes", t.operation), t.branch(sqliteswap.StagingBranch), t.branch(sqliteswap.PreservingBranch)} {
		if err := t.makePrivate(ctx, name); err != nil {
			return err
		}
	}
	return t.makePrivate(ctx, path.Join(t.branch(sqliteswap.StagingBranch), string(t.database)))
}

func (t *sqliteSwapTree) syncLinks(ctx context.Context, parents ...string) error {
	names := parents
	names = append(names, t.branch(sqliteswap.StagingBranch), t.branch(sqliteswap.PreservingBranch), path.Join(t.base, "sqlite-changes", t.operation), t.base+"/sqlite-changes", t.base)
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		f, err := t.pin(name)
		if err != nil || ctx.Err() != nil {
			return errors.Join(errSQLiteSwap, err, ctx.Err())
		}
		if err = t.sync(f); err != nil {
			return err
		}
	}
	return nil
}

func (t *sqliteSwapTree) close() error {
	var errs []error
	for name, f := range t.dirs {
		errs = append(errs, f.Close())
		delete(t.dirs, name)
	}
	t.root = nil
	return errors.Join(errs...)
}

func (t *sqliteSwapTree) forget(relative string) error {
	f := t.dirs[relative]
	delete(t.dirs, relative)
	delete(t.identities, relative)
	if f != nil {
		return f.Close()
	}
	return nil
}
