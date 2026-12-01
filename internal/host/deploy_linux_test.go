//go:build linux

package host

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestDeploymentStateDistinguishesUnallocatedAndPreparedWithoutMutation(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	ctx := t.Context()
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	state, err := r.service.DeploymentState(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Databases) != 1 || state.Databases[0].Prepared || state.Databases[0].Initialized || state.Databases[0].Credentials {
		t.Fatal("unallocated reported ready", state)
	}
	firstHash := state.ReviewHash
	preparation := r.call(t, "data_prepare_plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: preparation.PlanID, IdempotencyKey: "state-fixture"})
	if err = r.runner.Run(ctx, accepted.Data.(jobs.Accepted).OperationID); err != nil {
		t.Fatal(err)
	}
	state, err = r.service.DeploymentState(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	if state.ReviewHash != firstHash || !state.Databases[0].Prepared || state.Databases[0].Initialized || state.Databases[0].Credentials {
		t.Fatal("wrong prepared state", state)
	}
}

func TestDeploymentStatePreservesReviewHashForUDPAppWithPreSetSecret(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	ctx := t.Context()
	appBase, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.ReplaceAll(string(raw), "Registry.Example.com:5000", "ghcr.io"))
	raw = []byte(strings.ReplaceAll(string(raw), `persistent_roots = ["/srv/brine/data"]`, fmt.Sprintf("persistent_roots = [%q]", appBase.Databases[0].PersistentRoot)))
	raw = append(raw, []byte(`
[[backup_destinations]]
reference="primary"
endpoint="https://storage.example"
region="region-1"
bucket="backups"
base_prefix="brine"
credential_ref="primary"

[[udp_grants]]
app = "hello"
exposure = "public"
bind_address = "192.0.2.10"
client_address = "relay.example.test"
host_ports = { min = 4433, max = 4435 }
`)...)
	r.policy.p, err = policy.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	r.inventory.snapshot.LocalAddresses = target.Known([]string{"192.0.2.10"})
	r.spec += "\n[udp]\ncontainer_port = 4433\nexposure = \"public\"\n"
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	founded := completeSecretSetForTest(t, r, "preset-secret")
	beforeBrine, err := r.store.LoadBrineState(ctx, r.inventory.snapshot.Identity, 0)
	if err != nil {
		t.Fatal(err)
	}
	if beforeBrine.UDP == nil || len(beforeBrine.UDP.Incarnations) != 1 || beforeBrine.UDP.Incarnations[0].ID != string(founded) || len(beforeBrine.DataIncarnations) != 0 {
		t.Fatalf("expected secret-founded incarnation before database reservation: udp=%+v data=%+v", beforeBrine.UDP, beforeBrine.DataIncarnations)
	}
	before, err := r.service.DeploymentState(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Databases) != 1 || before.Databases[0].Prepared {
		t.Fatalf("unexpected pre-preparation state: %+v", before)
	}
	preparation := r.call(t, "data_prepare_plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	if preparation.Kind != "create" || len(preparation.Conflicts) != 0 {
		t.Fatalf("unexpected preparation plan: %+v", preparation)
	}
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: preparation.PlanID, IdempotencyKey: "udp-secret-prepare"}).Data.(jobs.Accepted)
	if err = r.runner.Run(ctx, accepted.OperationID); err != nil {
		events, _ := r.store.EventsAfter(ctx, accepted.OperationID, 0, 20)
		t.Fatalf("runner failed: %v events=%+v", err, events)
	}
	afterBrine, err := r.store.LoadBrineState(ctx, r.inventory.snapshot.Identity, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterBrine.DataIncarnations) != 1 || afterBrine.DataIncarnations[0].ID != beforeBrine.UDP.Incarnations[0].ID {
		t.Fatalf("expected same incarnation after database reservation: before=%+v after=%+v", beforeBrine.UDP.Incarnations, afterBrine.DataIncarnations)
	}
	after, err := r.service.DeploymentState(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	if after.ReviewHash != before.ReviewHash || !after.Databases[0].Prepared {
		t.Fatalf("database reservation invalidated UDP review hash: before=%s after=%+v", before.ReviewHash, after)
	}
	checked, err := r.service.DeploymentCheckpoint(ctx, app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: preparation.PlanID, Step: "preparation"})
	if err != nil || checked.ReviewHash != before.ReviewHash {
		t.Fatalf("checkpoint invalidated UDP review hash: before=%s checked=%+v err=%v", before.ReviewHash, checked, err)
	}
}

func TestInitializationCandidateRetainsEveryPreparedDatabase(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	original, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	r.spec += fmt.Sprintf(`
[[databases]]
name="audit"
persistent_root=%q
mount_path="/audit"
filename="audit.db"
backup_destination="primary"
[[schema_compatibility]]
database="audit"
accepts=[%q]
startup="preserve"
`, original.Databases[0].PersistentRoot, data.EmptyMarker)
	preparation := r.call(t, "data_prepare_plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: preparation.PlanID, IdempotencyKey: "several-databases"}).Data.(jobs.Accepted)
	if err = r.runner.Run(t.Context(), accepted.OperationID); err != nil {
		t.Fatal(err)
	}
	candidate, err := r.store.InitializationCandidate(t.Context(), string(original.Name), preparation.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidate.Bindings) != 2 || candidate.Bindings[0].Name != "audit" || candidate.Bindings[1].Name != "main" || len(candidate.Allocations) != 2 {
		t.Fatal("candidate dropped declared data", candidate.Bindings)
	}
}

func TestDeploymentOperationLookupIsRequesterBoundAndReadOnly(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	planned := r.call(t, "data_prepare_plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	q := dispatch.DeploymentOperationQuery{PlanID: planned.PlanID, Kind: ops.Deploy, Key: "lookup-fixture"}
	before := r.call(t, "deploy_operation", q).Data.(dispatch.DeploymentOperation)
	if before.OperationID != "" {
		t.Fatal("invented acceptance", before)
	}
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: q.Key}).Data.(jobs.Accepted)
	recovered := r.call(t, "deploy_operation", q).Data.(dispatch.DeploymentOperation)
	if recovered.OperationID != accepted.OperationID {
		t.Fatal("lost acceptance", recovered, accepted)
	}
	other := r.service
	other.Requester = "another-requester"
	hidden, err := other.DeploymentOperation(t.Context(), q)
	if err != nil || hidden.OperationID != "" {
		t.Fatal("cross-requester lookup", hidden, err)
	}
	for _, kind := range []ops.Kind{ops.CredentialActivation, ops.DataInitApply} {
		intent := ops.Intent{Kind: kind, App: "hello", SecretRef: planned.PlanID}
		job, _, err := r.store.CreateOperation(t.Context(), intent, r.service.Requester, string(kind)+"-lookup")
		if err != nil {
			t.Fatal(err)
		}
		value, err := r.service.DeploymentOperation(t.Context(), dispatch.DeploymentOperationQuery{Kind: kind, PlanID: planned.PlanID})
		if err != nil || value.OperationID != job.ID {
			t.Fatal(value, err)
		}
		if _, _, err = r.store.CreateOperation(t.Context(), intent, r.service.Requester, string(kind)+"-second"); err != nil {
			t.Fatal(err)
		}
		if _, err = r.service.DeploymentOperation(t.Context(), dispatch.DeploymentOperationQuery{Kind: kind, PlanID: planned.PlanID}); err == nil {
			t.Fatal("ambiguous tasks admitted")
		}

	}
}

func TestDeploymentCheckpointRejectsAnotherAppsValidRetainedPlan(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	own, err := r.service.PlanDataPreparation(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	q := dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: own.PlanID, Step: "preparation"}
	checked := r.call(t, "deploy_checkpoint", q).Data.(dispatch.DeploymentCheckpoint)
	if checked.Planned == nil || checked.Planned.PlanID != own.PlanID {
		t.Fatal("did not retrieve actual retained review", checked)
	}
	alien := app
	alien.Name = "another-app"
	foreign, err := r.service.PlanDataPreparation(t.Context(), alien)
	if err != nil {
		t.Fatal(err)
	}
	if foreign.Kind == "conflict" {
		t.Fatal("foreign plan must be valid for the regression", foreign)
	}
	q.PlanID = foreign.PlanID
	if _, err = r.service.DeploymentCheckpoint(t.Context(), app, q); err == nil {
		t.Fatal("another app's retained preparation accepted")
	}
	q.PlanID = own.PlanID
	q.Step = "release"
	if _, err = r.service.DeploymentCheckpoint(t.Context(), app, q); err == nil {
		t.Fatal("preparation substituted for release")
	}
	changed := app
	changed.ContainerPort++
	q.Step = "preparation"
	if _, err = r.service.DeploymentCheckpoint(t.Context(), changed, q); err == nil {
		t.Fatal("same app's different desired input accepted")
	}
}

type hookInventory struct {
	inner dispatch.Inventory
	hook  func(context.Context) error
	ran   bool
}

func (i *hookInventory) Collect(ctx context.Context) (target.Snapshot, error) {
	snap, err := i.inner.Collect(ctx)
	if err != nil {
		return snap, err
	}
	if !i.ran && i.hook != nil {
		i.ran = true
		if err := i.hook(ctx); err != nil {
			return target.Snapshot{}, err
		}
	}
	return snap, nil
}

func TestDeploymentReviewSucceedsWhileLocksAndSQLiteWriteTxHeld(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	own, err := r.service.PlanDataPreparation(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	launchLock, err := r.service.Store.AcquireLaunchLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = launchLock.Release() }()
	hostLock, err := r.service.Store.AcquireHostLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hostLock.Release() }()

	writerDB, err := sql.Open("sqlite", filepath.Join(r.stateRoot, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writerDB.Close() }()
	if _, err := writerDB.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = writerDB.Exec("ROLLBACK") }()

	ro, err := store.OpenReadOnly(t.Context(), r.stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	readOnlyInv := *r.inventory
	readOnlyInv.store = ro
	reviewService := r.service
	reviewService.Store = ro
	reviewService.Inventory = &readOnlyInv
	reviewService.Data = DataFacts{StateRoot: r.stateRoot, Store: ro, ExcludedRoots: PersistentExcludedRoots(t.TempDir(), r.stateRoot)}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := reviewService.DeploymentState(ctx, app); err != nil {
		t.Fatalf("deploy_state blocked on held locks or BEGIN IMMEDIATE: %v", err)
	}
	if _, err := reviewService.DeploymentCheckpoint(ctx, app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: own.PlanID, Step: "preparation"}); err != nil {
		t.Fatalf("deploy_checkpoint blocked on held locks or BEGIN IMMEDIATE: %v", err)
	}
}

func TestDeploymentStateConflictsOnStoreRevisionAdvanceBetweenReads(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	otherApp := app
	otherApp.Name = "other-app"
	writerService := r.service
	ro, err := store.OpenReadOnly(t.Context(), r.stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	readOnlyInv := *r.inventory
	readOnlyInv.store = ro
	reviewService := r.service
	reviewService.Store = ro
	reviewService.Inventory = &hookInventory{
		inner: &readOnlyInv,
		hook: func(ctx context.Context) error {
			_, err := writerService.PlanDataPreparation(ctx, otherApp)
			return err
		},
	}
	_, err = reviewService.DeploymentState(t.Context(), app)
	if result.Classify(err).Code() != result.Conflict {
		t.Fatalf("expected conflict when store_revision advances between reads, got %v", err)
	}
}

func TestDeploymentCheckpointConflictsWhenAcceptedDeploymentAdvances(t *testing.T) {
	r := newDeployRig(t)
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	planned, err := r.service.Plan(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	ro, err := store.OpenReadOnly(t.Context(), r.stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	readOnlyInv := *r.inventory
	readOnlyInv.store = ro
	reviewService := r.service
	reviewService.Store = ro

	// Case 1: an accepted deployment is created between Tx 1 and Tx 2 of deploy_checkpoint.
	reviewService.Inventory = &hookInventory{
		inner: &readOnlyInv,
		hook: func(ctx context.Context) error {
			_, _, err := r.store.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: planned.PlanID}, r.service.Requester, "advance-between-tx")
			return err
		},
	}
	_, err = reviewService.DeploymentCheckpoint(t.Context(), app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: planned.PlanID, Step: "release"})
	if result.Classify(err).Code() != result.Conflict {
		t.Fatalf("expected conflict when accepted deployment advances between observations, got %v", err)
	}

	// Case 2: active operation already exists when Tx 1 runs.
	reviewService.Inventory = &readOnlyInv
	_, err = reviewService.DeploymentCheckpoint(t.Context(), app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: planned.PlanID, Step: "release"})
	if result.Classify(err).Code() != result.Conflict {
		t.Fatalf("expected conflict while accepted deployment is active, got %v", err)
	}

	// Case 3: unresolved recovery_required blocks checkpoint; resolved chain unblocks it.
	op, err := r.store.LastOperation(t.Context(), string(app.Name))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(t.Context(), op.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(t.Context(), op.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	_, err = reviewService.DeploymentCheckpoint(t.Context(), app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: planned.PlanID, Step: "release"})
	if result.Classify(err).Code() != result.Conflict {
		t.Fatalf("expected conflict while recovery_required is unresolved, got %v", err)
	}
	resolved, _, err := r.store.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, PlanID: planned.PlanID, RecoveryOf: op.ID}, r.service.Requester, "resolve-chain")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(t.Context(), resolved.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(t.Context(), resolved.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	if _, err := reviewService.DeploymentCheckpoint(t.Context(), app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: planned.PlanID, Step: "release"}); err != nil {
		t.Fatalf("settled recovery chain should allow checkpoint review, got %v", err)
	}

	// Case 4: active global reconcile operation (app=="") blocks checkpoint.
	reconcileOp, err := r.store.CreateReconcileOperation(t.Context(), r.service.Requester)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reviewService.DeploymentCheckpoint(t.Context(), app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: planned.PlanID, Step: "release"})
	if result.Classify(err).Code() != result.Conflict {
		t.Fatalf("expected conflict during active global reconcile, got %v", err)
	}
	if err := r.store.SetOperationState(t.Context(), reconcileOp.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}
	if _, err := reviewService.DeploymentCheckpoint(t.Context(), app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: planned.PlanID, Step: "release"}); err != nil {
		t.Fatalf("settled global reconcile should allow checkpoint review, got %v", err)
	}
}
