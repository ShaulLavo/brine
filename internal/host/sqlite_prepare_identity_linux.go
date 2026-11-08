//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

func (g *sqliteHostGuard) captureSourceIdentity(ctx context.Context, source *sqliteSource) error {
	if g.unreleased != nil || !g.scope.ReplicaCommitted {
		return nil
	}
	history, err := g.host.state.ReadSQLiteStorageHistory(ctx, g.scope.DatabaseID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrSQLiteStorageUnqualified) {
		return nil
	}
	if err != nil {
		return err
	}
	return source.beginIdentity(ctx, history)
}

func (s *sqliteSource) beginIdentity(ctx context.Context, history data.SQLiteStorageHistory) error {
	before, err := s.Recheck(ctx)
	if err != nil {
		return err
	}
	key, unsupported, err := sqlitePreparationInitialIdentity(s.root)
	// Only an unsupported initial root observation leaves ordinary preparation
	// unqualified. Once this succeeds, every other required role must succeed.
	if unsupported {
		return nil
	}
	if err != nil {
		return err
	}
	if err = s.retainIdentityChain(); err != nil {
		return err
	}
	snapshot, err := s.observeIdentity(ctx, before)
	if err != nil || snapshot.Roles[0].Key != key {
		return errors.Join(errSQLiteSource, err)
	}
	s.identity = &sqliteprep.SourceIdentityCapture{Snapshot: snapshot, ReleaseID: history.Placement.ReleaseID, ReleaseSHA256: history.Placement.ReleaseSHA256, QualificationSHA256: history.QualificationSHA256, AllocationSHA256: history.AllocationSHA256}
	_, err = s.SQLitePreparationIdentity(ctx)
	return err
}

func (s *sqliteSource) retainIdentityChain() error {
	parent := s.root
	for _, name := range s.components {
		fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		parent = os.NewFile(uintptr(fd), name)
		s.identityFiles = append(s.identityFiles, parent)
	}
	if len(s.identityFiles) != 4 {
		return errSQLiteSource
	}
	return nil
}

// SQLitePreparationIdentity is filesystem-only. CompletePrepare calls it while
// retaining release exclusion; it must never acquire another hold or Store lock.
func (s *sqliteSource) SQLitePreparationIdentity(ctx context.Context) (*sqliteprep.SourceIdentityCapture, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errSQLiteSource
	}
	if s.identity == nil {
		return nil, nil
	}
	// recheckLocked avoids recursive acquisition of the source mutex.
	before, err := s.recheckIdentityBundle(ctx)
	if err != nil {
		return nil, err
	}
	observed, err := s.observeIdentity(ctx, before)
	if err != nil {
		return nil, err
	}
	observed.CapturedAt = s.identity.Snapshot.CapturedAt
	if observed != s.identity.Snapshot {
		return nil, errSQLiteSource
	}
	copy := *s.identity
	return &copy, nil
}

func (s *sqliteSource) recheckIdentityBundle(ctx context.Context) (sqliteprep.StoppedBundle, error) {
	if err := ctx.Err(); err != nil {
		return sqliteprep.StoppedBundle{}, err
	}
	if err := s.sameDirectory(); err != nil {
		return sqliteprep.StoppedBundle{}, err
	}
	location, err := s.observeLocation()
	if err != nil || location != s.location {
		return sqliteprep.StoppedBundle{}, errSQLiteSource
	}
	var members [3]sqliteprep.Member
	for i, suffix := range []string{"", "-wal", "-journal"} {
		members[i], err = s.member(ctx, s.filename+suffix, true)
		if err != nil {
			return sqliteprep.StoppedBundle{}, err
		}
	}
	return sqliteprep.StoppedBundle{Location: location, DB: members[0], WAL: members[1], Journal: members[2], SHM: sqliteprep.Member{Presence: sqliteprep.Absent}}, nil
}

func (s *sqliteSource) observeIdentity(ctx context.Context, before sqliteprep.StoppedBundle) (out sqliteprep.SourceIdentitySnapshot, err error) {
	out.BootID, err = sqliteRootBootID()
	if err != nil {
		return out, err
	}
	out.CapturedAt = time.Now().UTC()
	files := append([]*os.File{s.root}, s.identityFiles...)
	for i, file := range files {
		out.Roles[i], err = sqliteSourceDirectoryRole(file, sqliteprep.SourceRole(i))
		if err != nil {
			return out, err
		}
	}
	for i, member := range []sqliteprep.Member{before.DB, before.WAL, before.Journal} {
		out.Roles[i+5], err = s.identityMember(sqliteprep.SourceRole(i+5), member)
		if err != nil {
			return out, err
		}
	}
	after, err := s.recheckIdentityBundle(ctx)
	if err != nil || !before.Matches(after) || !out.Matches(after) {
		return out, errors.Join(errSQLiteSource, err)
	}
	boot, err := sqliteRootBootID()
	if err != nil || boot != out.BootID {
		return out, errors.Join(errSQLiteSource, err)
	}
	return out, s.checkIdentityNames(out)
}

func sqliteSourceDirectoryRole(file *os.File, role sqliteprep.SourceRole) (sqliteprep.SourceRoleIdentity, error) {
	l, err := data.SQLiteRootFileLocation(file)
	if err != nil {
		return sqliteprep.SourceRoleIdentity{}, err
	}
	key, err := sqliteChangeCaptureFileIdentity(file)
	return sqliteprep.SourceRoleIdentity{Role: role, Location: sqliteprep.Location(l), Key: key}, err
}

func (s *sqliteSource) identityMember(role sqliteprep.SourceRole, member sqliteprep.Member) (sqliteprep.SourceRoleIdentity, error) {
	out := sqliteprep.SourceRoleIdentity{Role: role, Member: member}
	if member.Presence == sqliteprep.Absent {
		return out, nil
	}
	suffix := ""
	if role == sqliteprep.SourceWAL {
		suffix = "-wal"
	}
	if role == sqliteprep.SourceJournal {
		suffix = "-journal"
	}
	file := s.members[s.filename+suffix]
	if file == nil {
		return out, errSQLiteSource
	}
	stat, err := statxFD(int(file.Fd()), "")
	if err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Ino != member.Inode || stat.Mnt_id != member.MountID || unix.Mkdev(stat.Dev_major, stat.Dev_minor) != member.Device || stat.Uid != member.UID || stat.Gid != member.GID || uint32(stat.Mode&07777) != member.Mode || uint64(stat.Nlink) != member.Links || stat.Size != uint64(member.Size) || stat.Mtime.Sec*1e9+int64(stat.Mtime.Nsec) != member.MtimeNS { //nolint:gosec // Validated stopped member bounds.
		return out, errSQLiteSource
	} //nolint:gosec // Validated stopped member bounds.
	out.Location = sqliteprep.Location{Device: member.Device, Inode: member.Inode, MountID: member.MountID, UID: member.UID, GID: member.GID, Mode: member.Mode}
	out.Key, err = sqliteChangeCaptureFileIdentity(file)
	return out, err
}

func (s *sqliteSource) checkIdentityNames(snapshot sqliteprep.SourceIdentitySnapshot) error {
	parent := s.root
	for i, file := range s.identityFiles {
		named, err := statxFD(int(parent.Fd()), s.components[i])
		expected := snapshot.Roles[i+1].Location
		if err != nil || named.Mode&unix.S_IFMT != unix.S_IFDIR || named.Ino != expected.Inode || named.Mnt_id != expected.MountID || unix.Mkdev(named.Dev_major, named.Dev_minor) != expected.Device || named.Uid != expected.UID || named.Gid != expected.GID || uint32(named.Mode&07777) != expected.Mode {
			return errSQLiteSource
		}
		parent = file
	}
	if snapshot.Roles[sqliteprep.SourceDirectory].Location != s.location {
		return errSQLiteSource
	}
	return s.sameDirectory()
}
