//go:build linux

package host

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
)

// policyRig deploys with the real store, executor and policy check.
type policyRig struct {
	*deployRig
	health  *probedHealth
	manager *systemd.Fake
	starts  int
}

func newPolicyRig(t *testing.T) *policyRig {
	t.Helper()
	r := &policyRig{deployRig: newDeployRig(t)}
	r.policy.p = rollbackPolicy(t, "")
	r.health = newProbedHealth(r.policy)
	r.health.during = func() {}
	executor := r.runner.Executor.(Executor)
	executor.Engine.Health = r.health
	r.useEngine(executor.Engine)
	r.manager = executor.Engine.Systemd.(*systemd.Fake)
	start := r.manager.StartFunc
	r.manager.StartFunc = func(ctx context.Context, unit systemd.Unit) error { r.starts++; return start(ctx, unit) }
	return r
}

func TestResolveFinishesARollbackOnceThePolicyIsRestored(t *testing.T) {
	const update, explicit = "deployment", "brine rollback"
	for _, tc := range []struct {
		name, operation string
		// unknownStart loses the outcome of the restored release's start.
		unknownStart bool
		starts       int
	}{
		{name: "deployment", operation: update},
		{name: "explicit rollback", operation: explicit},
		{name: "start with an unknown outcome", operation: update, unknownStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPolicyRig(t)
			first := r.deploySecretRelease(t, "fixture-first")
			current := first
			edit := func() { r.policy.p = rollbackPolicy(t, unrelatedGrant("other")) }
			var accepted jobs.Accepted
			if tc.operation == explicit {
				r.spec += "[health]\npath = \"/second\"\n"
				current = r.deploySecretRelease(t, "fixture-second")
				planned := r.call(t, "rollback", dispatch.RollbackArgs{App: "hello", ReleaseID: first.ID}).Data.(apps.RollbackPlan)
				accepted = r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-rollback"}).Data.(jobs.Accepted)
				r.health.routed = editDuringProbe(onSuccess, edit)
			} else {
				good := r.spec
				r.spec += "[health]\npath = \"/bad\"\n"
				planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
				accepted = r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-second"}).Data.(jobs.Accepted)
				r.health.during = func() {
					if !tc.unknownStart {
						r.health.routed = editDuringProbe(onSuccess, edit)
						return
					}
					start := r.manager.StartFunc
					r.manager.StartFunc = func(ctx context.Context, unit systemd.Unit) error {
						r.manager.StartFunc = start
						err := start(ctx, unit)
						edit()
						return errors.Join(err, &localexec.Error{Kind: localexec.Timeout})
					}
				}
				r.spec = good
			}
			op := r.finish(t, accepted)
			if op.State != ops.RecoveryRequired || r.review(t) != result.Conflict {
				t.Fatalf("edited operation ended %s, review %q", op.State, r.review(t))
			}
			r.health.routed = nil
			if op = r.resolve(t, op); op.State != ops.RecoveryRequired || r.review(t) != result.Conflict {
				t.Fatalf("resolve under the edited policy ended %s, review %q", op.State, r.review(t))
			}

			starts, installs := r.starts, r.units.installs
			r.policy.p = rollbackPolicy(t, "")
			r.health.probes = nil
			op = r.resolve(t, op)
			if op.State != ops.RolledBack || r.review(t) != "" {
				t.Fatalf("resolve under the restored policy ended %s, review %q", op.State, r.review(t))
			}
			if r.starts != starts || r.units.installs != installs || len(r.health.probes) == 0 {
				t.Fatalf("resolve repeated effects: %d starts, %d installs, probes %v", r.starts-starts, r.units.installs-installs, r.health.probes)
			}
			head, err := r.store.CurrentRelease(t.Context(), "hello")
			if err != nil || head.ID != current.ID || !slices.Contains(currentHashes(current), r.units.hash) {
				t.Fatalf("restored %s with unit %s: %v", head.ID, r.units.hash, err)
			}
		})
	}
}

func currentHashes(release store.Release) []string {
	hashes := []string{}
	for _, unit := range release.Units {
		hashes = append(hashes, unit.Hash)
	}
	return hashes
}

// A first deployment has no release to go back to, so removing the candidate
// needs no health check and leaves nothing to resolve.
func TestFirstDeployReturnsToNoReleaseAfterAPolicyEdit(t *testing.T) {
	r := newPolicyRig(t)
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-first"}).Data.(jobs.Accepted)
	r.health.routed = editDuringProbe(onSuccess, func() { r.policy.p = rollbackPolicy(t, unrelatedGrant("other")) })
	op := r.finish(t, accepted)
	if _, err := r.store.CurrentRelease(t.Context(), "hello"); op.State != ops.RolledBack || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("first deployment ended %s, release %v", op.State, err)
	}
	active, err := r.manager.IsActiveFunc(t.Context(), systemd.Unit{})
	if err != nil || active || r.units.hash != "" || r.review(t) != "" {
		t.Fatalf("candidate left behind: active %v, unit %q, review %q, %v", active, r.units.hash, r.review(t), err)
	}
	r.health.routed = nil
	r.deploySecretRelease(t, "fixture-again")
}
