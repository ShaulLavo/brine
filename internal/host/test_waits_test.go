package host

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
)

// hangCap ends a test that is stuck. It is no speed limit: these tests sync real
// databases and start child processes, which can take many seconds on a loaded
// machine. A test must reach its outcome first and never rely on this expiring.
const hangCap = 2 * time.Minute

// requireHostLockHeld fails when nobody holds the host lock. It asks once, so
// the answer doesn't depend on how long a contended lock takes to give up.
func requireHostLockHeld(ctx context.Context, t *testing.T, s *store.Store, failure string) {
	t.Helper()
	lock, err := s.TryAcquireHostLock(ctx)
	if err == nil {
		_ = lock.Release()
		t.Fatal(failure)
	}
	if !errors.Is(err, ops.ErrLockUnavailable) {
		t.Fatal(failure, err)
	}
}

// runVirtual runs a subtest on a virtual clock. Time moves only while every
// goroutine waits, so a slow machine cannot expire a budget early.
func runVirtual(t *testing.T, name string, test func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}
