//go:build linux

package host

import (
	"context"
	"errors"
	"os"

	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"golang.org/x/sys/unix"
)

type sqliteSwapMove struct {
	intent              sqliteswap.Stage
	before, after       sqliteswap.LayoutState
	source, destination string
}

func (s *sqliteChangeSource) movement(intent sqliteswap.Stage) (sqliteSwapMove, error) {
	t := s.tree
	switch intent {
	case sqliteswap.PreserveIntent:
		return sqliteSwapMove{intent, sqliteswap.OriginalLive, sqliteswap.OriginalPreserved, t.live(), t.branch(sqliteswap.PreservingBranch)}, nil
	case sqliteswap.PromoteIntent:
		return sqliteSwapMove{intent, sqliteswap.OriginalPreserved, sqliteswap.TargetLive, t.branch(sqliteswap.StagingBranch), t.live()}, nil
	case sqliteswap.RevertIntent:
		return sqliteSwapMove{intent, sqliteswap.OriginalPreserved, sqliteswap.OriginalLive, t.branch(sqliteswap.PreservingBranch), t.live()}, nil
	default:
		return sqliteSwapMove{}, errSQLiteSwap
	}
}

// move observes before effect and after durability. An observed rename is only
// adopted by sync; it is never retried, including after an adoption sync fails.
func (s *sqliteChangeSource) move(ctx context.Context, intent sqliteswap.Stage) error {
	return s.effect(ctx, func() error { return s.moveLocked(ctx, intent) })
}
func (s *sqliteChangeSource) moveLocked(ctx context.Context, intent sqliteswap.Stage) error {
	m, err := s.movement(intent)
	if err != nil {
		return err
	}
	s.synced = ""
	before, err := s.recheck(ctx, s.check)
	if err != nil || !before.Host.Owned || !before.Host.JobsAbsent || !before.Host.WritersStopped || before.Host.Replica != "stopped" {
		return errors.Join(errSQLiteSwap, err)
	}
	if intent == sqliteswap.PreserveIntent && (before.Budget == nil || before.Budget.FreeBytes < s.limits.FreeFloorBytes) {
		return errSQLiteStagingLimit
	}
	state := sqliteswap.Classify(before.Layout, before.Locations)
	if state != m.before && state != m.after {
		return errSQLiteSwap
	}
	from, err := s.tree.pin(m.source)
	if err != nil {
		return err
	}
	to, err := s.tree.pin(m.destination)
	if err != nil {
		return err
	}
	if state == m.before {
		if err = s.renameMove(ctx, m, from, to); err != nil {
			return err
		}
	}
	if err = s.tree.syncLinks(ctx, m.source, m.destination); err != nil {
		return err
	}
	after, err := s.recheck(ctx, s.check)
	if err != nil || sqliteswap.Classify(after.Layout, after.Locations) != m.after {
		return errors.Join(errSQLiteSwap, err)
	}
	s.synced = m.after
	return nil
}
func (s *sqliteChangeSource) renameMove(ctx context.Context, m sqliteSwapMove, from, to *os.File) error {
	if ctx.Err() != nil || s.tree.checkPin(m.source, from) != nil || s.tree.checkPin(m.destination, to) != nil {
		return errSQLiteSwap
	}
	// Recheck is independent of the effect return. A reported failure can have
	// happened after rename; the next invocation will adopt that observed layout.
	err := s.tree.rename(int(from.Fd()), string(s.tree.database), int(to.Fd()), string(s.tree.database), unix.RENAME_NOREPLACE)
	if err != nil {
		return errors.Join(errSQLiteSwap, err)
	}
	l, o, err := s.layout(ctx)
	if err != nil || sqliteswap.Classify(l, o) != m.after {
		return errSQLiteSwap
	}
	return nil
}

func (s *sqliteChangeSource) syncOriginal(ctx context.Context) error {
	return s.effect(ctx, func() error { return s.syncOriginalLocked(ctx) })
}
func (s *sqliteChangeSource) syncOriginalLocked(ctx context.Context) error {
	s.synced = ""
	before, err := s.recheck(ctx, s.check)
	if err != nil || sqliteswap.Classify(before.Layout, before.Locations) != sqliteswap.OriginalLive || !before.ConstructionAbsent {
		return errSQLiteSwap
	}
	for _, file := range s.source.members {
		if err = s.tree.sync(file); err != nil {
			return err
		}
	}
	if err = s.tree.sync(s.source.dir); err != nil {
		return err
	}
	parent, err := s.tree.pin(s.tree.live())
	if err != nil {
		return err
	}
	if err = s.tree.sync(parent); err != nil {
		return err
	}
	after, err := s.recheck(ctx, s.check)
	if err != nil || !after.Stopped.Matches(before.Stopped) || after.Source != before.Source {
		return errSQLiteSwap
	}
	s.synced = sqliteswap.OriginalLive
	return nil
}
