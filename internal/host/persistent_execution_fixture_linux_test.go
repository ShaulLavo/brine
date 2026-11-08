//go:build linux

package host

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/store"
)

// Older artifact fixtures supplied only mounts and credentials. Give those
// fixtures a saved canonical plan and a real owned preparation intent too.
func persistentHostExecution(t *testing.T, s *store.Store, p *plan.Plan, d policy.Desired, label string) data.PersistentExecution {
	t.Helper()
	persistentHostPlan(t, s, p, d)

	op, reused, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, "fixture", label+"/"+p.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if !reused {
		persistentHostIntent(t, s, op.ID)
	}
	return data.PersistentExecution{ExecutingOperationID: op.ID, SourceOperationID: op.ID}
}

func persistentHostIntent(t *testing.T, s *store.Store, id string) {
	t.Helper()
	for _, state := range []ops.State{ops.Preflight, ops.Preparing} {
		if err := s.SetOperationState(t.Context(), id, state); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AppendEvent(t.Context(), id, ops.Event{Kind: "step", Payload: []byte(`{"step":"prepare_data","outcome":"intent"}`)}); err != nil {
		t.Fatal(err)
	}
}

func persistentHostPlan(t *testing.T, s *store.Store, p *plan.Plan, d policy.Desired) {
	t.Helper()

	p.SchemaVersion, p.App, p.PolicyHash, p.PolicyVersion = plan.SchemaVersion, string(d.Name), d.PolicyHash, d.PolicyVersion
	p.Runtime = d.Runtime
	if p.Kind == "" {
		p.Kind = plan.Create
	}
	raw, err := d.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	p.DesiredHash = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	p.Hash = ""
	raw, err = p.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	p.Hash = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	if _, err = s.SavePlan(t.Context(), *p, d); err != nil {
		t.Fatal(err)
	}
}
