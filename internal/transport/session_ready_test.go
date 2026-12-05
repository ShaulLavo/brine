package transport

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ShaulLavo/brine/internal/result"
)

// Readiness polling runs on a fake clock with an in-memory probe: no socket,
// pin file or process, so elapsed time is exact and a slow host cannot change
// the outcome.
func TestAwaitReadyOutcomes(t *testing.T) {
	refused := errors.New("Control socket connect: Connection refused")
	tests := []struct {
		name    string
		check   func(ctx context.Context, n int) error
		want    error
		checks  int
		elapsed time.Duration
	}{
		{
			// Spawning ssh -O check on a loaded host can take longer than any
			// fixed per-check limit; the answer still counts.
			name:    "slow check succeeds",
			check:   func(ctx context.Context, _ int) error { return sleepContext(ctx, 3*time.Second) },
			checks:  1,
			elapsed: 3 * time.Second,
		},
		{
			name:    "refused check polls again",
			check:   refuseFirst(refused),
			checks:  2,
			elapsed: masterPollInterval,
		},
		{
			name:    "readiness budget cancels a hung check",
			check:   func(ctx context.Context, _ int) error { <-ctx.Done(); return ctx.Err() },
			want:    context.DeadlineExceeded,
			checks:  1,
			elapsed: masterReadyTimeout,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkAwaitReady(t, tt.check, tt.want, tt.checks, tt.elapsed) })
		})
	}
}

func checkAwaitReady(t *testing.T, check func(context.Context, int) error, want error, wantChecks int, wantElapsed time.Duration) {
	t.Helper()
	checks, elapsed, err := runAwaitReady(check)
	if !errors.Is(err, want) || checks != wantChecks || elapsed != wantElapsed {
		t.Fatalf("err=%v checks=%d elapsed=%v, want err=%v checks=%d elapsed=%v", err, checks, elapsed, want, wantChecks, wantElapsed)
	}
}

// A control socket that fails validation stays the reported cause even when
// the master exits before startup reports the failure.
func TestReadinessFailureKeepsRefusedSocketCause(t *testing.T) {
	invalid := errors.New("control socket must have owner-only permissions")
	err := awaitReady(context.Background(), masterProbe{
		exited: make(chan struct{}),
		socket: func() error { return invalid },
		check:  func(context.Context) error { t.Fatal("checked a refused socket"); return nil },
	})
	exited := make(chan struct{})
	close(exited)
	master := &masterHandle{proc: exitedProcess{done: exited, err: fakeExitError(255)}}
	failure := (&Session{}).readinessFailure(master, "ping", err)
	var domain *result.Error
	if !errors.As(failure, &domain) || !errors.Is(failure, invalid) {
		t.Fatalf("readiness failure %v does not keep the socket cause", failure)
	}
	if details, ok := domain.Details().(*result.TransportDiagnostics); !ok || details.Reason != "runner_failure" {
		t.Fatalf("details %+v, want reason runner_failure", domain.Details())
	}
}

// exitedProcess is a master that has already exited, without any real process.
type exitedProcess struct {
	done chan struct{}
	err  error
}

func (p exitedProcess) Done() <-chan struct{} { return p.done }
func (p exitedProcess) Wait() error           { return p.err }
func (p exitedProcess) Stderr() []byte        { return nil }
func (p exitedProcess) Kill() error           { return nil }

// runAwaitReady polls a master whose socket already exists, under the
// production readiness budget, and reports how many checks ran and how long
// polling took.
func runAwaitReady(check func(ctx context.Context, n int) error) (int, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), masterReadyTimeout)
	defer cancel()
	checks := 0
	start := time.Now()
	err := awaitReady(ctx, masterProbe{
		exited: make(chan struct{}),
		socket: func() error { return nil },
		check: func(ctx context.Context) error {
			checks++
			return check(ctx, checks)
		},
	})
	return checks, time.Since(start), err
}

func refuseFirst(refused error) func(context.Context, int) error {
	return func(_ context.Context, n int) error {
		if n == 1 {
			return refused
		}
		return nil
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
