//go:build linux

package host

import (
	"context"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/systemd"
)

// dieIn kills the worker inside one call to the service manager, before or
// after the call took effect.
func (r *disallowedRig) dieIn(call string, after bool) {
	manager := r.engine.Systemd.(*systemd.Fake)
	start, stop, reload := manager.StartFunc, manager.StopFunc, manager.DaemonReloadFunc
	die := func(effect func() error) error {
		manager.StartFunc, manager.StopFunc, manager.DaemonReloadFunc = start, stop, reload
		if after {
			_ = effect()
		}
		panic(errWorkerDied)
	}
	switch call {
	case "start_unit":
		manager.StartFunc = func(ctx context.Context, u systemd.Unit) error { return die(func() error { return start(ctx, u) }) }
	case "stop_unit":
		manager.StopFunc = func(ctx context.Context, u systemd.Unit) error { return die(func() error { return stop(ctx, u) }) }
	case "reload_units":
		manager.DaemonReloadFunc = func(context.Context) error { return die(func() error { return nil }) }
	}
}

// interrupt runs a command whose worker dies at the named moment.
func (r *disallowedRig) interrupt(t *testing.T, action plan.ChangeKind, moment string) ops.Operation {
	t.Helper()
	when, step, _ := strings.Cut(moment, " ")
	if when == "before" {
		r.useJournal(dyingJournal{r.store, step})
	} else {
		r.dieIn(step, when == "after")
	}
	op := r.apply(t, r.lifecycle(t, action).PlanID)
	r.useJournal(r.store)
	if op.State.IsTerminal() {
		t.Fatalf("%s ended %s before the worker died", action, op.State)
	}
	return op
}

func (r *disallowedRig) reconcile(t *testing.T, op ops.Operation) ops.State {
	t.Helper()
	r.keys++
	r.accept(t, "reconcile", dispatch.ReconcileArgs{})
	return r.operation(t, op.ID).Operation.State
}

func (r *disallowedRig) resolve(t *testing.T, op ops.Operation) ops.Operation {
	t.Helper()
	r.keys++
	return r.accept(t, "resolve", dispatch.ResolveArgs{OperationID: op.ID, IdempotencyKey: "resolve-" + op.ID})
}

// An interrupted restart, start or stop finishes what was asked, with and
// without a UDP port, and also when the policy was edited after the deployment.
func TestInterruptedLifecycleCommandFinishes(t *testing.T) {
	restart := []string{"before stop_unit", "in stop_unit", "after stop_unit", "before reload_units", "in reload_units", "before start_unit", "in start_unit", "after start_unit", "before check_direct"}
	for action, moments := range map[plan.ChangeKind][]string{
		plan.RestartApp: restart,
		plan.StartApp:   restart[3:],
		plan.StopApp:    restart[:3],
	} {
		for _, udp := range []string{"none", "keeps"} {
			for _, edited := range []bool{false, true} {
				for _, moment := range moments {
					name := strings.Join([]string{string(action), "UDP " + udp, map[bool]string{false: "same policy", true: "edited policy"}[edited], moment}, "/")
					t.Run(name, func(t *testing.T) {
						r := newDisallowedRig(t, udp)
						r.policy.p = r.oldPolicy
						if edited {
							r.policy.p = editedPolicy(t, otherEdit)
						}
						if action == plan.StartApp {
							r.manage(t, plan.StopApp, false)
						}
						op := r.interrupt(t, action, moment)
						if state := r.reconcile(t, op); state != ops.Succeeded || r.active != (action != plan.StopApp) {
							t.Fatalf("interrupted %s ended %s, running %v", action, state, r.active)
						}
						r.deploy(t, r.oldSpec+"[health]\npath = \"/second\"\n")
					})
				}
			}
		}
	}
}

// Recovery leaves an app stopped that the policy no longer allows, or that was
// stopped later. Once neither holds, resolve finishes the stuck restart.
func TestInterruptedRestartDoesNotStartAnAppThatMustStayStopped(t *testing.T) {
	for _, udp := range []string{"none", "keeps"} {
		t.Run("UDP "+udp, func(t *testing.T) {
			r := newDisallowedRig(t, udp)
			r.policy.p = r.oldPolicy
			op := r.interrupt(t, plan.RestartApp, "before reload_units")
			r.policy.p = r.lowered
			if state := r.reconcile(t, op); state != ops.RecoveryRequired || r.active {
				t.Fatalf("disallowed app: restart ended %s, running %v", state, r.active)
			}
			if op = r.resolve(t, op); op.State != ops.RecoveryRequired || r.active {
				t.Fatalf("disallowed app: resolve ended %s, running %v", op.State, r.active)
			}
			r.policy.p = r.oldPolicy
			r.manage(t, plan.StopApp, false)
			if op = r.resolve(t, op); op.State != ops.RecoveryRequired || r.active {
				t.Fatalf("stopped later: resolve ended %s, running %v", op.State, r.active)
			}
			r.manage(t, plan.StartApp, true)
			if op = r.resolve(t, op); op.State != ops.Succeeded || !r.active {
				t.Fatalf("started again: resolve ended %s, running %v", op.State, r.active)
			}
			app, err := spec.Parse([]byte(r.oldSpec))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.service.DeploymentState(t.Context(), app); err != nil {
				t.Fatalf("deployment review after the resolve: %v", err)
			}
		})
	}
}
