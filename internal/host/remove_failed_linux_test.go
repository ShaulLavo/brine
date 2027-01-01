//go:build linux

package host

import (
	"context"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/systemd"
)

// refusedRoutes answers like Caddy when the new configuration doesn't validate.
type refusedRoutes struct{ udpRuntimeRoutes }

func (refusedRoutes) Withdraw(_ context.Context, before caddy.State, _ string) (caddy.Result, error) {
	return caddy.Result{Outcome: caddy.Unchanged, Previous: before.Generation, Current: before.Generation}, errors.New("configuration refused")
}

type stuckUnits struct{ udpRuntimeUnits }

func (stuckUnits) Remove(context.Context, string, string) error {
	return errors.New("staging directory is not readable")
}

// A removal that failed at any step can be finished with resolve once the cause
// is gone. Until then resolve changes nothing and can be repeated.
func TestFailedRemovalResolvesOnceTheCauseIsGone(t *testing.T) {
	exit := &localexec.Error{Kind: localexec.Failed, ExitCode: 1}
	faults := map[string]func(*apply.Executor, *systemd.Fake){
		"withdraw_route": func(e *apply.Executor, _ *systemd.Fake) {
			e.Routes = refusedRoutes{e.Routes.(udpRuntimeRoutes)}
		},
		"stop_unit": func(_ *apply.Executor, m *systemd.Fake) {
			m.StopFunc = func(context.Context, systemd.Unit) error { return exit }
		},
		"remove_unit": func(e *apply.Executor, _ *systemd.Fake) {
			e.Units = stuckUnits{e.Units.(udpRuntimeUnits)}
		},
		"reload_units": func(_ *apply.Executor, m *systemd.Fake) {
			m.DaemonReloadFunc = func(context.Context) error { return exit }
		},
	}
	for _, udp := range []string{"none", "keeps"} {
		for step, fail := range faults {
			t.Run("UDP "+udp+"/"+step, func(t *testing.T) {
				r := newDisallowedRig(t, udp)
				r.policy.p = r.oldPolicy
				engine, manager := r.engine, *r.engine.Systemd.(*systemd.Fake)
				fail(&r.engine, r.engine.Systemd.(*systemd.Fake))
				r.useJournal(r.store)

				op := r.apply(t, r.lifecycle(t, plan.RemoveApp).PlanID)
				r.requireStuckRemoval(t, op, step)
				op = r.accept(t, "resolve", dispatch.ResolveArgs{OperationID: op.ID, IdempotencyKey: "too-early"})
				r.requireStuckRemoval(t, op, step)

				r.engine = engine
				*r.engine.Systemd.(*systemd.Fake) = manager
				r.useJournal(r.store)
				op = r.accept(t, "resolve", dispatch.ResolveArgs{OperationID: op.ID, IdempotencyKey: "repaired"})
				if op.State != ops.Succeeded || r.active || r.unit != nil || r.route != nil {
					t.Fatalf("resolve ended %s, running %v, unit %t, route %t", op.State, r.active, r.unit != nil, r.route != nil)
				}
				r.deploy(t, r.oldSpec)
			})
		}
	}
}

// requireStuckRemoval checks that exactly the steps before the failure took effect.
func (r *disallowedRig) requireStuckRemoval(t *testing.T, op ops.Operation, step string) {
	t.Helper()
	routed := step == "withdraw_route"
	running := routed || step == "stop_unit"
	installed := step != "reload_units"
	if op.State != ops.RecoveryRequired || (r.route != nil) != routed || r.active != running || (r.unit != nil) != installed {
		t.Fatalf("failed removal ended %s, route %t, running %v, unit %t", op.State, r.route != nil, r.active, r.unit != nil)
	}
}
