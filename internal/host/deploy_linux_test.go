//go:build linux

package host

import (
	"context"
	"fmt"
	"os"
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

func TestDeploymentCheckpointHeldMutationLockReturnsConflict(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	own, err := r.service.PlanDataPreparation(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := r.service.Store.AcquireHostLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 2*deploymentCheckpointLockWait)
	defer cancel()
	_, err = r.service.DeploymentCheckpoint(ctx, app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: own.PlanID, Step: "preparation"})
	if result.Classify(err).Code() != result.Conflict || ctx.Err() != nil {
		t.Fatal("lock contention did not return promptly", err, ctx.Err())
	}
}

func TestDeploymentCheckpointAllowsTerminalLockHandoff(t *testing.T) {
	r, _, _, _ := connectedPreparationRig(t)
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	own, err := r.service.PlanDataPreparation(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := r.service.Store.AcquireHostLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()
	released := make(chan error, 1)
	timer := time.AfterFunc(100*time.Millisecond, func() { released <- lock.Release() })
	defer timer.Stop()
	_, err = r.service.DeploymentCheckpoint(t.Context(), app, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: own.PlanID, Step: "preparation"})
	if err != nil {
		t.Fatal("settled lock handoff refused", err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}
