package apply

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/quadlet"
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

// Interrupted reports the generations of the last publication, like the real
// manager does for unchanged files.
func (r *rig) Interrupted(_ context.Context, committed caddy.State, p plan.Plan, d policy.Desired) (installed, previous caddy.State, err error) {
	return caddy.State{Generation: committed.Generation + 1, Files: maps.Clone(committed.Files)}, committed, r.interruptedErr
}

func TestInterruptedRouteChangesContinueWithTheRollback(t *testing.T) {
	for _, udp := range []string{"", "create", "retain", "move", "release"} {
		for _, tc := range []struct {
			name, step, outcome, code string
			quiesced                  bool
		}{
			{name: "restore failed", step: "rollback_route", outcome: "failed", code: "rollback_failed", quiesced: true},
			{name: "crashed during the restore", step: "rollback_route", outcome: "intent", quiesced: true},
			{name: "crashed after an unsettled publication", step: "publish_route", outcome: "failed", code: "rollback_failed"},
		} {
			t.Run("udp "+udp+", "+tc.name, func(t *testing.T) {
				r := newRig(t, true)
				if udp != "" {
					r = newUDPRig(t, udp).rig
				}
				r.executor.Facts = FactsFunc(func(context.Context) (Facts, error) { return r.facts, nil })
				r.failStep = "check_routed"
				if tc.step == "publish_route" {
					r.failStep = tc.step
				}
				// The first pass only records an ordinary rollback's journal.
				if err := r.executor.Run(t.Context(), "operation", r.plan, r.desired); err == nil || r.state != RolledBack {
					t.Fatalf("ended %s: %v", r.state, err)
				}
				at := slices.IndexFunc(r.events, func(event Event) bool { return strings.Contains(string(event.Payload), `"`+tc.step+`"`) })
				events := slices.Clone(r.events[:at+1])
				if tc.outcome != "intent" {
					payload, _ := json.Marshal(ops.StepPayload{Step: tc.step, Outcome: tc.outcome, Code: tc.code})
					events = append(events, Event{Kind: "step", Payload: payload})
				}
				unit, err := quadlet.Render(r.desired, r.plan, *r.plan.Image.ManifestDigest.Value)
				if err != nil {
					t.Fatal(err)
				}
				r.setLiveUnits([]target.Unit{{Name: unit.Name(), Hash: unit.Hash()}})
				r.failStep, r.effects, r.active, r.state = "", nil, !tc.quiesced, Checking
				if tc.quiesced {
					r.state = RollingBack
				}
				op := Operation{ID: "operation", Kind: ops.Deploy, PlanID: r.plan.Hash, State: r.state}

				r.interruptedErr = injected
				refused, err := r.executor.InspectRecovery(t.Context(), op, r.plan, r.desired, events)
				if err != nil || refused.Action != RequireRecovery {
					t.Fatal("changed files accepted", refused.Action, err)
				}
				r.interruptedErr = nil
				assessment, err := r.executor.InspectRecovery(t.Context(), op, r.plan, r.desired, events)
				if err != nil || assessment.Action != RestorePrevious || len(r.effects) != 0 {
					t.Fatal(assessment.Action, err, r.effects)
				}
				_ = r.executor.Recover(t.Context(), assessment)
				if r.state != RolledBack || r.active != r.hasRelease || !slices.Contains(r.effects, "rollback_route") || slices.Contains(r.effects, "rollback_quiesce") == tc.quiesced {
					t.Fatalf("ended %s, active %v, effects %v", r.state, r.active, r.effects)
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
