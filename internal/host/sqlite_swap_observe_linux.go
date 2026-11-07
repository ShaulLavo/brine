//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"

	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"golang.org/x/sys/unix"
)

const sqliteSwapMaxMembers = sqliteswap.MaxOtherMembers + 5

func sqliteSwapNames(dir *os.File, limit int) ([]string, error) {
	fd, err := unix.Openat(int(dir.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "sqlite-change-census")
	entries, readErr := f.ReadDir(limit + 1)
	closeErr := f.Close()
	if len(entries) > limit || readErr != nil && !errors.Is(readErr, io.EOF) || closeErr != nil {
		return nil, errSQLiteSwap
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	slices.Sort(names)
	return names, nil
}

func sqliteSwapMember(dir *os.File, name string) (sqliteswap.MemberSeal, unix.Statx_t, error) {
	s, err := statxFD(int(dir.Fd()), name)
	if errors.Is(err, unix.ENOENT) {
		return sqliteswap.MemberSeal{Kind: sqliteswap.Absent}, s, nil
	}
	if err != nil {
		return sqliteswap.MemberSeal{}, s, err
	}
	kind := sqliteswap.Regular
	if s.Mode&unix.S_IFMT == unix.S_IFDIR {
		kind = sqliteswap.Directory
	}
	if s.Mode&unix.S_IFMT != unix.S_IFDIR && s.Mode&unix.S_IFMT != unix.S_IFREG {
		return sqliteswap.MemberSeal{}, s, errSQLiteSwap
	}
	m := sqliteswap.MemberSeal{Kind: kind, Device: unix.Mkdev(s.Dev_major, s.Dev_minor), Inode: s.Ino, UID: s.Uid, GID: s.Gid, Mode: uint32(s.Mode & 07777), Links: uint64(s.Nlink), Size: int64(s.Size), MtimeNS: s.Mtime.Sec*1e9 + int64(s.Mtime.Nsec)} //nolint:gosec // Kernel regular file sizes fit int64.
	return m, s, nil
}

func sqliteSwapBundle(ctx context.Context, s *sqliteSource, maxBytes int64) (sqliteprep.StoppedBundle, sqliteswap.BundleSeal, error) {
	location, err := s.observeLocation()
	if err != nil || location != s.location {
		return sqliteprep.StoppedBundle{}, sqliteswap.BundleSeal{}, errSQLiteSwap
	}
	names, err := sqliteSwapNames(s.dir, sqliteSwapMaxMembers)
	if err != nil {
		return sqliteprep.StoppedBundle{}, sqliteswap.BundleSeal{}, err
	}
	var members [4]sqliteprep.Member
	var sealed [4]sqliteswap.MemberSeal
	total := int64(0)
	for i, suffix := range sqliteSourceSuffixes {
		m, _, err := sqliteSwapMember(s.dir, s.filename+suffix)
		if err != nil || suffix != "-shm" && m.Size > maxBytes || suffix == "-wal" && m.Size > maxBytes-total {
			return sqliteprep.StoppedBundle{}, sqliteswap.BundleSeal{}, errSQLiteSwap
		}
		if suffix == "" || suffix == "-wal" {
			total += m.Size
		}
		if members[i], err = s.member(ctx, s.filename+suffix, suffix != "-shm"); err != nil {
			return sqliteprep.StoppedBundle{}, sqliteswap.BundleSeal{}, err
		}
		sealed[i] = m
	}
	metadata, metadataStat, err := sqliteSwapMember(s.dir, "."+s.filename+"-litestream")
	if err != nil || metadata.Kind != sqliteswap.Absent && metadataStat.Mnt_id != location.MountID {
		return sqliteprep.StoppedBundle{}, sqliteswap.BundleSeal{}, errors.Join(errSQLiteSwap, err)
	}
	others := []string{}
	known := map[string]bool{s.filename: true, s.filename + "-wal": true, s.filename + "-shm": true, s.filename + "-journal": true, "." + s.filename + "-litestream": true}
	for _, name := range names {
		if !known[name] {
			others = append(others, name)
		}
	}
	raw, err := json.Marshal(others)
	if err != nil {
		return sqliteprep.StoppedBundle{}, sqliteswap.BundleSeal{}, err
	}
	digest := sha256.Sum256(raw)
	bundle := sqliteprep.StoppedBundle{Location: location, DB: members[0], WAL: members[1], SHM: members[2], Journal: members[3]}
	seal := sqliteswap.BundleSeal{Directory: location, DB: sealed[0], WAL: sealed[1], SHM: sealed[2], Journal: sealed[3], Metadata: metadata, OtherCount: uint32(len(others)), OtherNamesSHA256: hex.EncodeToString(digest[:])} //nolint:gosec // Bounded census.
	return bundle, seal, errors.Join(bundle.Validate(), seal.Validate())
}

func sqliteSwapCandidate(ctx context.Context, dir, file *os.File, filename string, maxBytes int64, digest string) (sqliteswap.CandidateSeal, error) {
	names, err := sqliteSwapNames(dir, 1)
	if err != nil || len(names) != 1 || names[0] != filename {
		return sqliteswap.CandidateSeal{}, errSQLiteSwap
	}
	l, err := sqliteSwapLocation(dir)
	if err != nil {
		return sqliteswap.CandidateSeal{}, err
	}
	m, stat, err := sqliteSwapMember(dir, filename)
	if err != nil || m.Kind != sqliteswap.Regular || m.Size <= 0 || m.Size > maxBytes || stat.Mnt_id != l.MountID || !sameInode(file, stat) {
		return sqliteswap.CandidateSeal{}, errSQLiteSwap
	}
	if digest == "" {
		digest, err = digestFile(ctx, file, m.Size)
	}
	if err != nil {
		return sqliteswap.CandidateSeal{}, err
	}
	c := sqliteswap.CandidateSeal{Directory: l, DB: m, CtimeNS: stat.Ctime.Sec*1e9 + int64(stat.Ctime.Nsec), SHA256: digest}
	return c, c.Validate()
}

func sqliteSwapOpenLeaf(parent *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func sqliteSwapLeaf(parent *os.File, name string, expected sqliteprep.Location) (bool, error) {
	s, err := statxFD(int(parent.Fd()), name)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil || s.Mode&unix.S_IFMT != unix.S_IFDIR || s.Ino != expected.Inode || unix.Mkdev(s.Dev_major, s.Dev_minor) != expected.Device || s.Mnt_id != expected.MountID || uint32(s.Mode&07777) != expected.Mode || s.Uid != expected.UID || s.Gid != expected.GID {
		return false, errSQLiteSwap
	}
	return true, nil
}
