//go:build linux

package host

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/systemd"
)

func (r *disallowedRig) portRefused(t *testing.T, app string) bool {
	t.Helper()
	// The policy never grants one port twice, so a claim means a moved grant.
	approved := r.policy.p
	defer func() { r.policy.p = approved }()
	r.policy.p = grantedPolicy(t, memory, strings.NewReplacer(`"hello"`, `"`+app+`"`, "max = 4435", "max = 4433").Replace(udpGrant))
	text := strings.NewReplacer(`"hello"`, `"`+app+`"`, "hello.example.com", app+".example.com").Replace(r.oldSpec)
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: text}).Data.(dispatch.Planned)
	return slices.Contains(planned.Conflicts, plan.Diagnostic{Code: plan.UDPPortOwned, Field: "udp.endpoint"})
}

// A resolved receipt keeps its recovery_required state. The running app must
// still own its UDP port afterwards, and no other app may claim it meanwhile.
func TestUDPAppStaysManageableAfterAResolvedDeploy(t *testing.T) {
	r := newDisallowedRig(t, "keeps")
	r.policy.p = r.oldPolicy
	update := r.oldSpec + "[health]\npath = \"/second\"\n"

	r.useJournal(dyingJournal{r.store, "check_direct"})
	op := r.apply(t, r.plan(t, update))
	r.useJournal(r.store)
	manager := r.engine.Systemd.(*systemd.Fake)
	show := manager.ShowFunc
	manager.ShowFunc = func(context.Context, systemd.Unit) (systemd.Properties, error) {
		return systemd.Properties{}, errors.New("bus unavailable")
	}
	r.accept(t, "reconcile", dispatch.ReconcileArgs{})
	manager.ShowFunc = show
	if state := r.operation(t, op.ID).Operation.State; state != ops.RecoveryRequired || !r.active {
		t.Fatalf("interrupted deploy ended %s, running %v", state, r.active)
	}
	if !r.portRefused(t, "hello") || !r.portRefused(t, "other") {
		t.Fatal("unresolved deploy released the UDP port")
	}

	resolved := r.accept(t, "resolve", dispatch.ResolveArgs{OperationID: op.ID, IdempotencyKey: "resolve"})
	if resolved.State != ops.RolledBack || !r.active {
		t.Fatalf("resolve ended %s, running %v", resolved.State, r.active)
	}
	if !r.portRefused(t, "other") {
		t.Fatal("another app may claim the owned UDP port")
	}
	r.manage(t, plan.RestartApp, true)
	r.deploy(t, update)
}
