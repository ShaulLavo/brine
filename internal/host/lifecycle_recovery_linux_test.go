//go:build linux

package host

import (
	"context"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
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

// The policy can change during the recovery, after it was admitted.
func TestInterruptedRestartStaysStoppedOnceThePolicyDisallowsIt(t *testing.T) {
	lowered := disallowedPolicy(t, lowMemory, "4433")
	narrowed := disallowedPolicy(t, memory, "4434")
	unrelated := editedPolicy(t, otherEdit)
	for _, tc := range []struct {
		name, udp string
		edited    policy.Policy
	}{
		{"lower ceiling/UDP none", "none", lowered},
		{"lower ceiling/UDP keeps", "keeps", lowered},
		{"narrower UDP grant", "keeps", narrowed},
		{"unrelated edit/UDP none", "none", unrelated},
		{"unrelated edit/UDP keeps", "keeps", unrelated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDisallowedRig(t, tc.udp)
			r.policy.p = r.oldPolicy
			op := r.interrupt(t, plan.RestartApp, "in reload_units")
			r.engine.Systemd.(*systemd.Fake).DaemonReloadFunc = func(context.Context) error {
				r.policy.p = tc.edited
				return nil
			}
			if state := r.reconcile(t, op); state != ops.Failed || r.active {
				t.Fatalf("restart ended %s, running %v", state, r.active)
			}
			r.deploy(t, r.newSpec)
		})
	}
}

// interruptForGood leaves the command to resolve. The policy disallows the app
// while reconcile looks at it.
func (r *disallowedRig) interruptForGood(t *testing.T, action plan.ChangeKind, moment string) ops.Operation {
	t.Helper()
	op := r.interrupt(t, action, moment)
	r.policy.p = r.lowered
	running := r.active
	if state := r.reconcile(t, op); state != ops.RecoveryRequired || r.active != running {
		t.Fatalf("disallowed app: %s ended %s, running %v", action, state, r.active)
	}
	r.policy.p = r.oldPolicy
	return op
}

// Other commands may have run since the interruption, so resolve only settles
// a restart or start, and only while the app runs.
func TestResolveOfARestartOrStartNeedsTheAppRunning(t *testing.T) {
	for _, tc := range []struct {
		action plan.ChangeKind
		moment string
	}{
		{plan.RestartApp, "before stop_unit"},
		{plan.RestartApp, "before reload_units"},
		{plan.RestartApp, "in start_unit"},
		{plan.StartApp, "before reload_units"},
	} {
		for _, udp := range []string{"none", "keeps"} {
			t.Run(strings.Join([]string{string(tc.action), tc.moment, "UDP " + udp}, "/"), func(t *testing.T) {
				r := newDisallowedRig(t, udp)
				r.policy.p = r.oldPolicy
				if tc.action == plan.StartApp {
					r.manage(t, plan.StopApp, false)
				}
				op := r.interruptForGood(t, tc.action, tc.moment)
				if !r.active {
					r.manage(t, plan.StopApp, false)
					if noop := r.apply(t, r.plan(t, r.oldSpec)); noop.State != ops.Succeeded {
						t.Fatalf("unchanged deployment ended %s", noop.State)
					}
					if op = r.resolve(t, op); op.State != ops.RecoveryRequired || r.active {
						t.Fatalf("stopped app: resolve ended %s, running %v", op.State, r.active)
					}
					r.manage(t, plan.StartApp, true)
				}
				if op = r.resolve(t, op); op.State != ops.Succeeded || !r.active {
					t.Fatalf("running app: resolve ended %s, running %v", op.State, r.active)
				}
				r.deploy(t, r.oldSpec+"[health]\npath = \"/second\"\n")
			})
		}
	}
}

// Resolving a stop closes its receipt and leaves the app alone, whatever the
// policy says by then. Only then can a running UDP app be stopped again.
func TestResolveOfAStopOnlyClosesIt(t *testing.T) {
	for _, moment := range []string{"before stop_unit", "in stop_unit", "after stop_unit"} {
		for _, udp := range []string{"none", "keeps"} {
			t.Run(moment+"/UDP "+udp, func(t *testing.T) {
				r := newDisallowedRig(t, udp)
				r.policy.p = r.oldPolicy
				op := r.interruptForGood(t, plan.StopApp, moment)
				if !r.active {
					r.manage(t, plan.StartApp, true)
				}
				r.policy.p = r.lowered
				if op = r.resolve(t, op); op.State != ops.Succeeded || !r.active {
					t.Fatalf("running app: resolve ended %s, running %v", op.State, r.active)
				}
				r.policy.p = r.oldPolicy
				r.manage(t, plan.StopApp, false)
				r.deploy(t, r.oldSpec+"[health]\npath = \"/second\"\n")
			})
		}
	}
}

// A receipt that ends at preflight does not show its command, its plan does.
func TestOperationNamesACommandInterruptedInPreflight(t *testing.T) {
	r := newDisallowedRig(t, "none")
	r.policy.p = r.oldPolicy
	for action, first := range map[plan.ChangeKind]string{plan.StopApp: "stop_unit", plan.RemoveApp: "withdraw_route"} {
		op := r.interrupt(t, action, "before "+first)
		if err := r.store.SetOperationState(t.Context(), op.ID, ops.RecoveryRequired); err != nil {
			t.Fatal(err)
		}
		if got := r.operation(t, op.ID).Lifecycle; got != action {
			t.Errorf("interrupted %s is reported as %q", action, got)
		}
	}
}
