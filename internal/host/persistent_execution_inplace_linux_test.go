//go:build linux

package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/replicapermits"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

// A lost terminal-state acknowledgement leaves the real original operation
// Preparing, so native in-place recovery, not a resolver, owns its continuation.
type persistentLostTerminalJournal struct{ *store.Store }

func (j persistentLostTerminalJournal) SetOperationState(ctx context.Context, id string, state ops.State) error {
	if state == ops.RecoveryRequired {
		return errors.New("scripted lost terminal acknowledgement")
	}
	return j.Store.SetOperationState(ctx, id, state)
}

type persistentProbeCounts struct{ roots, mappings int }
type persistentObservedResume struct {
	DataPreparation
	before func(context.Context, data.PersistentExecution, plan.Plan, policy.Desired) error
}

func (p persistentObservedResume) ResumeReplicaRevision(ctx context.Context, e data.PersistentExecution, planned plan.Plan, d policy.Desired) error {
	if p.before != nil {
		if err := p.before(ctx, e, planned, d); err != nil {
			return err
		}
	}
	return p.DataPreparation.ResumeReplicaRevision(ctx, e, planned, d)
}

func inplaceCadencePlan(t *testing.T, r *sqlitePrepRig) (plan.Plan, policy.Desired, apply.Facts) {
	t.Helper()
	previous, err := r.state.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	_, d, err := r.state.LoadPlan(t.Context(), previous.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	d.Databases[0].SyncInterval = 2 * time.Minute
	raw, err := os.ReadFile("../target/testdata/ready-arm64.json")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := target.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := r.state.Generation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Generation = target.Known(generation)
	state, err := r.state.LoadBrineState(t.Context(), snapshot.Identity, generation)
	if err != nil || len(state.Releases) != 1 {
		t.Fatal("committed fixture release", err)
	}
	sqliteStorageReleasedSnapshot(&snapshot, state.Releases[0], d)
	persistent, err := (DataFacts{Store: r.state, StateRoot: r.root}).Collect(t.Context(), d)
	if err != nil || persistent.Status != target.KnownStatus {
		t.Fatal("read-only persistent facts", err, persistent.Status)
	}
	snapshot.PersistentData = &persistent
	input := plan.Input{Desired: d, Snapshot: snapshot, Image: previous.Image, State: state}
	p, err := plan.Build(input)
	if err != nil || p.Kind != plan.Update || p.Lifecycle != plan.ReviseReplica {
		t.Fatal("real cadence plan", p.Conflicts, p.Lifecycle, err)
	}
	if _, err = r.state.SavePlan(t.Context(), p, d); err != nil {
		t.Fatal(err)
	}
	facts := apply.Facts{Input: input, Routing: caddy.State{Generation: previous.CaddyGeneration, Files: map[string]string{previous.CaddyFile.Name: previous.CaddyFile.Hash}}}
	return p, d, facts
}

func inplacePreparation(t *testing.T, r *sqlitePrepRig, services *preparedServices, counts *persistentProbeCounts, runner *preparationPullRunner) DataPreparation {
	t.Helper()
	allocation, err := r.state.ReadPreparationEvidence(t.Context(), r.database.DatabaseID)
	if err != nil || allocation == nil || allocation.MappingProof == nil {
		t.Fatal(err)
	}
	manager := &systemd.Fake{JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil }, DaemonReloadFunc: func(context.Context) error { return nil }, ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
		if services.active {
			return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
		}
		return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
	}}
	return DataPreparation{State: r.state, StateRoot: r.root, Home: r.home, Runner: runner, Services: services, Units: manager, Permits: replicapermits.StorePermits{State: r.state, Configs: replication.DiskConfigs{}}, Publisher: replication.ArtifactPublisher{StateRoot: r.root, UnitRoot: filepath.Join(r.home, ".config/systemd/user")}, ProbeRoot: func(ctx context.Context, path string) (data.RootEvidence, error) {
		counts.roots++
		return data.ProbeRoot(ctx, path)
	}, ProbeMapping: func(context.Context, localexec.Runner, data.RootEvidence, data.RuntimeIdentity) (data.MappingEvidence, error) {
		counts.mappings++
		return *allocation.MappingProof, nil
	}}
}

func TestPersistentExecutionOriginalInPlaceRecoverKeepsFirstIntent(t *testing.T) {
	r := newSQLitePrepRig(t, []string{"v1"}, "v1")
	p, d, facts := inplaceCadencePlan(t, r)
	op, _, err := r.state.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, "fixture", "original-in-place")
	if err != nil {
		t.Fatal(err)
	}
	services := &preparedServices{active: true, unknownStop: true}
	counts := &persistentProbeCounts{}
	runner := &preparationPullRunner{}
	preparation := inplacePreparation(t, r, services, counts, runner)
	engine := apply.Executor{Journal: persistentLostTerminalJournal{r.state}, Plans: r.state, Releases: releases{r.state}, Facts: fixedFacts{facts}, PersistentData: preparation}
	if err = engine.Run(t.Context(), op.ID, p, d); err == nil {
		t.Fatal("unknown stop and lost terminal acknowledgement not driven")
	}
	op, err = r.state.GetOperation(t.Context(), op.ID)
	if err != nil || op.State != ops.Preparing {
		t.Fatal("original no longer available for native in-place recovery", op.State, err)
	}
	e := data.PersistentExecution{ExecutingOperationID: op.ID, SourceOperationID: op.ID}
	first, err := r.state.ReadPersistentPreparationBasis(t.Context(), e, p, d)
	if err != nil || first.ProducerOperationID() != op.ID || first.RequiresCursorContinuation() {
		t.Fatal("first owned preparation", first, err)
	}
	_, bindings, err := preparation.expected(t.Context(), p, d)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := r.state.ReadReplicaRevision(t.Context(), revisionID(op.ID, bindings[0]))
	if err != nil || cursor.Stage != data.RotationStopIssued {
		t.Fatal("real interrupted cursor", err)
	}
	services.unknownStop, services.active = false, false
	var observed bool
	engine.Journal = r.state
	engine.PersistentData = persistentObservedResume{DataPreparation: preparation, before: func(ctx context.Context, actual data.PersistentExecution, planned plan.Plan, wanted policy.Desired) error {
		b, readErr := r.state.ReadPersistentPreparationBasis(ctx, actual, planned, wanted)
		if readErr != nil || actual != e || !b.RequiresCursorContinuation() || b.ProducerOperationID() != op.ID || b.IntentSequence() != first.IntentSequence() || b.IntentSHA256() != first.IntentSHA256() {
			return errors.Join(data.ErrInvalid, readErr)
		}
		fresh, freshErr := r.state.SQLiteRootQualificationProducer(ctx, actual, planned, wanted)
		if freshErr == nil || fresh {
			return data.ErrInvalid
		}
		observed = true
		return nil
	}}
	events, err := r.state.EventsAfter(t.Context(), op.ID, 0, 1024)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := engine.InspectRecovery(t.Context(), op, p, d, events)
	if err != nil || recovery.Action != apply.ResumeForward {
		t.Fatal("original recovery inspection", recovery.Action, err)
	}
	if err = engine.Recover(t.Context(), recovery); err != nil {
		t.Fatal("actual Recover/step cursor continuation", err)
	}
	after, err := r.state.ReadReplicaRevision(t.Context(), cursor.ID)
	if err != nil || !observed || after.Stage != data.RotationActive || after.Before != cursor.Before || after.After != cursor.After {
		t.Fatal("cursor identity or second owned intent lost", err)
	}
	final, err := r.state.GetOperation(t.Context(), op.ID)
	if err != nil || final.State != ops.Succeeded || counts.roots != 1 || counts.mappings != 1 || runner.calls != 0 || services.stops != 1 || services.starts != 1 {
		t.Fatal("in-place recovery repeated ordinary effects", final.State, *counts, runner.calls, services.stops, services.starts, err)
	}
	recorded, err := r.state.EventsAfter(t.Context(), op.ID, 0, 1024)
	if err != nil {
		t.Fatal(err)
	}
	intents := 0
	for _, event := range recorded {
		var step ops.StepPayload
		if event.Kind == "step" && json.Unmarshal(event.Payload, &step) == nil && step.Step == "prepare_data" && step.Outcome == "intent" {
			intents++
		}
	}
	if intents != 2 {
		t.Fatal("Recover/step did not issue exactly the second owned intent", intents)
	}

	if _, err = r.state.ReadSQLiteRootQualification(t.Context(), op.ID, r.database.DatabaseID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("cursor continuation minted qualification", err)
	}
}
