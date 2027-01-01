//go:build linux

package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

var errWorkerDied = errors.New("worker died")

// dyingJournal ends the worker right before it records an intent.
type dyingJournal struct {
	*store.Store
	before string
}

func (j dyingJournal) AppendEvent(ctx context.Context, id string, e ops.Event) (uint64, error) {
	var step ops.StepPayload
	if e.Kind == "step" && json.Unmarshal(e.Payload, &step) == nil && step.Step == j.before && step.Outcome == "intent" {
		panic(errWorkerDied)
	}
	return j.Store.AppendEvent(ctx, id, e)
}

// liveUDP proves a listener only while the installed unit runs with that port.
type liveUDP struct{ h *udpRuntime }

func (l liveUDP) UDPReady(_ context.Context, _, _ string, a plan.UDPAllocation, _ []target.Unit) error {
	if !l.h.active || l.h.udpPort() != fmt.Sprint(a.Endpoint.HostPort) {
		return errors.New("no UDP listener")
	}
	return nil
}
func (l liveUDP) UDPAbsent(_ context.Context, _ string, e plan.UDPEndpoint) error {
	if l.h.active && l.h.udpPort() == fmt.Sprint(e.HostPort) {
		return errors.New("UDP listener still present")
	}
	return nil
}

const (
	disallowedUDP = "\n[udp]\ncontainer_port = 7777\nexposure = \"public\"\n"
	memory        = "memory_mb = 512"
	lowMemory     = "memory_mb = 256"
)

// disallowedRig holds an app whose release a lower memory ceiling disallows.
type disallowedRig struct {
	*udpRuntime
	engine             apply.Executor
	health             *badRelease
	oldSpec, newSpec   string
	oldPolicy, lowered policy.Policy
	committed          ops.Release
	keys               int
}

func disallowedPolicy(t *testing.T, ceiling, grantPorts string) policy.Policy {
	t.Helper()
	if grantPorts == "" {
		return grantedPolicy(t, ceiling, "")
	}
	return grantedPolicy(t, ceiling, strings.Replace(udpGrant, "min = 4433", "min = "+grantPorts, 1))
}

func grantedPolicy(t *testing.T, ceiling, grant string) policy.Policy {
	t.Helper()
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	raw = bytes.Replace(raw, []byte("schema_version = 1\n"), []byte("schema_version = 1\ncaddy_port = 443\n"), 1)
	raw = bytes.Replace(raw, []byte(memory), []byte(ceiling), 1)
	p, err := policy.Parse(append(raw, grant...))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// newDisallowedRig deploys an app and then lowers the ceiling. The update that
// the new policy allows changes the UDP port as the name says.
func newDisallowedRig(t *testing.T, udp string) *disallowedRig {
	t.Helper()
	r := &disallowedRig{udpRuntime: newUDPRuntime(t)}
	base := strings.TrimSuffix(r.spec, disallowedUDP) + "\n[resources]\npids_limit = 128\n"
	oldUDP, newUDP, newPorts := disallowedUDP, disallowedUDP, "4433"
	switch udp {
	case "none":
		oldUDP, newUDP = "", ""
	case "adds":
		oldUDP = ""
	case "drops":
		newUDP, newPorts = "", ""
	case "moves":
		newPorts = "4434"
	}
	r.oldSpec, r.newSpec = base+memory+"\n"+oldUDP, base+lowMemory+"\n"+newUDP
	r.oldPolicy, r.lowered = disallowedPolicy(t, memory, "4433"), disallowedPolicy(t, lowMemory, newPorts)
	r.engine = r.runner.Executor.(Executor).Engine
	r.engine.UDPChecks = udpProof{store: r.store, inventory: liveUDP{r.udpRuntime}}
	r.health = &badRelease{gatedHealth{gate: policyHealth{r.policy}, failing: func() {}, probing: func() {}}, false}
	r.engine.Health = r.health
	r.useJournal(r.store)
	r.policy.p = r.oldPolicy
	r.deploy(t, r.oldSpec)
	var err error
	if r.committed, err = r.store.CurrentRelease(t.Context(), "hello"); err != nil {
		t.Fatal(err)
	}
	r.policy.p = r.lowered
	return r
}

func (r *disallowedRig) useJournal(journal apply.Journal) {
	engine := r.engine
	engine.Journal = journal
	reconciler := newReconciler(r.service, engine, engine.Systemd)
	r.runner.Executor = Executor{Service: r.service, Engine: engine}
	r.runner.Reconciler = runnerReconciler{reconciler}
	r.runner.Recovery = recoveryJob(reconciler)
	r.server.Reconciler = reconciler
}

// accept runs one accepted request. A dying worker leaves it unfinished.
func (r *disallowedRig) accept(t *testing.T, op string, args any) ops.Operation {
	t.Helper()
	id := r.call(t, op, args).Data.(jobs.Accepted).OperationID
	func() {
		defer func() {
			died := recover()
			if err, ok := died.(error); died != nil && (!ok || !errors.Is(err, errWorkerDied)) {
				panic(died)
			}
		}()
		_ = r.runner.Run(t.Context(), id)
	}()
	return r.operation(t, id).Operation
}

func (r *disallowedRig) operation(t *testing.T, id string) jobs.Status {
	t.Helper()
	return r.call(t, "operation", dispatch.OperationArgs{OperationID: id}).Data.(jobs.Status)
}

func (r *disallowedRig) apply(t *testing.T, planID string) ops.Operation {
	t.Helper()
	r.keys++
	return r.accept(t, "apply", dispatch.ApplyArgs{PlanID: planID, IdempotencyKey: fmt.Sprintf("fixture-%d", r.keys)})
}

func (r *disallowedRig) plan(t *testing.T, text string) string {
	t.Helper()
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: text}).Data.(dispatch.Planned)
	if len(planned.Conflicts) != 0 {
		t.Fatalf("plan conflicts: %+v", planned.Conflicts)
	}
	return planned.PlanID
}

// deploy reviews the spec like brine deploy, then plans and applies it.
func (r *disallowedRig) deploy(t *testing.T, text string) {
	t.Helper()
	app, err := spec.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.service.DeploymentState(t.Context(), app); err != nil {
		t.Fatalf("deployment review: %v", err)
	}
	if op := r.apply(t, r.plan(t, text)); op.State != ops.Succeeded || !r.active {
		t.Fatalf("deployment ended %s, running %v", op.State, r.active)
	}
}

func (r *disallowedRig) manage(t *testing.T, action plan.ChangeKind, running bool) {
	t.Helper()
	if op := r.apply(t, r.lifecycle(t, action).PlanID); op.State != ops.Succeeded || r.active != running {
		t.Fatalf("%s ended %s, running %v", action, op.State, r.active)
	}
}

func leftStopped(events []ops.Event) bool {
	return slices.ContainsFunc(events, func(event ops.Event) bool {
		var step ops.StepPayload
		return event.Kind == "step" && json.Unmarshal(event.Payload, &step) == nil && step == ops.StepPayload{Step: "rollback_start", Outcome: "failed", Code: "effect_refused"}
	})
}

// A rollback that may not start the old release still settles, so the app stays
// manageable with and without a UDP port.
func TestAppLeftStoppedByARollbackStaysManageable(t *testing.T) {
	failed := map[string]func(*testing.T, *disallowedRig, string) ops.Operation{
		"was stopped": func(t *testing.T, r *disallowedRig, update string) ops.Operation {
			r.active = false
			r.sync()
			return r.apply(t, r.plan(t, update))
		},
		"was stopped, update published": func(t *testing.T, r *disallowedRig, update string) ops.Operation {
			r.health.routed = true
			r.active = false
			r.sync()
			return r.apply(t, r.plan(t, update))
		},
		"killed after the stop": func(t *testing.T, r *disallowedRig, update string) ops.Operation {
			r.useJournal(dyingJournal{r.store, "install_unit"})
			op := r.apply(t, r.plan(t, update))
			if r.active || op.State.IsTerminal() {
				t.Fatalf("worker died in %s, running %v", op.State, r.active)
			}
			r.useJournal(r.store)
			r.accept(t, "reconcile", dispatch.ReconcileArgs{})
			return r.operation(t, op.ID).Operation
		},
		"killed after the refused start": func(t *testing.T, r *disallowedRig, update string) ops.Operation {
			r.active = false
			r.sync()
			r.useJournal(dyingJournal{r.store, "rollback_udp_check"})
			op := r.apply(t, r.plan(t, update))
			r.useJournal(r.store)
			r.accept(t, "reconcile", dispatch.ReconcileArgs{})
			return r.operation(t, op.ID).Operation
		},
	}
	next := map[string]func(*testing.T, *disallowedRig){
		"deploy an allowed version": func(t *testing.T, r *disallowedRig) {
			r.deploy(t, r.newSpec)
			r.deploy(t, r.newSpec+"[health]\npath = \"/second\"\n")
		},
		"allow it again": func(t *testing.T, r *disallowedRig) {
			r.policy.p = r.oldPolicy
			r.manage(t, plan.StartApp, true)
			r.deploy(t, r.oldSpec+"[health]\npath = \"/second\"\n")
		},
		"remove": func(*testing.T, *disallowedRig) {},
	}
	for _, udp := range []string{"none", "keeps", "moves", "adds", "drops"} {
		for how, fail := range failed {
			for then, follow := range next {
				t.Run(strings.Join([]string{"UDP " + udp, how, then}, "/"), func(t *testing.T) {
					r := newDisallowedRig(t, udp)
					op := fail(t, r, r.newSpec+"[health]\npath = \"/bad\"\n")
					if op.State != ops.RolledBack || r.active || !leftStopped(r.operation(t, op.ID).Events) {
						t.Fatalf("failed update ended %s, running %v", op.State, r.active)
					}
					head, err := r.store.CurrentRelease(t.Context(), "hello")
					if err != nil || head.ID != r.committed.ID || (udpRuntimeUnits{r.udpRuntime}).current() != head.Units[0].Hash {
						t.Fatalf("old release not restored: %v", err)
					}
					follow(t, r)
					if then != "remove" {
						r.manage(t, plan.RestartApp, true)
						r.manage(t, plan.StopApp, false)
					}
					r.manage(t, plan.RemoveApp, false)
				})
			}
		}
	}
}

// The policy also disallows a release whose UDP port the grant no longer covers.
func TestFailedUpdateOfAnAppWhoseUDPPortMayNoLongerBeGranted(t *testing.T) {
	for name, tc := range map[string]struct {
		grantFrom        string
		running, started bool
	}{
		"stopped, port revoked": {grantFrom: "4434"},
		"running, port revoked": {grantFrom: "4434", running: true, started: true},
		"stopped, port granted": {grantFrom: "4433", started: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDisallowedRig(t, "keeps")
			r.policy.p = disallowedPolicy(t, memory, tc.grantFrom)
			r.active = tc.running
			r.sync()
			op := r.apply(t, r.plan(t, r.newSpec+"[health]\npath = \"/bad\"\n"))
			if op.State != ops.RolledBack || r.active != tc.started || leftStopped(r.operation(t, op.ID).Events) == tc.started {
				t.Fatalf("failed update ended %s, running %v", op.State, r.active)
			}
			if port := r.udpPort(); port != "4433" {
				t.Fatalf("restored UDP port %s", port)
			}
			r.deploy(t, r.newSpec)
		})
	}
}
