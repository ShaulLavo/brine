//go:build linux

package host

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/store"
)

func persistentHostSource(t *testing.T, s *store.Store, p plan.Plan) ops.Operation {
	t.Helper()
	o, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, "fixture", "untouched-original")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetOperationState(t.Context(), o.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	return o
}
func persistentHostResolver(t *testing.T, s *store.Store, p plan.Plan, parent ops.Operation, label string) ops.Operation {
	t.Helper()
	r, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: parent.ID}, "fixture", label)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPersistentExecutionHostCursorKeepsResolverProducer(t *testing.T) {
	t.Run("pure", testPersistentHostResolverCursor)
	t.Run("mixed", testPersistentHostResolverCursor)
}
func testPersistentHostResolverCursor(t *testing.T) {
	f := activePreparationFixture(t)
	if t.Name()[len(t.Name())-5:] == "mixed" {
		f.planned.Lifecycle = ""
	}
	f.desired.Databases[0].SyncInterval = 2 * time.Minute
	persistentHostPlan(t, f.preparation.State, &f.planned, f.desired)
	o := persistentHostSource(t, f.preparation.State, f.planned)
	r := persistentHostResolver(t, f.preparation.State, f.planned, o, "first-resolver")
	persistentHostIntent(t, f.preparation.State, r.ID)
	execution := data.PersistentExecution{ExecutingOperationID: r.ID, SourceOperationID: o.ID}
	f.services.unknownStop = true
	if err := f.preparation.PreparePersistent(t.Context(), execution, f.planned, f.desired); !errors.Is(err, replication.ErrRestartUnknown) {
		t.Fatal("missing unknown stop", err)
	}
	_, bindings, err := f.preparation.expected(t.Context(), f.planned, f.desired)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := f.preparation.State.ReadReplicaRevision(t.Context(), revisionID(r.ID, bindings[0]))
	if err != nil || cursor.Stage != data.RotationStopIssued {
		t.Fatal("fresh cursor did not use actual R", err)
	}
	if _, err = f.preparation.State.ReadReplicaRevision(t.Context(), revisionID(o.ID, bindings[0])); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("founding deploy acquired resolver cursor", err)
	}
	if err = f.preparation.State.SetOperationState(t.Context(), r.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	r2 := persistentHostResolver(t, f.preparation.State, f.planned, r, "second-resolver")
	execution.ExecutingOperationID = r2.ID
	f.preparation.Runner = nil
	f.preparation.ProbeRoot = func(context.Context, string) (data.RootEvidence, error) {
		t.Fatal("inspection probed root")
		return data.RootEvidence{}, data.ErrInvalid
	}
	f.preparation.ProbeMapping = func(context.Context, localexec.Runner, data.RootEvidence, data.RuntimeIdentity) (data.MappingEvidence, error) {
		t.Fatal("inspection probed container")
		return data.MappingEvidence{}, data.ErrInvalid
	}
	ready, err := f.preparation.InspectReplicaRevision(t.Context(), execution, f.planned, f.desired)
	if err != nil || ready {
		t.Fatal("unsettled stop resumed", ready, err)
	}
	f.services.unknownStop, f.services.active = false, false
	ready, err = f.preparation.InspectReplicaRevision(t.Context(), execution, f.planned, f.desired)
	if err != nil || !ready {
		t.Fatal("queued actual R2 failed read-only cursor inspection", ready, err)
	}
	if err = f.preparation.ResumeReplicaRevision(t.Context(), execution, f.planned, f.desired); err != nil {
		t.Fatal(err)
	}
	if f.services.stops != 1 || f.services.starts != 2 {
		t.Fatal("cursor repeated restart", f.services.stops, f.services.starts)
	}
	final, err := f.preparation.State.ReadReplicaRevision(t.Context(), cursor.ID)
	if err != nil || final.Stage != data.RotationActive || final.Before != cursor.Before || final.After != cursor.After {
		t.Fatal("cursor ownership or artifacts changed", err)
	}
}

func TestPersistentExecutionHostUnknownWithoutCursorNeverProbes(t *testing.T) {
	f := activePreparationFixture(t)
	f.desired.Databases[0].SyncInterval = 2 * time.Minute
	persistentHostPlan(t, f.preparation.State, &f.planned, f.desired)
	o := persistentHostSource(t, f.preparation.State, f.planned)
	r := persistentHostResolver(t, f.preparation.State, f.planned, o, "unknown-producer")
	persistentHostIntent(t, f.preparation.State, r.ID)
	if _, err := f.preparation.State.AppendEvent(t.Context(), r.ID, ops.Event{Kind: "step", Payload: []byte(`{"step":"prepare_data","outcome":"unknown"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := f.preparation.State.SetOperationState(t.Context(), r.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	r2 := persistentHostResolver(t, f.preparation.State, f.planned, r, "unknown-inspector")
	f.preparation.Runner = nil
	f.preparation.ProbeRoot = func(context.Context, string) (data.RootEvidence, error) {
		t.Fatal("unknown attempt replayed root probe")
		return data.RootEvidence{}, data.ErrInvalid
	}
	f.preparation.ProbeMapping = func(context.Context, localexec.Runner, data.RootEvidence, data.RuntimeIdentity) (data.MappingEvidence, error) {
		t.Fatal("unknown attempt replayed mapping")
		return data.MappingEvidence{}, data.ErrInvalid
	}
	execution := data.PersistentExecution{ExecutingOperationID: r2.ID, SourceOperationID: o.ID}
	if err := f.preparation.PreparePersistent(t.Context(), execution, f.planned, f.desired); err == nil {
		t.Fatal("missing row became replay authority")
	}
	if ready, err := f.preparation.PersistentPrepared(t.Context(), execution, f.planned, f.desired); err == nil && ready {
		t.Fatal("unproved unknown marked prepared")
	}
	if f.services.stops != 0 || f.services.starts != 1 {
		t.Fatal("unknown preparation changed replica")
	}
}

func TestPersistentExecutionStatelessHasNoEffects(t *testing.T) {
	p := DataPreparation{}
	d := policy.Desired{SchemaVersion: 1}
	e := data.PersistentExecution{ExecutingOperationID: "stateless", SourceOperationID: "stateless"}
	if err := p.PreparePersistent(t.Context(), e, plan.Plan{}, d); err != nil {
		t.Fatal(err)
	}
	if ready, err := p.PersistentPrepared(t.Context(), e, plan.Plan{}, d); err != nil || !ready {
		t.Fatal(ready, err)
	}
	if err := p.PreparePersistent(t.Context(), data.PersistentExecution{}, plan.Plan{}, d); err == nil {
		t.Fatal("zero execution treated as ordinary")
	}
}

func TestPersistentExecutionHostCrossedRootRefusesBeforeProbes(t *testing.T) {
	f := newPreparationFixture(t)
	f.planned.DataMounts[0].Database.Root = data.PersistentRoot(t.TempDir())
	e := persistentHostExecution(t, f.preparation.State, &f.planned, f.desired, "crossed-root")
	f.preparation.ProbeRoot = func(context.Context, string) (data.RootEvidence, error) {
		t.Fatal("crossed root was probed")
		return data.RootEvidence{}, data.ErrInvalid
	}
	f.preparation.ProbeMapping = func(context.Context, localexec.Runner, data.RootEvidence, data.RuntimeIdentity) (data.MappingEvidence, error) {
		t.Fatal("crossed mapping was probed")
		return data.MappingEvidence{}, data.ErrInvalid
	}
	if err := f.preparation.PreparePersistent(t.Context(), e, f.planned, f.desired); err == nil {
		t.Fatal("crossed root accepted")
	}
}
