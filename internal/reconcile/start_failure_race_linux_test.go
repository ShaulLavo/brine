//go:build linux

package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
)

// interleavedStore runs another writer after its caller has read the operation
// and immediately before the caller's conditional failure write.
type interleavedStore struct {
	*store.Store
	before func()
}

func (s *interleavedStore) FailOperation(ctx context.Context, id string, from, to ops.State, failure ops.Event) error {
	if before := s.before; before != nil {
		s.before = nil
		before()
	}
	return s.Store.FailOperation(ctx, id, from, to, failure)
}

// launchUnknownDeploy is a deploy whose launch was uncertain and whose unit is
// gone, which reconcile settles as recovery_required.
func launchUnknownDeploy(t *testing.T) (*store.Store, string) {
	t.Helper()
	s, op, _ := fixture(t)
	launch(t, s, op.ID, "unknown")
	if err := s.SetOperationState(t.Context(), op.ID, ops.LaunchUnknown); err != nil {
		t.Fatal(err)
	}
	return s, op.ID
}

func failures(t *testing.T, s *store.Store, id string) []ops.FailurePayload {
	t.Helper()
	events, err := s.EventsAfter(t.Context(), id, 0, 128)
	if err != nil {
		t.Fatal(err)
	}
	out := []ops.FailurePayload{}
	for _, event := range events {
		var failure ops.FailurePayload
		if event.Kind == "failure" && json.Unmarshal(event.Payload, &failure) == nil {
			out = append(out, failure)
		}
	}
	return out
}

func assertSettled(t *testing.T, s *store.Store, id string, state ops.State, want ops.FailurePayload) {
	t.Helper()
	current, err := s.GetOperation(t.Context(), id)
	if err != nil || current.State != state {
		t.Fatalf("state %s, error %v", current.State, err)
	}
	if got := failures(t, s, id); len(got) != 1 || got[0] != want {
		t.Fatalf("failures %+v, want only %+v", got, want)
	}
}

// The worker refuses after reconcile assessed the record and before reconcile
// writes. Reconcile reports the worker's outcome and adds no event.
func TestReconcileYieldsToAWorkerStartFailure(t *testing.T) {
	s, id := launchUnknownDeploy(t)
	refused := errors.New("podman info failed")
	racing := &interleavedStore{Store: s, before: func() {
		if err := jobs.FailStart(context.Background(), s, id, ops.StartRunnerStorage, refused); !errors.Is(err, refused) || err.Error() != refused.Error() {
			t.Errorf("worker refusal %v", err)
		}
	}}
	report, err := Reconciler{Store: racing, Systemd: absentRunner()}.Reconcile(t.Context())
	if err != nil {
		t.Fatalf("reconcile aborted on the worker's settlement: %v", err)
	}
	if len(report.Outcomes) != 1 || report.Outcomes[0].After != ops.Failed || report.Outcomes[0].Action != "unchanged" {
		t.Fatalf("report %+v", report)
	}
	assertSettled(t, s, id, ops.Failed, ops.FailurePayload{Code: ops.WorkerStartFailed, Stage: ops.StartRunnerStorage})
}

// Reconcile settles the record after the worker read it and before the worker
// writes. The worker keeps its exit error and adds no event.
func TestWorkerStartFailureYieldsToReconcile(t *testing.T) {
	s, id := launchUnknownDeploy(t)
	racing := &interleavedStore{Store: s, before: func() {
		if _, err := (Reconciler{Store: s, Systemd: absentRunner()}).Reconcile(context.Background()); err != nil {
			t.Errorf("reconcile %v", err)
		}
	}}
	refused := errors.New("podman info failed")
	if err := jobs.FailStart(t.Context(), racing, id, ops.StartRunnerStorage, refused); !errors.Is(err, refused) || err.Error() != refused.Error() {
		t.Fatalf("worker refusal %v", err)
	}
	assertSettled(t, s, id, ops.RecoveryRequired, ops.FailurePayload{Code: "recovery_required"})
}

// Two refusing workers for one record journal exactly one stage.
func TestConcurrentStartFailuresJournalOneStage(t *testing.T) {
	s, id := launchUnknownDeploy(t)
	racing := &interleavedStore{Store: s, before: func() {
		_ = jobs.FailStart(context.Background(), s, id, ops.StartPolicy, errors.New("second"))
	}}
	_ = jobs.FailStart(t.Context(), racing, id, ops.StartControlStore, errors.New("first"))
	assertSettled(t, s, id, ops.Failed, ops.FailurePayload{Code: ops.WorkerStartFailed, Stage: ops.StartPolicy})
}
