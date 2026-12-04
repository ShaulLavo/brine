//go:build linux

package reconcile

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
)

// runnerHook mirrors the production run-op adapter's error-only contract.
type runnerHook struct{ reconciler Reconciler }

func (h runnerHook) RecoverAppUnderLock(ctx context.Context, lock ops.Lock, self ops.Operation) error {
	_, err := h.reconciler.RecoverAppUnderLock(ctx, lock, self)
	return err
}

type refuseExecution struct{ t *testing.T }

func (e refuseExecution) Run(context.Context, string, plan.Plan, policy.Desired) error {
	e.t.Fatal("executed despite pending host recovery")
	return nil
}

func deployFor(t *testing.T, s *store.Store, app, key string, state ops.State) ops.Operation {
	t.Helper()
	p, desired := appPlan(t, app)
	id, err := s.SavePlan(context.Background(), p, desired)
	if err != nil {
		t.Fatal(err)
	}
	op, _, err := s.CreateOperation(context.Background(), ops.Intent{Kind: ops.Deploy, PlanID: id}, "fixture-requester", key)
	if err != nil {
		t.Fatal(err)
	}
	return advance(t, s, op, state)
}

func advance(t *testing.T, s *store.Store, op ops.Operation, state ops.State) ops.Operation {
	t.Helper()
	if state != ops.Queued {
		if err := s.TransitionOperation(context.Background(), op.ID, ops.Queued, state); err != nil {
			t.Fatal(err)
		}
	}
	current, err := s.GetOperation(context.Background(), op.ID)
	if err != nil {
		t.Fatal(err)
	}
	return current
}

type journalSnapshot struct {
	state  ops.State
	events int
}

func snapshot(t *testing.T, s *store.Store, id string) journalSnapshot {
	t.Helper()
	op, err := s.GetOperation(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.EventsAfter(context.Background(), id, 0, 1024)
	if err != nil {
		t.Fatal(err)
	}
	return journalSnapshot{state: op.State, events: len(events)}
}

// runningUnits reports the listed operations' transient units as running and
// every other unit as absent.
func runningUnits(ids ...string) *systemd.Fake {
	fake := absentRunner()
	absent := fake.ShowFunc
	running := map[string]bool{}
	for _, id := range ids {
		running["brine-op-"+id+".service"] = true
	}
	fake.ShowFunc = func(ctx context.Context, unit systemd.Unit) (systemd.Properties, error) {
		if running[unit.String()] {
			return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
		}
		return absent(ctx, unit)
	}
	return fake
}

func TestApplyRefusesAnotherAppsPendingRecoveryWithoutChangingEitherApp(t *testing.T) {
	ctx := context.Background()
	s, self, _ := fixture(t)
	ownStuck := deployFor(t, s, "hello", "own-stuck", ops.Preflight)
	foreignStuck := deployFor(t, s, "maple", "maple-stuck", ops.Preflight)
	foreignQueued := deployFor(t, s, "maple", "maple-queued", ops.Queued)
	hostWide, err := s.CreateReconcileOperation(ctx, "fixture-requester")
	if err != nil {
		t.Fatal(err)
	}
	hostWide = advance(t, s, hostWide, ops.Preflight)
	untouched := []string{ownStuck.ID, foreignStuck.ID, foreignQueued.ID, hostWide.ID}
	before := map[string]journalSnapshot{}
	for _, id := range untouched {
		before[id] = snapshot(t, s, id)
	}

	runner := jobs.Runner{Store: s, Reconciler: runnerHook{Reconciler{Store: s, Systemd: absentRunner()}}, Executor: refuseExecution{t}}
	err = runner.Run(ctx, self.ID)
	var pending *ops.RecoveryPendingError
	if result.Classify(err).Code() != result.HostRecoveryPending || !errors.As(err, &pending) {
		t.Fatalf("error %v", err)
	}
	want := []ops.RecoveryBlockerPayload{{OperationID: foreignStuck.ID, App: "maple"}, {OperationID: hostWide.ID, App: ""}}
	byID := func(a, b ops.RecoveryBlockerPayload) int { return strings.Compare(a.OperationID, b.OperationID) }
	slices.SortFunc(want, byID)
	if !slices.Equal(pending.Blockers, want) {
		t.Fatalf("blockers %+v want %+v", pending.Blockers, want)
	}
	for _, id := range untouched {
		if after := snapshot(t, s, id); after != before[id] {
			t.Fatalf("operation %s changed from %+v to %+v", id, before[id], after)
		}
	}

	current, err := s.GetOperation(ctx, self.ID)
	if err != nil || current.State != ops.Failed {
		t.Fatalf("refused operation %+v error %v", current, err)
	}
	events, err := s.EventsAfter(ctx, self.ID, 0, 1024)
	if err != nil {
		t.Fatal(err)
	}
	journal := []string{}
	for _, event := range events {
		if event.Kind != "state" {
			journal = append(journal, event.Kind+":"+string(event.Payload))
		}
	}
	expected := []string{}
	for _, blocker := range want {
		expected = append(expected, `recovery_blocker:{"operation_id":"`+blocker.OperationID+`","app":"`+blocker.App+`"}`)
	}
	expected = append(expected, `failure:{"code":"host_recovery_pending"}`)
	if !slices.Equal(journal, expected) {
		t.Fatalf("journal %v want %v", journal, expected)
	}
	records, err := s.RecentOperations(ctx, "hello", 8)
	if err != nil {
		t.Fatal(err)
	}
	found := slices.ContainsFunc(records, func(record ops.OperationRecord) bool {
		return record.Operation.ID == self.ID && record.FailureCode == "host_recovery_pending"
	})
	if !found {
		t.Fatalf("diagnosis records %+v", records)
	}
}

func TestApplyStillRecoversItsOwnAppBesideLiveForeignWork(t *testing.T) {
	ctx := context.Background()
	s, self, _ := fixture(t)
	ownStuck := deployFor(t, s, "hello", "own-stuck", ops.Preflight)
	foreignRunning := deployFor(t, s, "maple", "maple-running", ops.Preflight)
	foreignQueued := deployFor(t, s, "maple", "maple-queued", ops.Queued)
	foreign := []string{foreignRunning.ID, foreignQueued.ID}
	before := map[string]journalSnapshot{}
	for _, id := range foreign {
		before[id] = snapshot(t, s, id)
	}
	lock, err := s.AcquireHostLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()

	r := Reconciler{Store: s, Systemd: runningUnits(foreignRunning.ID)}
	report, err := r.RecoverAppUnderLock(ctx, lock, self)
	if err != nil {
		t.Fatalf("report %+v error %v", report, err)
	}
	if len(report.Outcomes) != 1 || report.Outcomes[0].OperationID != ownStuck.ID || report.Outcomes[0].After != ops.RecoveryRequired {
		t.Fatalf("report %+v", report)
	}
	if current := snapshot(t, s, ownStuck.ID); current.state != ops.RecoveryRequired {
		t.Fatalf("own app operation not recovered: %+v", current)
	}
	if current := snapshot(t, s, self.ID); current.state != ops.Queued {
		t.Fatalf("runner's own operation changed: %+v", current)
	}
	for _, id := range foreign {
		if after := snapshot(t, s, id); after != before[id] {
			t.Fatalf("foreign operation %s changed from %+v to %+v", id, before[id], after)
		}
	}
}
