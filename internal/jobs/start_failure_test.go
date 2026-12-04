package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
)

func TestFailStartFailsAnUnstartedOperationWithItsStage(t *testing.T) {
	cases := []struct {
		name  string
		kind  ops.Kind
		state ops.State
		want  ops.State
		event bool
	}{
		{"queued deploy", ops.Deploy, ops.Queued, ops.Failed, true},
		{"launch-unknown deploy", ops.Deploy, ops.LaunchUnknown, ops.Failed, true},
		{"queued resolution", ops.Resolve, ops.Queued, ops.Failed, true},
		{"queued reconcile", ops.Reconcile, ops.Queued, ops.Failed, true},
		{"started deploy", ops.Deploy, ops.Preflight, ops.Preflight, false},
		{"finished deploy", ops.Deploy, ops.Succeeded, ops.Succeeded, false},
		{"queued task", ops.RestoreTest, ops.Queued, ops.Queued, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &fakeStore{operation: ops.Operation{Kind: tc.kind, ID: "op1", State: tc.state}}
			cause := result.New(result.DependencyMissing, errors.New("podman info failed"))
			err := Runner{Store: s}.FailStart(context.Background(), "op1", ops.StartRunnerStorage, cause)
			if !errors.Is(err, cause) || result.ExitCode(err) != 3 {
				t.Fatalf("start refusal lost its cause: %v", err)
			}
			if s.operation.State != tc.want {
				t.Fatalf("state %s, want %s", s.operation.State, tc.want)
			}
			if !tc.event {
				if len(s.events) != 0 {
					t.Fatalf("journaled a running or task operation: %+v", s.events)
				}
				return
			}
			assertStartFailure(t, s.events, ops.StartRunnerStorage)
		})
	}
}

// The launcher can record launch_unknown while the worker is refusing; the
// worker still settles the record instead of leaving it for reconcile.
func TestFailStartFollowsAConcurrentLaunchUnknown(t *testing.T) {
	s := &fakeStore{operation: ops.Operation{Kind: ops.Deploy, ID: "op1", State: ops.Queued}}
	s.beforeTransition = func() {
		s.beforeTransition = nil
		s.operation.State = ops.LaunchUnknown
	}
	err := Runner{Store: s}.FailStart(context.Background(), "op1", ops.StartControlStore, errors.New("refused"))
	if err == nil || s.operation.State != ops.Failed {
		t.Fatalf("state %s, error %v", s.operation.State, err)
	}
	assertStartFailure(t, s.events, ops.StartControlStore)
}

// The journal write runs outside the worker's canceled context.
func TestFailStartJournalsAfterCancellation(t *testing.T) {
	s := &lockErrorStore{fakeStore: &fakeStore{operation: ops.Operation{Kind: ops.Deploy, ID: "op1", State: ops.Queued}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = Runner{Store: s}.FailStart(ctx, "op1", ops.StartPolicy, context.Canceled)
	if s.operation.State != ops.Failed {
		t.Fatalf("state %s", s.operation.State)
	}
	assertStartFailure(t, s.events, ops.StartPolicy)
}

func assertStartFailure(t *testing.T, events []ops.Event, stage string) {
	t.Helper()
	if len(events) != 1 || events[0].Kind != "failure" {
		t.Fatalf("events %+v", events)
	}
	var failure ops.FailurePayload
	if err := json.Unmarshal(events[0].Payload, &failure); err != nil || failure != (ops.FailurePayload{Code: ops.WorkerStartFailed, Stage: stage}) {
		t.Fatalf("failure %+v, error %v", failure, err)
	}
}
