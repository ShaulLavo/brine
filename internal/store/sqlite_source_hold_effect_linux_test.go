//go:build linux

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

func TestSQLiteSourceHoldWithSourceExcludesRelease(t *testing.T) {
	for _, release := range []string{"source", "guard", "aggregate"} {
		t.Run(release, func(t *testing.T) { testSQLiteSourceEffectRelease(t, release) })
	}
}
func testSQLiteSourceEffectRelease(t *testing.T, release string) {
	t.Helper()
	fx := newPrepFixture(t)
	guard, aggregate := sourceEffectGuard(t, fx, release == "aggregate")
	t.Cleanup(func() { _ = guard.Release() })
	hold, err := guard.HoldSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hold.Release() })
	file, err := os.CreateTemp(t.TempDir(), "pinned-source-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	entered, finish, effectDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var finished atomic.Bool
	if aggregate != nil {
		source := &effectStoppedSource{hold: hold, file: file, bundle: fx.bundle, finished: &finished}
		if err = aggregate.AttachSource(t.Context(), guard.database, source); err != nil {
			t.Fatal(err)
		}
	}
	go runSQLiteSourceEffect(hold, file, entered, finish, effectDone, &finished)
	<-entered
	lifetime := filepath.Join(fx.s.dir, "replica-locks", string(fx.reserved.Replica.BindingID)+".lock")
	foreign, err := replication.AcquireLifetimeLock(t.Context(), lifetime)
	if err == nil {
		_ = foreign.Release()
		t.Fatal("lifetime escaped before effect")
	}
	attempted, releaseDone := make(chan struct{}), make(chan error, 1)
	go releaseSQLiteEffectSource(hold, guard, aggregate, file, release, attempted, releaseDone, &finished)
	<-attempted
	timer := time.NewTimer(30 * time.Millisecond)
	defer timer.Stop()
	select {
	case err := <-releaseDone:
		t.Fatal("release completed inside effect", err)
	case <-timer.C:
	}
	if _, err = file.Stat(); err != nil {
		t.Fatal("pinned source closed inside effect", err)
	}
	close(finish)
	if err = <-effectDone; err != nil {
		t.Fatal("effect", err)
	}
	if err = <-releaseDone; err != nil {
		t.Fatal("release", err)
	}
	called := false
	if err = hold.WithSource(t.Context(), func() error { called = true; return nil }); err == nil || called {
		t.Fatal("effect after release", err, called)
	}
	if release == "source" {
		fresh, err := replication.AcquireLifetimeLock(t.Context(), lifetime)
		if err != nil {
			t.Fatal("lifetime not released", err)
		}
		_ = fresh.Release()
	}
}
func sourceEffectGuard(t *testing.T, fx *prepFixture, aggregate bool) (*SQLiteMutationGuard, *SQLiteRemovalGuard) {
	t.Helper()
	if !aggregate {
		g, err := fx.s.AcquireSQLiteMutationGuard(t.Context(), fx.reserved.Database.DatabaseID)
		if err != nil {
			t.Fatal(err)
		}
		return g, nil
	}
	g, err := fx.s.AcquireSQLiteRemovalGuard(t.Context(), []data.DatabaseID{fx.reserved.Database.DatabaseID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	child, err := g.Child(fx.reserved.Database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	return child, g
}
func runSQLiteSourceEffect(h *SQLiteSourceHold, file *os.File, entered chan struct{}, finish <-chan struct{}, done chan<- error, finished *atomic.Bool) {
	done <- h.WithSource(context.Background(), func() error {
		close(entered)
		<-finish
		_, err := file.Stat()
		finished.Store(true)
		return err
	})
}
func releaseSQLiteEffectSource(h *SQLiteSourceHold, g *SQLiteMutationGuard, aggregate *SQLiteRemovalGuard, file *os.File, kind string, attempted chan struct{}, done chan<- error, finished *atomic.Bool) {
	close(attempted)
	if kind == "guard" {
		done <- g.Release()
		return
	}
	if kind == "aggregate" {
		done <- aggregate.Close()
		return
	}
	done <- h.ReleaseSource(func() error {
		if !finished.Load() {
			return errors.New("cleanup ran before filesystem effect finished")
		}
		return file.Close()
	})
}
func TestSQLiteSourceHoldWithSourceRefusesInvalidChildrenAndCancellation(t *testing.T) {
	fx := newPrepFixture(t)
	guard, err := fx.s.AcquireSQLiteMutationGuard(t.Context(), fx.reserved.Database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Release() }()
	hold, err := guard.HoldSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Release() }()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err = hold.WithSource(canceled, func() error { t.Error("canceled effect ran"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	invalid := []*SQLiteSourceHold{nil, {}, {guard: guard}, {guard: &SQLiteMutationGuard{store: fx.s, database: guard.database}}, {guard: guard, lifetime: hold.lifetime}}
	for _, child := range invalid {
		requireSQLiteSourceEffectRefusal(t, child)
	}
	sentinel := errors.New("filesystem refusal")
	if err = hold.WithSource(t.Context(), func() error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatal("lost filesystem error", err)
	}
	if err = hold.Release(); err != nil {
		t.Fatal(err)
	}
	requireSQLiteSourceEffectRefusal(t, hold)
}
func requireSQLiteSourceEffectRefusal(t *testing.T, hold *SQLiteSourceHold) {
	t.Helper()
	called := false
	if err := hold.WithSource(t.Context(), func() error { called = true; return nil }); err == nil || called {
		t.Fatal("invalid child invoked effect", err, called)
	}
}
func TestSQLiteSourceHoldWithSourceRechecksCancellationAfterExclusion(t *testing.T) {
	fx := newPrepFixture(t)
	guard, err := fx.s.AcquireSQLiteMutationGuard(t.Context(), fx.reserved.Database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Release() }()
	hold, err := guard.HoldSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Release() }()
	ctx, cancel := context.WithCancel(t.Context())
	guard.commitMu.Lock()
	attempted, done := make(chan struct{}), make(chan error, 1)
	var called atomic.Bool
	go func() {
		close(attempted)
		done <- hold.WithSource(ctx, func() error { called.Store(true); return nil })
	}()
	<-attempted
	cancel()
	guard.commitMu.Unlock()
	if err = <-done; !errors.Is(err, context.Canceled) || called.Load() {
		t.Fatal("cancellation lost while waiting", err, called.Load())
	}
}

type effectStoppedSource struct {
	hold     *SQLiteSourceHold
	file     *os.File
	bundle   sqliteprep.StoppedBundle
	finished *atomic.Bool
}

func (s *effectStoppedSource) SQLiteSourceHold() *SQLiteSourceHold { return s.hold }
func (s *effectStoppedSource) Recheck(context.Context) (sqliteprep.StoppedBundle, error) {
	return s.bundle, nil
}
func (s *effectStoppedSource) Schema(context.Context) (data.SQLiteSchemaObservation, error) {
	return data.SQLiteSchemaObservation{}, nil
}
func (s *effectStoppedSource) Close() error {
	return s.hold.ReleaseSource(func() error {
		if !s.finished.Load() {
			return errors.New("aggregate cleanup ran before effect finished")
		}
		return s.file.Close()
	})
}
