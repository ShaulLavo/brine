//go:build linux

package host

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

const (
	unedited  = "# as installed\n"
	otherEdit = "other = [\"other-token\"]\n"
	laterEdit = "later = [\"later-token\"]\n"
	udpGrant  = "\n[[udp_grants]]\napp = \"hello\"\nexposure = \"public\"\nbind_address = \"192.0.2.10\"\nclient_address = \"relay.example.test\"\nhost_ports = { min = 4433, max = 4435 }\n"
)

// editedPolicy is the operator policy with grants for apps other than hello.
func editedPolicy(t *testing.T, edit string) policy.Policy {
	t.Helper()
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	raw = bytes.Replace(raw, []byte("schema_version = 1\n"), []byte("schema_version = 1\ncaddy_port = 443\n"), 1)
	pol, err := policy.Parse(slices.Concat(raw, []byte("\n"+edit+udpGrant)))
	if err != nil {
		t.Fatal(err)
	}
	return pol
}

// gatedHealth runs the production policy comparison and replaces the HTTP probe
// that follows it. The /bad release is unhealthy.
type gatedHealth struct {
	gate policyHealth
	// failing runs as the /bad release fails, probing during any other probe.
	failing, probing func()
	probes           []string
}

func (h *gatedHealth) Check(ctx context.Context, d policy.Desired, port target.Port, routed bool) error {
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.gate.Check(ended, d, port, routed); !errors.Is(err, context.Canceled) {
		return err
	}
	if d.Health.Path == "/bad" {
		h.failing()
		return errors.New("candidate unhealthy")
	}
	h.probing()
	probe := "direct"
	if routed {
		probe = "routed"
	}
	h.probes = append(h.probes, probe)
	return nil
}

// newPolicyRig deploys with the real store, executor and policy comparison. A
// UDP app also gets the production inventory collector.
func newPolicyRig(t *testing.T, udp bool) (*deployRig, *gatedHealth) {
	t.Helper()
	var r *deployRig
	if udp {
		r = newUDPRuntime(t).deployRig
	} else {
		r = newDeployRig(t)
	}
	r.policy.p = editedPolicy(t, unedited)
	health := &gatedHealth{gate: policyHealth{r.policy}, failing: func() {}, probing: func() {}}
	executor := r.runner.Executor.(Executor)
	executor.Engine.Health = health
	r.runner.Executor = executor
	return r, health
}

func (r *deployRig) finishPlan(t *testing.T, planID, key string) (ops.State, error) {
	t.Helper()
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planID, IdempotencyKey: key}).Data.(jobs.Accepted)
	err := r.runner.Run(t.Context(), accepted.OperationID)
	return r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status).Operation.State, err
}

func TestAutomaticRollbackAfterPolicyEdits(t *testing.T) {
	for _, tc := range []struct {
		name string
		// before is the policy that the deployment is approved with. during
		// replaces it as the new release fails, probing as the old one is probed.
		before, during, probing string
	}{
		{name: "unedited", before: unedited},
		{name: "edited before", before: otherEdit},
		{name: "edited during", before: unedited, during: otherEdit},
		{name: "edited before and reverted during", before: otherEdit, during: unedited},
		{name: "edited during the restored release's check", before: otherEdit, probing: laterEdit},
	} {
		for _, udp := range []bool{false, true} {
			name := tc.name
			if udp {
				name += ", UDP"
			}
			t.Run(name, func(t *testing.T) {
				r, health := newPolicyRig(t, udp)
				healthy := r.spec
				first := r.deploySecretRelease(t, "fixture-first")
				r.policy.p = editedPolicy(t, tc.before)
				health.probes = nil
				health.failing = func() {
					r.editPolicy(t, tc.during)
					health.probing = func() { r.editPolicy(t, tc.probing) }
				}
				planned := r.call(t, "plan", dispatch.PlanArgs{Spec: healthy + "\n[health]\npath = \"/bad\"\n"}).Data.(dispatch.Planned)
				state, err := r.finishPlan(t, planned.PlanID, "fixture-second")
				if err == nil || state != ops.RolledBack || !slices.Equal(health.probes, []string{"direct", "routed"}) {
					t.Fatalf("deployment ended %s after probes %v: %v", state, health.probes, err)
				}
				head, err := r.store.CurrentRelease(t.Context(), "hello")
				if err != nil || head.ID != first.ID {
					t.Fatal("release head moved", head.ID, err)
				}
				health.probing = func() {}
				r.spec = healthy + "\n[health]\npath = \"/next\"\n"
				r.deploySecretRelease(t, "fixture-next")
			})
		}
	}
}

func (r *deployRig) editPolicy(t *testing.T, edit string) {
	t.Helper()
	if edit != "" {
		r.policy.p = editedPolicy(t, edit)
	}
}

func TestRollbackAppliesUnderTheCurrentPolicy(t *testing.T) {
	for _, edit := range []string{unedited, otherEdit} {
		for _, udp := range []bool{false, true} {
			name := "unedited"
			if edit != unedited {
				name = "edited"
			}
			if udp {
				name += ", UDP"
			}
			t.Run(name, func(t *testing.T) {
				r, _ := newPolicyRig(t, udp)
				first := r.deploySecretRelease(t, "fixture-first")
				r.spec += "\n[health]\npath = \"/second\"\n"
				r.deploySecretRelease(t, "fixture-second")
				r.policy.p = editedPolicy(t, edit)
				planned := r.call(t, "rollback", dispatch.RollbackArgs{App: "hello", ReleaseID: first.ID}).Data.(apps.RollbackPlan)
				if planned.Kind != plan.Update || len(planned.Conflicts) != 0 {
					t.Fatalf("rollback plan %+v", planned)
				}
				state, err := r.finishPlan(t, planned.PlanID, "fixture-rollback")
				if err != nil || state != ops.Succeeded {
					t.Fatalf("rollback ended %s: %v", state, err)
				}
				head, err := r.store.CurrentRelease(t.Context(), "hello")
				if err != nil || head.PlanID != planned.PlanID || head.Image.Digest != first.Image.Digest || head.HostPort != first.HostPort {
					t.Fatalf("rollback committed %+v, want the evidence of %+v: %v", head, first, err)
				}
			})
		}
	}
}

func TestRollbackToAReleaseThePolicyNoLongerAllowsIsRefusedAtPlanning(t *testing.T) {
	r, _ := newPolicyRig(t, false)
	first := r.deploySecretRelease(t, "fixture-first")
	r.spec = strings.Replace(r.spec, "hello.example.com", "other.example.net", 1)
	second := r.deploySecretRelease(t, "fixture-second")
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	if r.policy.p, err = policy.Parse(bytes.Replace(raw, []byte(`"*.Example.com", `), nil, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.tryCall(t, "rollback", dispatch.RollbackArgs{App: "hello", ReleaseID: first.ID}); !result.HasCode(err, result.PolicyRefused) {
		t.Fatalf("rollback to a revoked domain = %v, want %s", err, result.PolicyRefused)
	}
	if head, err := r.store.CurrentRelease(t.Context(), "hello"); err != nil || head.ID != second.ID {
		t.Fatal("release head moved", head.ID, err)
	}
}
