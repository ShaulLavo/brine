package transport

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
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
		fourth := admitInBackground(t.Context(), sess)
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

// A call waiting behind another call's master startup leaves at its own
// deadline, which is shorter than Call's own limit for the operation, without
// starting a master. The pin file is published before the bubble, so Call only
// reads it.
func TestCanceledCallLeavesStalledMasterStartup(t *testing.T) {
	dir := shortTestDir(t)
	pins := filepath.Join(dir, "pins")
	if _, err := (Client{KnownHostsDir: pins}).PinnedHostFile(validTarget()); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		starter := &countingStarter{}
		sess := NewSession(SessionConfig{KnownHostsDir: pins, SocketDir: dir, Starter: starter, LookPath: func(string) (string, error) { return "/fixture/ssh", nil }})
		entry, err := sess.entryFor(validTarget())
		if err != nil {
			t.Fatal(err)
		}
		entry.starting <- struct{}{} // another call holds the startup slot
		start := time.Now()
		waiter := callInBackground(t, sess, callerDeadline)
		synctest.Wait()
		if len(waiter) != 0 {
			t.Fatalf("call did not wait for the startup slot: %v", <-waiter)
		}
		// Receiving blocks the whole bubble, so the fake clock moves to the
		// first deadline while the call is still queued for the slot.
		err = <-waiter
		if result.Classify(err).Code() != result.TransportFailure || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired waiter returned %v", err)
		}
		if elapsed := time.Since(start); elapsed != callerDeadline {
			t.Fatalf("call left after %v, want its caller's %v deadline", elapsed, callerDeadline)
		}
		if starts := starter.starts.Load(); starts != 0 {
			t.Fatalf("expired call started %d masters", starts)
		}
		<-entry.starting
		if err := sess.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// callerDeadline is shorter than dispatch.CallTimeout("ping"), so leaving at it
// shows Call honours the caller's context rather than only its own limit.
const callerDeadline = 5 * time.Second

func callInBackground(t *testing.T, sess *Session, deadline time.Duration) chan error {
	ctx, cancel := context.WithTimeout(t.Context(), deadline)
	t.Cleanup(cancel)
	req := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "stall", Args: json.RawMessage(`{}`)}
	waiter := make(chan error, 1)
	go func() {
		_, err := sess.Call(ctx, validTarget(), req)
		waiter <- err
	}()
	return waiter
}

func admitInBackground(ctx context.Context, sess *Session) chan error {
	admitted := make(chan error, 1)
	go func() {
		_, release, err := sess.admitChannel(ctx, validTarget())
		if err == nil {
			release()
		}
		admitted <- err
	}()
	return admitted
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
