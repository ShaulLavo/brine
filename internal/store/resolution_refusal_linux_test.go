//go:build linux

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/reconcile"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/systemd"
)

// refusalHook is the production run-op adapter shape. A fresh resolution that
// passes app-scoped recovery reaches RunResolution, which records the call.
type refusalHook struct {
	reconciler reconcile.Reconciler
	resolved   *[]string
}

func (h refusalHook) RecoverAppUnderLock(ctx context.Context, lock ops.Lock, self ops.Operation) error {
	_, err := h.reconciler.RecoverAppUnderLock(ctx, lock, self)
	return err
}

var errResolutionReached = errors.New("resolution reached")

func (h refusalHook) RunResolution(_ context.Context, _ ops.Lock, id string) error {
	*h.resolved = append(*h.resolved, id)
	return errResolutionReached
}

type noExecution struct{ t *testing.T }

func (e noExecution) Run(context.Context, string, plan.Plan, policy.Desired) error {
	e.t.Fatal("deploy executor ran for a resolution")
	return nil
}

func absentUnits() *systemd.Fake {
	return &systemd.Fake{ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
		return systemd.Properties{}, &localexec.Error{Kind: localexec.NotFound}
	}, JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil }}
}

func heldReservationOwner(t *testing.T, s *Store, id string) string {
	t.Helper()
	var owner string
	if err := s.db.QueryRow("SELECT COALESCE(owner,'') FROM udp_reservations WHERE id=? AND state='staged'", "udp-"+id).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	return owner
}

// A UDP resolution refused for host recovery is terminal without touching its
// source's staged reservation, and the source stays resolvable with a fresh key.
func TestRefusedUDPResolutionKeepsSourceReservationAndAllowsFreshRetry(t *testing.T) {
	ctx := t.Context()
	s := openTest(t)
	in := udpStoreInput(t)
	source, p := saveUDPOperation(t, s, in, "source")
	if err := s.PrepareUDP(ctx, source.ID, p); err != nil {
		t.Fatal(err)
	}
	for _, state := range []ops.State{ops.Preflight, ops.RecoveryRequired} {
		if err := s.SetOperationState(ctx, source.ID, state); err != nil {
			t.Fatal(err)
		}
	}
	hostWide, err := s.CreateReconcileOperation(ctx, "udp-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TransitionOperation(ctx, hostWide.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	refused, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: source.ID}, "udp-test", "resolve-refused")
	if err != nil {
		t.Fatal(err)
	}

	resolved := []string{}
	reconciler := reconcile.Reconciler{Store: s, Systemd: absentUnits()}
	runner := jobs.Runner{Store: s, Reconciler: refusalHook{reconciler: reconciler, resolved: &resolved}, Executor: noExecution{t}}
	if err := runner.Run(ctx, refused.ID); result.Classify(err).Code() != result.HostRecoveryPending {
		t.Fatalf("refusal error %v", err)
	}
	if current, err := s.GetOperation(ctx, refused.ID); err != nil || current.State != ops.Failed {
		t.Fatalf("refused resolution %+v error %v", current, err)
	}
	if current, err := s.GetOperation(ctx, source.ID); err != nil || current.State != ops.RecoveryRequired {
		t.Fatalf("source %+v error %v", current, err)
	}
	if owner := heldReservationOwner(t, s, source.ID); owner != source.ID {
		t.Fatalf("source reservation owner %q", owner)
	}

	// The explicit host-wide reconcile clears the blocker.
	if _, err := reconciler.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if current, err := s.GetOperation(ctx, hostWide.ID); err != nil || current.State != ops.RecoveryRequired {
		t.Fatalf("host-wide blocker %+v error %v", current, err)
	}
	retry, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: source.ID}, "udp-test", "resolve-retry")
	if err != nil {
		t.Fatalf("fresh resolution key refused: %v", err)
	}
	if err := runner.Run(ctx, retry.ID); !errors.Is(err, errResolutionReached) || len(resolved) != 1 || resolved[0] != retry.ID {
		t.Fatalf("fresh resolution did not reach its resolver: resolved %v error %v", resolved, err)
	}
	if owner := heldReservationOwner(t, s, source.ID); owner != source.ID {
		t.Fatalf("source reservation owner after retry %q", owner)
	}
}

// Leaving the launch states still requires the whole family to be settled.
func TestStartedUDPResolutionStillWaitsForFamilyReservations(t *testing.T) {
	ctx := t.Context()
	s := openTest(t)
	in := udpStoreInput(t)
	source, p := saveUDPOperation(t, s, in, "source")
	if err := s.PrepareUDP(ctx, source.ID, p); err != nil {
		t.Fatal(err)
	}
	for _, state := range []ops.State{ops.Preflight, ops.RecoveryRequired} {
		if err := s.SetOperationState(ctx, source.ID, state); err != nil {
			t.Fatal(err)
		}
	}
	child, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: source.ID}, "udp-test", "resolve")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TransitionOperation(ctx, child.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := s.TransitionOperation(ctx, child.ID, ops.Preflight, ops.Failed); !errors.Is(err, ErrConflict) {
		t.Fatalf("started resolution abandoned its family's reservation: %v", err)
	}
}

type refusingLauncher struct {
	runner jobs.Runner
	err    *error
}

// Launch runs the short-lived job to completion before the launch probe gives
// up, so the launcher's uncertain report lands after the refusal.
func (l refusingLauncher) Launch(ctx context.Context, id systemd.OperationID) error {
	*l.err = l.runner.Run(ctx, id.String())
	return &localexec.Error{Kind: localexec.UnknownOutcome}
}

func TestLateLaunchReportKeepsRefusalAsDiagnosedFailure(t *testing.T) {
	ctx := t.Context()
	s := openTest(t)
	p, err := plan.Build(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SavePlan(ctx, p, fixture(t).Desired); err != nil {
		t.Fatal(err)
	}
	hostWide, err := s.CreateReconcileOperation(ctx, "late-launch")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TransitionOperation(ctx, hostWide.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	var runErr error
	runner := jobs.Runner{Store: s, Reconciler: refusalHook{reconciler: reconcile.Reconciler{Store: s, Systemd: absentUnits()}, resolved: &[]string{}}, Executor: noExecution{t}}
	service := jobs.Service{Store: s, Requester: "late-launch", Launcher: refusingLauncher{runner: runner, err: &runErr}}
	accepted, err := service.Apply(ctx, p.Hash, "late-launch-key")
	if err != nil || result.Classify(runErr).Code() != result.HostRecoveryPending {
		t.Fatalf("apply %+v error %v run %v", accepted, err, runErr)
	}
	events, err := s.EventsAfter(ctx, accepted.OperationID, 0, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if last := events[len(events)-1]; last.Kind != "failure" || string(last.Payload) != `{"code":"launch_unknown"}` {
		t.Fatalf("launch report was not journaled after the refusal: %+v", events)
	}
	records, err := s.RecentOperations(ctx, p.App, 1)
	if err != nil || len(records) != 1 || records[0].Operation.State != ops.Failed || records[0].FailureCode != "host_recovery_pending" {
		t.Fatalf("records %+v error %v", records, err)
	}
}

func TestLaunchUnknownStaysDiagnosedWithoutAnExecutionOutcome(t *testing.T) {
	ctx := t.Context()
	s := openTest(t)
	p, err := plan.Build(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SavePlan(ctx, p, fixture(t).Desired); err != nil {
		t.Fatal(err)
	}
	service := jobs.Service{Store: s, Requester: "launch-only", Launcher: refusingLauncher{runner: jobs.Runner{}, err: new(error)}}
	if _, err := service.Apply(ctx, p.Hash, "launch-only-key"); err != nil {
		t.Fatal(err)
	}
	records, err := s.RecentOperations(ctx, p.App, 1)
	if err != nil || len(records) != 1 || records[0].Operation.State != ops.LaunchUnknown || records[0].FailureCode != "launch_unknown" {
		t.Fatalf("records %+v error %v", records, err)
	}
}

type launchOutcome struct{ err error }

func (l launchOutcome) Launch(context.Context, systemd.OperationID) error { return l.err }

// A resolution adopts its source's steps before launch. A successor that never
// entered run-op reports only its own launch observation, not the copied step.
func TestResolutionLaunchDiagnosisIgnoresAdoptedSourceSteps(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		state ops.State
		code  string
	}{
		{"launch_unknown", &localexec.Error{Kind: localexec.UnknownOutcome}, ops.LaunchUnknown, "launch_unknown"},
		{"launch_failed", errors.New("launch refused"), ops.Failed, "launch_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := openTest(t)
			in := fixture(t)
			p, err := plan.Build(in)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.SavePlan(ctx, p, in.Desired); err != nil {
				t.Fatal(err)
			}
			source, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, "adopted", "source")
			if err != nil {
				t.Fatal(err)
			}
			for _, state := range []ops.State{ops.Preflight, ops.Preparing} {
				if err := s.SetOperationState(ctx, source.ID, state); err != nil {
					t.Fatal(err)
				}
			}
			for _, payload := range []string{`{"step":"pull_image","outcome":"intent"}`, `{"step":"pull_image","outcome":"unknown","code":"interrupted"}`} {
				if _, err := s.AppendEvent(ctx, source.ID, ops.Event{Kind: "step", Payload: []byte(payload)}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.SetOperationState(ctx, source.ID, ops.RecoveryRequired); err != nil {
				t.Fatal(err)
			}
			service := jobs.Service{Store: s, Requester: "adopted", Launcher: launchOutcome{tc.err}}
			accepted, _ := service.Resolve(ctx, source.ID, "successor")
			if accepted.OperationID == "" && tc.state == ops.LaunchUnknown {
				t.Fatal("resolution not accepted")
			}
			records, err := s.RecentOperations(ctx, p.App, 2)
			if err != nil || len(records) != 2 {
				t.Fatalf("records %+v error %v", records, err)
			}
			successor := records[0]
			if successor.Operation.Kind != ops.Resolve || successor.Operation.State != tc.state || successor.FailureCode != tc.code {
				t.Fatalf("successor %+v", successor)
			}
			if records[1].Operation.ID != source.ID || records[1].FailureCode != "interrupted" {
				t.Fatalf("source %+v", records[1])
			}
		})
	}
}
