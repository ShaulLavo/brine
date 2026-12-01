package host

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestDetachedStalePlanReportsDecisionPathsBeforeEffects(t *testing.T) {
	r := newDeployRig(t)
	r.inventory.snapshot.UsedPorts = target.Known([]target.Port{20010})
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "drift-diagnostic"}).Data.(jobs.Accepted)
	r.inventory.snapshot.Identity.ID = "private-identity"
	r.inventory.snapshot.UsedPorts = target.Known([]target.Port{20011})
	r.inventory.snapshot.Versions.Systemd = target.Known("257.1")
	if err := r.runner.Run(context.Background(), accepted.OperationID); err == nil {
		t.Fatal("stale plan accepted")
	}
	status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
	if status.Operation.State != ops.Failed || r.pulls != 0 || r.units.installs != 0 {
		t.Fatal("refusal had effects", status.Operation.State)
	}
	var found, failed bool
	for _, event := range status.Events {
		if event.Kind == "plan_drift" {
			var drift plan.DecisionDrift
			if json.Unmarshal(event.Payload, &drift) != nil || !drift.Valid() || !slices.Contains(drift.Paths, "snapshot.identity.id") || !slices.Contains(drift.Paths, "snapshot.used_ports.value[0]") || !slices.Contains(drift.Paths, "snapshot.versions.systemd.value") {
				t.Fatal("missing changed paths", string(event.Payload))
			}
			if strings.Contains(string(event.Payload), "private-identity") || strings.Contains(string(event.Payload), "257.1") {
				t.Fatal("values exposed")
			}
			found = true
		}
		if event.Kind == "failure" {
			var p ops.FailurePayload
			_ = json.Unmarshal(event.Payload, &p)
			failed = failed || p.Code == "stale_plan"
		}
	}
	if !found || !failed {
		t.Fatal("diagnostic or stale_plan failure missing", status.Events)
	}
}

func TestDetachedListenerFreshnessBeforeEffects(t *testing.T) {
	for _, tc := range []struct {
		name       string
		port       target.Port
		tcp, stale bool
	}{
		{"ephemeral UDP churn", 55650, false, false},
		{"new TCP listener", 20000, true, true},
		{"new UDP listener", 20000, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDeployRig(t)
			r.inventory.snapshot.UsedPorts = target.Known([]target.Port{45006})
			planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
			accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "listener-freshness"}).Data.(jobs.Accepted)
			r.inventory.snapshot.UsedPorts = target.Known([]target.Port{tc.port})
			if tc.tcp {
				r.inventory.snapshot.PortOwners = target.Known([]target.PortOwner{{Port: tc.port, Process: "foreign"}})
			}
			err := r.runner.Run(t.Context(), accepted.OperationID)
			status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
			if tc.stale {
				if err == nil || status.Operation.State != ops.Failed || r.pulls != 0 || r.units.installs != 0 {
					t.Fatal("listener drift was not refused before effects", err, status.Operation.State)
				}
				failure := false
				for _, event := range status.Events {
					if event.Kind == "failure" {
						var payload ops.FailurePayload
						if json.Unmarshal(event.Payload, &payload) != nil {
							t.Fatal("invalid failure payload")
						}
						failure = payload.Code == "stale_plan"
					}
				}
				if !failure {
					t.Fatal("missing stale_plan failure")
				}
			} else if err != nil || status.Operation.State != ops.Succeeded || r.pulls != 1 || r.units.installs != 1 {
				t.Fatal("ephemeral churn refused healthy deployment", err, status.Operation.State)
			}
		})
	}
}

type failingDriftJournal struct {
	apply.Journal
	err error
}

func (j failingDriftJournal) AppendEvent(ctx context.Context, id string, event ops.Event) (uint64, error) {
	if event.Kind == "plan_drift" {
		return 0, j.err
	}
	return j.Journal.AppendEvent(ctx, id, event)
}

type slowInventory struct {
	base          *fakeInventory
	honorsContext bool
}

func (s slowInventory) Collect(ctx context.Context) (target.Snapshot, error) {
	<-ctx.Done()
	if s.honorsContext {
		return target.Snapshot{}, ctx.Err()
	}
	return s.base.Collect(context.Background())
}

func TestDetachedLaunchUnknownStalePlan(t *testing.T) {
	r := newDeployRig(t)
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "launch-unknown-drift"}).Data.(jobs.Accepted)
	if err := r.store.TransitionOperation(t.Context(), accepted.OperationID, ops.Queued, ops.LaunchUnknown); err != nil {
		t.Fatal(err)
	}
	r.inventory.snapshot.Versions.Systemd = target.Known("257.9")
	err := r.runner.Run(t.Context(), accepted.OperationID)
	if err == nil || result.ExitCode(err) != 5 {
		t.Fatalf("expected category-5 conflict, got err=%v exit=%d", err, result.ExitCode(err))
	}
	status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
	if status.Operation.State != ops.Failed || r.pulls != 0 || r.units.installs != 0 {
		t.Fatalf("state=%s pulls=%d installs=%d", status.Operation.State, r.pulls, r.units.installs)
	}
	drifts, stale := countDriftAndFailures(t, status.Events)
	if drifts != 1 || len(stale) != 1 || stale[0] != "stale_plan" {
		t.Fatalf("drifts=%d failures=%v", drifts, stale)
	}
}

func TestDetachedPlanDriftJournalFailureAndPolicyRefusal(t *testing.T) {
	t.Run("journal_write_failure", func(t *testing.T) {
		r := newDeployRig(t)
		planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
		accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "drift-journal-fail"}).Data.(jobs.Accepted)
		r.inventory.snapshot.Versions.Systemd = target.Known("257.9")
		journalErr := errors.New("disk full writing drift")
		exec := r.runner.Executor.(Executor)
		exec.Engine.Journal = failingDriftJournal{Journal: exec.Engine.Journal, err: journalErr}
		r.runner.Executor = exec
		err := r.runner.Run(t.Context(), accepted.OperationID)
		if result.Classify(err).Code() != result.Conflict || !errors.Is(err, journalErr) {
			t.Fatalf("expected conflict retaining journal error, got %v", err)
		}
		status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
		if status.Operation.State != ops.Failed || r.pulls != 0 || r.units.installs != 0 {
			t.Fatalf("state=%s pulls=%d installs=%d", status.Operation.State, r.pulls, r.units.installs)
		}
		drifts, failures := countDriftAndFailures(t, status.Events)
		if drifts != 0 || len(failures) != 1 || failures[0] != "stale_plan" {
			t.Fatalf("drifts=%d failures=%v", drifts, failures)
		}
	})
	t.Run("policy_refusal", func(t *testing.T) {
		r := newDeployRig(t)
		planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
		accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "drift-policy-refusal"}).Data.(jobs.Accepted)
		r.policy.err = &policy.Refusal{Code: "policy.registry_denied", Field: "image", Message: "denied"}
		err := r.runner.Run(t.Context(), accepted.OperationID)
		if err == nil || result.ExitCode(err) != 5 {
			t.Fatalf("expected category-5 policy refusal, got err=%v exit=%d", err, result.ExitCode(err))
		}
		status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
		if status.Operation.State != ops.Failed || r.pulls != 0 || r.units.installs != 0 {
			t.Fatalf("state=%s pulls=%d installs=%d", status.Operation.State, r.pulls, r.units.installs)
		}
		drifts, failures := countDriftAndFailures(t, status.Events)
		if drifts != 0 || len(failures) != 1 || failures[0] != "stale_plan" {
			t.Fatalf("drifts=%d failures=%v", drifts, failures)
		}
	})
}

func TestDetachedPreflightTimeoutWritesInterruptedNotStale(t *testing.T) {
	for _, honorsContext := range []bool{false, true} {
		name := "late_facts"
		if honorsContext {
			name = "read_error"
		}
		t.Run(name, func(t *testing.T) {
			r := newDeployRig(t)
			planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
			accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "timeout-" + name}).Data.(jobs.Accepted)
			exec := r.runner.Executor.(Executor)
			exec.Engine.EffectTimeout = 10 * time.Millisecond
			exec.Service.Inventory = slowInventory{base: r.inventory, honorsContext: honorsContext}
			r.runner.Executor = exec
			err := r.runner.Run(t.Context(), accepted.OperationID)
			if err == nil || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline error, got %v", err)
			}
			status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
			if status.Operation.State != ops.Failed || r.pulls != 0 || r.units.installs != 0 {
				t.Fatalf("state=%s pulls=%d installs=%d", status.Operation.State, r.pulls, r.units.installs)
			}
			drifts, failures := countDriftAndFailures(t, status.Events)
			if drifts != 0 || len(failures) != 1 || failures[0] != "interrupted" {
				t.Fatalf("drifts=%d failures=%v", drifts, failures)
			}
		})
	}
}

func countDriftAndFailures(t *testing.T, events []ops.Event) (int, []string) {
	t.Helper()
	drifts := 0
	failures := []string{}
	for _, event := range events {
		if event.Kind == "plan_drift" {
			drifts++
		}
		if event.Kind == "failure" {
			var p ops.FailurePayload
			if err := json.Unmarshal(event.Payload, &p); err != nil {
				t.Fatal(err)
			}
			failures = append(failures, p.Code)
		}
	}
	return drifts, failures
}
