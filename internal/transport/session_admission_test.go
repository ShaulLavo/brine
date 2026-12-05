package transport

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

// Admission is tested in memory: no socket, pin file or process. synctest.Wait
// returns only once every goroutine in the bubble is durably blocked, so "still
// waiting" is an observed fact, not a guess from elapsed time.

func TestChannelAdmissionBlocksAtMaxConcurrentChannels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sess := NewSession(SessionConfig{MaxConcurrentChannels: 3})
		releases := admitChannels(t, sess, 3)
		fourth := make(chan error, 1)
		go func() {
			_, release, err := sess.admitChannel(t.Context(), validTarget())
			if err == nil {
				defer release()
			}
			fourth <- err
		}()
		synctest.Wait()
		if admitted(fourth) {
			t.Fatal("a fourth channel was admitted while MaxConcurrentChannels=3 were held")
		}
		releases[0]()
		synctest.Wait()
		if !admitted(fourth) {
			t.Fatal("releasing a channel slot did not admit the waiting call")
		}
	})
}

func TestChannelAdmissionWaitEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sess := NewSession(SessionConfig{MaxConcurrentChannels: 1})
		admitChannels(t, sess, 1)
		ctx, cancel := context.WithCancel(t.Context())
		waiter := make(chan error, 1)
		go func() {
			_, _, err := sess.admitChannel(ctx, validTarget())
			waiter <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-waiter; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter returned %v, want context.Canceled", err)
		}
	})
}

// A call waiting behind another call's stalled master startup leaves when its
// own deadline passes, without starting a master of its own.
func TestCanceledCallLeavesStalledMasterStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		starter := &countingStarter{}
		sess := NewSession(SessionConfig{Starter: starter})
		entry, err := sess.entryFor(validTarget())
		if err != nil {
			t.Fatal(err)
		}
		entry.starting <- struct{}{} // another call holds the startup slot
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		waiter := make(chan error, 1)
		go func() {
			_, err := sess.ensureMaster(ctx, entry, validTarget(), "", "/fixture/ssh", "ping")
			waiter <- err
		}()
		synctest.Wait()
		if len(waiter) != 0 {
			t.Fatalf("call did not wait for the startup slot: %v", <-waiter)
		}
		// Receiving blocks the whole bubble, so the fake clock reaches the
		// waiter's deadline while it is still queued for the slot.
		err = <-waiter
		if result.Classify(err).Code() != result.TransportFailure || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired waiter returned %v", err)
		}
		if starts := starter.starts.Load(); starts != 0 {
			t.Fatalf("canceled call started %d masters", starts)
		}
	})
}

func admitChannels(t *testing.T, sess *Session, n int) []func() {
	t.Helper()
	releases := make([]func(), 0, n)
	for range n {
		_, release, err := sess.admitChannel(t.Context(), validTarget())
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	return releases
}

// admitted reports whether the waiter has returned, failing on an error.
func admitted(waiter chan error) bool {
	select {
	case err := <-waiter:
		if err != nil {
			panic(err)
		}
		return true
	default:
		return false
	}
}

type countingStarter struct{ starts atomic.Int32 }

func (s *countingStarter) StartProcess(context.Context, localexec.Command) (localexec.Process, error) {
	s.starts.Add(1)
	return nil, errors.New("no master in this test")
}
