package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
)

// FailOperation is the fake's single conditional write: the event lands only
// with the state change it reports.
func (s *fakeStore) FailOperation(ctx context.Context, _ string, from, to ops.State, failure ops.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.beforeTransition != nil {
		s.beforeTransition()
	}
	if s.operation.State != from || !ops.CanTransitionFor(s.operation.Kind, from, to) {
		return &ops.StateConflictError{Current: s.operation.State}
	}
	if err := ops.ValidateEvent(failure); err != nil {
		return err
	}
	failure.Sequence = uint64(len(s.events) + 1)
	s.events = append(s.events, failure)
	s.operation.State = to
	return nil
}

type failStartCase struct {
	name  string
	kind  ops.Kind
	state ops.State
	want  ops.State
	event bool
}

func TestFailStartFailsAnUnstartedOperationWithItsStage(t *testing.T) {
	for _, tc := range []failStartCase{
		{"queued deploy", ops.Deploy, ops.Queued, ops.Failed, true},
		{"launch-unknown deploy", ops.Deploy, ops.LaunchUnknown, ops.Failed, true},
		{"queued resolution", ops.Resolve, ops.Queued, ops.Failed, true},
		{"queued reconcile", ops.Reconcile, ops.Queued, ops.Failed, true},
		{"started deploy", ops.Deploy, ops.Preflight, ops.Preflight, false},
		{"finished deploy", ops.Deploy, ops.Succeeded, ops.Succeeded, false},
		{"queued task", ops.RestoreTest, ops.Queued, ops.Queued, false},
	} {
		t.Run(tc.name, func(t *testing.T) { checkFailStart(t, tc) })
	}
}

func checkFailStart(t *testing.T, tc failStartCase) {
	s := &fakeStore{operation: ops.Operation{Kind: tc.kind, ID: "op1", State: tc.state}}
	cause := result.New(result.DependencyMissing, errors.New("podman info failed"))
	err := FailStart(context.Background(), s, "op1", ops.StartRunnerStorage, cause)
	if !errors.Is(err, cause) || result.ExitCode(err) != 3 {
		t.Fatalf("start refusal lost its cause: %v", err)
	}
	if s.operation.State != tc.want {
		t.Fatalf("state %s, want %s", s.operation.State, tc.want)
	}
	if !tc.event && len(s.events) != 0 {
		t.Fatalf("journaled a running or task operation: %+v", s.events)
	}
	if tc.event {
		assertStartFailure(t, s.events, ops.StartRunnerStorage)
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
	err := FailStart(context.Background(), s, "op1", ops.StartControlStore, errors.New("refused"))
	if err == nil || s.operation.State != ops.Failed {
		t.Fatalf("state %s, error %v", s.operation.State, err)
	}
	assertStartFailure(t, s.events, ops.StartControlStore)
}

// Another writer that settles the record first wins; the worker writes nothing.
func TestFailStartLosesToAnotherSettlement(t *testing.T) {
	s := &fakeStore{operation: ops.Operation{Kind: ops.Deploy, ID: "op1", State: ops.LaunchUnknown}}
	s.beforeTransition = func() {
		s.beforeTransition = nil
		s.operation.State = ops.RecoveryRequired
	}
	cause := errors.New("refused")
	if err := FailStart(context.Background(), s, "op1", ops.StartPolicy, cause); !errors.Is(err, cause) || err.Error() != cause.Error() {
		t.Fatalf("lost race reported %v", err)
	}
	if s.operation.State != ops.RecoveryRequired || len(s.events) != 0 {
		t.Fatalf("state %s events %+v", s.operation.State, s.events)
	}
}

// The journal write runs outside the worker's canceled context.
func TestFailStartJournalsAfterCancellation(t *testing.T) {
	s := &fakeStore{operation: ops.Operation{Kind: ops.Deploy, ID: "op1", State: ops.Queued}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = FailStart(ctx, s, "op1", ops.StartPolicy, context.Canceled)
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
