//go:build linux

package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/target"
	"golang.org/x/sys/unix"
)

type sqliteChangeUnits struct {
	session       localexec.Session
	home, app     string
	writer        target.Unit
	before, after replication.Artifacts
	publisher     replication.ArtifactPublisher
	paths         []string
}

func (u sqliteChangeUnits) observe(ctx context.Context, source *sqliteSource) (sqliteprep.Observation, error) {
	o := sqliteprep.Observation{Replica: sqliteprep.Stopped}
	writer, err := showUnit(ctx, u.session, u.app+".service")
	if err != nil {
		return o, err
	}
	replica, err := showUnit(ctx, u.session, filepath.Base(u.before.ServicePath))
	if err != nil {
		return o, err
	}
	o.JobsAbsent = writer.Job == "" && replica.Job == "" && writer.ControlPID == 0 && replica.ControlPID == 0
	o.WritersStopped = writer.stopped(false) && containersOutside(ctx, u.session, u.paths)
	if !replica.stopped(false) {
		o.Replica = "unknown"
	}
	if _, err = os.Lstat(filepath.Join(u.home, ".config/systemd/user", u.app+".service")); !errors.Is(err, os.ErrNotExist) {
		return o, errSQLiteSwap
	}
	o.Owned = writer.Load == "loaded" && replica.Load == "loaded" && u.writer.Name == u.app+".container" && quadlet.VerifyCurrent(ctx, u.home, u.writer.Name, u.writer.Hash) == nil && verifyManagedFrontendLoaded(ctx, u.session, u.home, u.app) == nil
	o.Schema, err = source.Schema(ctx)
	return o, err
}

func (u sqliteChangeUnits) hash(ctx context.Context) (string, error) {
	if ctx.Err() != nil || u.before.ServicePath == "" || u.before.ServicePath != u.after.ServicePath {
		return "", errSQLiteSwap
	}
	dir, err := openPathNoFollow(filepath.Dir(u.before.ServicePath))
	if err != nil {
		return "", err
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(u.before.ServicePath), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), "sqlite-change-unit")
	defer func() { _ = file.Close() }()
	s, err := statxFD(fd, "")
	if err != nil || s.Mode&unix.S_IFMT != unix.S_IFREG || s.Mode&07777 != 0600 || int64(s.Uid) != int64(os.Geteuid()) || s.Nlink != 1 || s.Size > replication.MaxConfigBytes {
		return "", errSQLiteSwap
	} //nolint:gosec // Runner UID is nonnegative.
	raw, err := io.ReadAll(io.LimitReader(file, replication.MaxConfigBytes+1))
	if err != nil || !bytes.Equal(raw, u.before.Service) && !bytes.Equal(raw, u.after.Service) {
		return "", errSQLiteSwap
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s *sqliteChangeSource) installUnits(ctx context.Context) error {
	return s.effect(ctx, func() error {
		s.synced = ""
		l, o, err := s.layout(ctx)
		if err != nil || sqliteswap.Classify(l, o) != sqliteswap.TargetLive {
			return errSQLiteSwap
		}
		if err = s.units.publisher.ReplaceStopped(ctx, s.units.session, s.units.before, s.units.after); err != nil {
			return err
		}
		hash, err := s.units.hash(ctx)
		sum := sha256.Sum256(s.units.after.Service)
		if err != nil || hash != hex.EncodeToString(sum[:]) {
			return errSQLiteSwap
		}
		if err = s.tree.syncLinks(ctx, s.tree.live()); err != nil {
			return err
		}
		s.synced = sqliteswap.TargetLive
		return nil
	})
}
