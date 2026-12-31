//go:build linux

package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

// unrelatedGrant changes the policy hash and nothing about the hello app.
func unrelatedGrant(app string) string { return app + " = [\"" + app + "-token\"]\n" }

func rollbackPolicy(t *testing.T, grants string) policy.Policy {
	t.Helper()
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	raw = bytes.Replace(raw, []byte("schema_version = 1\n"), []byte("schema_version = 1\ncaddy_port = 443\n"), 1)
	pol, err := policy.Parse(append(raw, []byte("\n"+grants)...))
	if err != nil {
		t.Fatal(err)
	}
	return pol
}

// gatedHealth runs the production policy gate and replaces only the HTTP probe
// behind it. The /bad release is unhealthy.
type gatedHealth struct {
	gate   policyHealth
	during func()
	probes []string
}

func (h *gatedHealth) Check(ctx context.Context, d policy.Desired, port target.Port, routed bool) error {
	if d.Health.Path == "/bad" {
		h.during()
		return errors.New("candidate unhealthy")
	}
	// A canceled context stops the real check right after its policy gate.
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.gate.Check(stopped, d, port, routed); !errors.Is(err, context.Canceled) {
		return err
	}
	h.probes = append(h.probes, fmt.Sprintf("%s:%d routed=%v", d.Health.Path, port, routed))
	return nil
}

func TestAutomaticRollbackUsesTheOperationPolicy(t *testing.T) {
	for _, tc := range []struct {
		name           string
		before, during string
		unknownStart   bool
		state          ops.State
		probes         []string
	}{
		{name: "unchanged", state: ops.RolledBack, probes: []string{"direct", "routed"}},
		{name: "edited before the deploy", before: unrelatedGrant("other"), state: ops.RolledBack, probes: []string{"direct", "routed"}},
		{name: "edited before the deploy, start read back", before: unrelatedGrant("other"), unknownStart: true, state: ops.RolledBack, probes: []string{"direct", "direct", "routed"}},
		{name: "edited during the deploy", before: unrelatedGrant("other"), during: unrelatedGrant("another"), state: ops.RecoveryRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDeployRig(t)
			r.policy.p = rollbackPolicy(t, "")
			health := &gatedHealth{gate: policyHealth{r.policy}}
			executor := r.runner.Executor.(Executor)
			executor.Engine.Health = health
			r.runner.Executor = executor
			first := r.deploySecretRelease(t, "fixture-first")

			health.probes = nil
			r.policy.p = rollbackPolicy(t, tc.before)
			manager := executor.Engine.Systemd.(*systemd.Fake)
			start := manager.StartFunc
			health.during = func() {
				if tc.during != "" {
					r.policy.p = rollbackPolicy(t, tc.before+tc.during)
				}
				if !tc.unknownStart {
					return
				}
				manager.StartFunc = func(ctx context.Context, unit systemd.Unit) error {
					return errors.Join(start(ctx, unit), &localexec.Error{Kind: localexec.Timeout})
				}
			}
			r.spec += "[health]\npath = \"/bad\"\n"
			planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
			accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-second"}).Data.(jobs.Accepted)
			if err := r.runner.Run(t.Context(), accepted.OperationID); err == nil {
				t.Fatal("unhealthy release committed")
			}
			status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
			want := []string(nil)
			for _, probe := range tc.probes {
				want = append(want, fmt.Sprintf("/:%d routed=%v", first.HostPort, probe == "routed"))
			}
			if status.Operation.State != tc.state || !slices.Equal(health.probes, want) {
				t.Fatalf("state %s after probes %v, want %s after %v", status.Operation.State, health.probes, tc.state, want)
			}
			head, err := r.store.CurrentRelease(t.Context(), "hello")
			if err != nil || head.ID != first.ID {
				t.Fatal("release head moved", head.ID, err)
			}
		})
	}
}

func TestRollbackPlanAppliesUnderTheReviewedPolicy(t *testing.T) {
	for _, drift := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited after review=%v", drift), func(t *testing.T) {
			r := newDeployRig(t)
			first := r.deploySecretRelease(t, "fixture-first")
			r.spec += "[health]\npath = \"/second\"\n"
			second := r.deploySecretRelease(t, "fixture-second")
			r.policy.p = rollbackPolicy(t, unrelatedGrant("other"))
			planned := r.call(t, "rollback", dispatch.RollbackArgs{App: "hello", ReleaseID: first.ID}).Data.(apps.RollbackPlan)
			if planned.Kind != plan.Update || len(planned.Conflicts) != 0 {
				t.Fatalf("rollback plan %+v", planned)
			}
			if drift {
				r.policy.p = rollbackPolicy(t, unrelatedGrant("other")+unrelatedGrant("another"))
			}
			accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-rollback"}).Data.(jobs.Accepted)
			err := r.runner.Run(t.Context(), accepted.OperationID)
			head, headErr := r.store.CurrentRelease(t.Context(), "hello")
			if headErr != nil {
				t.Fatal(headErr)
			}
			if drift {
				if result.Classify(err).Code() != result.Conflict || head.ID != second.ID {
					t.Fatalf("stale rollback ended with %v on %s", err, head.ID)
				}
				return
			}
			if err != nil || head.PlanID != planned.PlanID || !reflect.DeepEqual(head.Image, first.Image) || head.HostPort != first.HostPort {
				t.Fatalf("rollback ended with %v on %+v, want the evidence of %+v", err, head, first)
			}
		})
	}
}
