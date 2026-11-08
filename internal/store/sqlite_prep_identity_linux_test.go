//go:build linux

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

type sqliteIdentityBoundaryJournal struct {
	*SQLitePreparationJournal
	entered chan *SQLiteSourceHold
	proceed chan struct{}
}

func (j *sqliteIdentityBoundaryJournal) CompletePrepare(ctx context.Context, h sqliteprep.History, p sqliteprep.PreparedPoint, held sqliteprep.StoppedSource) (sqliteprep.Receipt, error) {
	source := &sqliteIdentityBoundarySource{StoppedSource: held, hold: sqliteHoldOf(held), entered: j.entered, proceed: j.proceed}
	return j.SQLitePreparationJournal.CompletePrepare(ctx, h, p, source)
}

type sqliteIdentityBoundarySource struct {
	sqliteprep.StoppedSource
	hold    *SQLiteSourceHold
	checks  int
	entered chan *SQLiteSourceHold
	proceed chan struct{}
}

func (s *sqliteIdentityBoundarySource) SQLiteSourceHold() *SQLiteSourceHold { return s.hold }
func (s *sqliteIdentityBoundarySource) Recheck(ctx context.Context) (sqliteprep.StoppedBundle, error) {
	s.checks++
	if s.checks == 2 {
		s.entered <- s.hold
		<-s.proceed
	}
	if err := ctx.Err(); err != nil {
		return sqliteprep.StoppedBundle{}, err
	}
	return s.StoppedSource.Recheck(ctx)
}

func TestSQLitePreparationIdentityCommitExcludesReleaseAndCancellation(t *testing.T) {
	for _, action := range []string{"source release", "guard release", "cancellation"} {
		t.Run(action, func(t *testing.T) { testSQLiteIdentityCommitBoundary(t, action) })
	}
}

func testSQLiteIdentityCommitBoundary(t *testing.T, action string) {
	fx := newPrepFixture(t)
	journal := &sqliteIdentityBoundaryJournal{SQLitePreparationJournal: fx.journal(), entered: make(chan *SQLiteSourceHold), proceed: make(chan struct{})}
	task, input := fx.preflight(sqliteprep.PrepareTask, prepID("1"), "")
	service := fx.service(newPrepHost(fx, true), journal)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() { _, err := service.Prepare(ctx, task, input); finished <- err }()
	hold := <-journal.entered
	if hold.guard.commitMu.TryLock() {
		hold.guard.commitMu.Unlock()
		close(journal.proceed)
		<-finished
		t.Fatal("final physical check did not retain commit exclusion")
	}
	released := make(chan error, 1)
	starting := make(chan struct{})
	go func() { close(starting); released <- sqliteIdentityBoundaryRelease(hold, action) }()
	<-starting
	if action == "cancellation" {
		cancel()
	}
	close(journal.proceed)
	err := <-finished
	if releaseErr := <-released; releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if action != "cancellation" {
		if err != nil || fx.state(task.OperationID) != ops.Succeeded {
			t.Fatal("release escaped final commit exclusion", err)
		}
		return
	}
	if !errors.Is(err, context.Canceled) || fx.count(`SELECT count(*) FROM data_sqlite_prepared_points`) != 0 || fx.count(`SELECT count(*) FROM operations WHERE id=? AND state='succeeded'`, task.OperationID) != 0 {
		t.Fatal("cancelled transaction left completion", err)
	}
}

func sqliteIdentityBoundaryRelease(hold *SQLiteSourceHold, action string) error {
	switch action {
	case "source release":
		return hold.ReleaseSource(func() error { return nil })
	case "guard release":
		return hold.guard.Release()
	default:
		return nil
	}
}

func TestSQLitePreparationIdentityReleasedGuardBeforeCompletion(t *testing.T) {
	fx := newPrepFixture(t)
	journal := &sqliteIdentityReleasedJournal{fx.journal()}
	task, _, err := fx.prepare(newPrepHost(fx, true), journal, prepID("1"), "")
	if err == nil || fx.state(task.OperationID) == ops.Succeeded || fx.count(`SELECT count(*) FROM data_sqlite_prepared_points`) != 0 {
		t.Fatal("released guard completed", err)
	}
}

type sqliteIdentityReleasedJournal struct{ *SQLitePreparationJournal }

func (j *sqliteIdentityReleasedJournal) CompletePrepare(ctx context.Context, h sqliteprep.History, p sqliteprep.PreparedPoint, held sqliteprep.StoppedSource) (sqliteprep.Receipt, error) {
	if err := sqliteHoldOf(held).guard.Release(); err != nil {
		return sqliteprep.Receipt{}, err
	}
	return j.SQLitePreparationJournal.CompletePrepare(ctx, h, p, held)
}

func TestSQLitePreparationIdentityRemovalLockOrder(t *testing.T) {
	removal := &SQLiteRemovalGuard{}
	guard := &SQLiteMutationGuard{removal: removal}
	hold := &SQLiteSourceHold{guard: guard}
	unlock := lockSQLitePreparationCommit(hold)
	if removal.commitMu.TryLock() {
		removal.commitMu.Unlock()
		unlock()
		t.Fatal("removal not excluded")
	}
	if guard.commitMu.TryLock() {
		guard.commitMu.Unlock()
		unlock()
		t.Fatal("guard not excluded")
	}
	unlock()
}

func TestSQLitePreparationIdentityAbsentAndCancelledRead(t *testing.T) {
	s := openTest(t)
	if _, err := s.ReadSQLitePreparationIdentity(t.Context(), prepID("1")); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing association must retain absence identity", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ReadSQLitePreparationIdentity(ctx, prepID("1")); !errors.Is(err, context.Canceled) {
		t.Fatal("reader lost cancellation identity", err)
	}
	deadline, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	if _, err := s.ReadSQLitePreparationIdentity(deadline, prepID("1")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("reader lost deadline identity", err)
	}
}
