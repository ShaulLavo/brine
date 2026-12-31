package apply

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/target"
)

// failedRollbackCheck rolls an update back after its routed check failed and
// lets the restored release's check fail too.
func failedRollbackCheck(t *testing.T, udp string) (r *rig, repair func()) {
	t.Helper()
	if udp == "" {
		r = newRig(t, true)
	} else {
		r = newUDPRig(t, udp).rig
	}
	r.executor.Facts = FactsFunc(func(context.Context) (Facts, error) { return r.facts, nil })
	failing := []string{"check_routed", "rollback_check"}
	r.executor.Health = healthFunc(func(context.Context, policy.Desired, target.Port, bool) error {
		if slices.Contains(failing, r.intent) {
			return injected
		}
		return nil
	})
	if err := r.executor.Run(t.Context(), "operation", r.plan, r.desired); err == nil || r.state != RecoveryRequired {
		t.Fatalf("ended %s: %v", r.state, err)
	}
	r.effects = nil
	return r, func() { failing = nil }
}

func TestRollbackCheckRunsAgainWithoutRepeatingFinishedSteps(t *testing.T) {
	for _, udp := range []string{"", "retain", "move", "release"} {
		for _, crashed := range []bool{false, true} {
			name := "udp " + udp
			if crashed {
				name += ", crashed during the check"
			}
			t.Run(name, func(t *testing.T) {
				r, repair := failedRollbackCheck(t, udp)
				events := slices.Clone(r.events)
				repair()
				source := Operation{ID: "source", Kind: ops.Deploy, PlanID: r.plan.Hash, State: RecoveryRequired}
				successor := Operation{ID: "operation", Kind: ops.Resolve, RecoveryOf: source.ID, PlanID: r.plan.Hash, State: Queued}
				var assessment Recovery
				var err error
				if crashed {
					last := slices.IndexFunc(events, func(event Event) bool { return strings.Contains(string(event.Payload), `"rollback_check"`) })
					r.state = RollingBack
					source.State = RollingBack
					assessment, err = r.executor.InspectRecovery(t.Context(), source, r.plan, r.desired, events[:last+1])
				} else {
					r.state, r.operationKind = Queued, ops.Resolve
					assessment, err = r.executor.InspectResolution(t.Context(), successor, source, r.plan, r.desired, events)
				}
				if err != nil || assessment.Action != RestorePrevious || len(r.effects) != 0 {
					t.Fatal(assessment.Action, err, r.effects)
				}
				_ = r.executor.Recover(t.Context(), assessment)
				if r.state != RolledBack || !r.active {
					t.Fatalf("ended %s, active %v, effects %v", r.state, r.active, r.effects)
				}
				for _, effect := range r.effects {
					if !slices.Contains([]string{"rollback_udp_check", "previous_udp", "candidate_udp_absent", "rollback_udp"}, effect) {
						t.Fatal("repeated a finished step", r.effects)
					}
				}
			})
		}
	}
}

func TestRollbackCheckNeedsTheRestoredState(t *testing.T) {
	for name, drift := range map[string]func(*rig){
		"service stopped": func(r *rig) { r.active = false },
		"unit changed": func(r *rig) {
			r.setLiveUnits([]target.Unit{{Name: "hello.container", Hash: "sha256:" + strings.Repeat("e", 64)}})
		},
		"route changed":      func(r *rig) { r.facts.Routing.Files = map[string]string{"hello.caddy": "changed"} },
		"policy changed":     func(r *rig) { r.facts.Input.Desired.PolicyHash = "sha256:" + strings.Repeat("f", 64) },
		"generation changed": func(r *rig) { r.facts.Input.State.Generation++ },
	} {
		t.Run(name, func(t *testing.T) {
			r, repair := failedRollbackCheck(t, "")
			repair()
			drift(r)
			source := Operation{ID: "source", Kind: ops.Deploy, PlanID: r.plan.Hash, State: RecoveryRequired}
			successor := Operation{ID: "operation", Kind: ops.Resolve, RecoveryOf: source.ID, PlanID: r.plan.Hash, State: Queued}
			assessment, err := r.executor.InspectResolution(t.Context(), successor, source, r.plan, r.desired, r.events)
			if err != nil || assessment.Action != RequireRecovery || len(r.effects) != 0 {
				t.Fatal(assessment.Action, err, r.effects)
			}
		})
	}
}
