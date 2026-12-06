//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/podman"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestHostReviewAfterHistoricalReconcileAndSettledResolverSibling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	r := newDeployRigAt(t, dir)
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	appSpec, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	deps := hostReviewDeps(t, r, dir)
	checkpointArgs := dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: planned.PlanID, Step: "release"}

	// Active global reconcile blocks both deploy_state and deploy_checkpoint.
	interruptedReconcile, err := r.store.CreateReconcileOperation(ctx, r.service.Requester)
	if err != nil {
		t.Fatal(err)
	}
	assertHostReviewsConflict(t, ctx, deps, appSpec, checkpointArgs, "active global reconcile")

	// Terminal recovery_required global reconcile followed by a clean reconcile unblocks both reviews.
	if err := r.store.SetOperationState(ctx, interruptedReconcile.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	cleanReconcile, err := r.store.CreateReconcileOperation(ctx, r.service.Requester)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(ctx, cleanReconcile.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(ctx, cleanReconcile.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	assertHostReviewsSucceed(t, ctx, deps, appSpec, checkpointArgs, "after terminal recovery_required reconcile")

	// Unresolved source deploy + superseded recovery_required resolver sibling block reviews
	// until a sibling resolver from the common source succeeds.
	source, _, err := r.store.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: planned.PlanID}, r.service.Requester, "host-rev-root")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(ctx, source.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	assertHostReviewsConflict(t, ctx, deps, appSpec, checkpointArgs, "unresolved source deploy")

	resolver1, _, err := r.store.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: planned.PlanID, RecoveryOf: source.ID}, r.service.Requester, "host-rev-sib-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(ctx, resolver1.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	assertHostReviewsConflict(t, ctx, deps, appSpec, checkpointArgs, "unresolved resolver sibling")

	resolver2, _, err := r.store.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: planned.PlanID, RecoveryOf: source.ID}, r.service.Requester, "host-rev-sib-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(ctx, resolver2.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(ctx, resolver2.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	assertHostReviewsSucceed(t, ctx, deps, appSpec, checkpointArgs, "after succeeding sibling resolver")
}

func hostReviewDeps(t *testing.T, r *deployRig, dir string) readOnlyDeps {
	t.Helper()
	return readOnlyDeps{
		runner:        enrolledRunner{uid: testRunnerUID(t), home: t.TempDir(), stateDir: dir},
		authenticated: "deploy",
		loader:        r.policy,
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return r.service.Requester, nil },
		execRunner:    &noStorageProbeRunner{t: t},
		images:        r.images,
		inventory: func(_ context.Context, st *store.Store) (dispatch.Inventory, error) {
			copyInv := *r.inventory
			copyInv.store = st
			return &copyInv, nil
		},
	}
}

func assertHostReviewsConflict(t *testing.T, ctx context.Context, deps readOnlyDeps, appSpec spec.App, cpArgs dispatch.DeploymentCheckpointArgs, label string) {
	t.Helper()
	dsRT, err := composeReadOnlyRuntime(ctx, "deploy_state", deps)
	if err != nil {
		t.Fatalf("%s: open deploy_state: %v", label, err)
	}
	_, dsErr := dsRT.Planner.(dispatch.DeploymentReader).DeploymentState(ctx, appSpec)
	_ = dsRT.Close()
	if result.Classify(dsErr).Code() != result.Conflict {
		t.Fatalf("%s: deploy_state err=%v, want conflict", label, dsErr)
	}

	cpRT, err := composeReadOnlyRuntime(ctx, "deploy_checkpoint", deps)
	if err != nil {
		t.Fatalf("%s: open deploy_checkpoint: %v", label, err)
	}
	_, cpErr := cpRT.Planner.(dispatch.DeploymentCheckpointReader).DeploymentCheckpoint(ctx, appSpec, cpArgs)
	_ = cpRT.Close()
	if result.Classify(cpErr).Code() != result.Conflict {
		t.Fatalf("%s: deploy_checkpoint err=%v, want conflict", label, cpErr)
	}
}

func assertHostReviewsSucceed(t *testing.T, ctx context.Context, deps readOnlyDeps, appSpec spec.App, cpArgs dispatch.DeploymentCheckpointArgs, label string) {
	t.Helper()
	dsRT, err := composeReadOnlyRuntime(ctx, "deploy_state", deps)
	if err != nil {
		t.Fatalf("%s: open deploy_state: %v", label, err)
	}
	ds, dsErr := dsRT.Planner.(dispatch.DeploymentReader).DeploymentState(ctx, appSpec)
	_ = dsRT.Close()
	if dsErr != nil || ds.ReviewHash == "" {
		t.Fatalf("%s: deploy_state = %+v, err=%v", label, ds, dsErr)
	}

	cpRT, err := composeReadOnlyRuntime(ctx, "deploy_checkpoint", deps)
	if err != nil {
		t.Fatalf("%s: open deploy_checkpoint: %v", label, err)
	}
	cp, cpErr := cpRT.Planner.(dispatch.DeploymentCheckpointReader).DeploymentCheckpoint(ctx, appSpec, cpArgs)
	_ = cpRT.Close()
	if cpErr != nil || cp.Planned == nil || cp.Planned.PlanID != cpArgs.PlanID {
		t.Fatalf("%s: deploy_checkpoint = %+v, err=%v", label, cp, cpErr)
	}
}

func TestPreviewDryRunContinuesStatelessRemovalAndReplicaRevision(t *testing.T) {
	t.Run("stateless_removal_preflight", testPreviewStatelessRemovalPreflight)
	t.Run("replica_revision_prepare_data", testPreviewReplicaRevisionPrepareData)
}

func testPreviewStatelessRemovalPreflight(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	r := newDeployRigAt(t, dir)
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	deployOp := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "preview-rm-deploy"}).Data.(jobs.Accepted)
	if err := r.runner.Run(ctx, deployOp.OperationID); err != nil {
		t.Fatal(err)
	}
	p, d, err := r.store.LoadPlan(ctx, planned.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	renderedUnit, err := quadlet.Render(d, p, *p.Image.ManifestDigest.Value)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quadlet.NewManager(home, sqlitePrepValidator{})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Install(ctx, renderedUnit, ""); err != nil {
		_ = manager.Close()
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}

	removePlan, err := (apps.Service{
		Store:      r.store,
		Inventory:  r.inventory,
		LoadPolicy: r.policy.Load,
	}).Lifecycle(ctx, "hello", plan.RemoveApp)
	if err != nil {
		t.Fatal(err)
	}
	removeOp, _, err := r.store.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: removePlan.PlanID}, r.service.Requester, "preview-rm-apply")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetOperationState(ctx, removeOp.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	stepPayload, _ := json.Marshal(ops.StepPayload{Step: "preflight", Outcome: "intent"})
	if _, err := r.store.AppendEvent(ctx, removeOp.ID, ops.Event{Kind: "step", Payload: stepPayload}); err != nil {
		t.Fatal(err)
	}

	sd := previewDeadRunnerSystemd("hello.service", true)
	pm := &podman.Fake{ContainerStateFunc: func(context.Context, podman.Name) (podman.ContainerState, error) {
		return podman.ContainerState{Running: true, Status: "running"}, nil
	}}
	previewRT, err := composePreviewRuntime(ctx, previewDeps{
		runner:        enrolledRunner{uid: testRunnerUID(t), home: home, stateDir: dir},
		authenticated: "deploy",
		loader:        r.policy,
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return r.service.Requester, nil },
		execRunner:    &noStorageProbeRunner{t: t},
		images:        r.images,
		systemd:       sd,
		podman:        pm,
		inventory: func(_ context.Context, st *store.Store) (dispatch.Inventory, error) {
			copyInv := *r.inventory
			copyInv.store = st
			return &copyInv, nil
		},
	})
	if err != nil {
		t.Fatalf("composePreviewRuntime failed: %v", err)
	}
	defer func() { _ = previewRT.Close() }()

	report, err := previewRT.Reconciler.DryRun(ctx)
	if err != nil {
		t.Fatalf("preview DryRun failed: %v", err)
	}
	if !report.DryRun || len(report.Outcomes) != 1 {
		t.Fatalf("unexpected preview report: %+v", report)
	}
	got := report.Outcomes[0]
	if got.OperationID != removeOp.ID || got.Action != string(apply.ResumeForward) || got.After != ops.Succeeded || got.Step != "preflight" {
		t.Fatalf("stateless removal preview lost continuation: %+v", got)
	}
}

func testPreviewReplicaRevisionPrepareData(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	f := activePreparationFixture(t)
	state := f.preparation.State
	f.facts.StateRoot = f.preparation.StateRoot
	pol := replicaRevisionPreviewPolicy(t, f.desired.Databases[0].PersistentRoot, f.desired.BackupRetention[0])
	rawSpec, err := os.ReadFile("../spec/testdata/valid-minimal.toml")
	if err != nil {
		t.Fatal(err)
	}
	app, err := spec.Parse(rawSpec)
	if err != nil {
		t.Fatal(err)
	}
	app.Image = f.desired.Image
	app.Runtime = f.desired.Runtime
	app.Databases = f.desired.Databases
	app.SchemaCompatibility = f.desired.SchemaCompatibility
	normalizedDesired, err := policy.Normalize(app, pol)
	if err != nil {
		t.Fatal(err)
	}
	f.desired = normalizedDesired
	updateReplicaPolicyHash(t, ctx, f.preparation.StateRoot, f.fact.Database.DatabaseID, f.record.ID, f.desired.PolicyHash)
	f.planned.DataCredentials[0].PolicyHash = f.desired.PolicyHash

	snap := loadReadySnapshot(t)
	persistent, err := f.facts.Collect(ctx, f.desired)
	if err != nil {
		t.Fatal(err)
	}
	snap.PersistentData = &persistent
	image := plan.Image{
		Digest:         strings.Split(string(f.desired.Image), "@")[1],
		Platform:       target.Platform{OS: "linux", Arch: snap.Arch},
		ManifestDigest: target.Known("sha256:" + strings.Repeat("b", 64)),
	}
	initialPlan, err := plan.Build(plan.Input{
		Desired:  f.desired,
		Snapshot: snap,
		Image:    image,
		State:    plan.BrineState{Target: snap.Identity, Generation: *snap.Generation.Value, Releases: []plan.CurrentRelease{}},
	})
	if err != nil || initialPlan.Kind != plan.Create {
		t.Fatalf("initial persistent plan: %+v %v", initialPlan.Conflicts, err)
	}
	initialUnit, err := quadlet.Render(f.desired, initialPlan, *initialPlan.Image.ManifestDigest.Value)
	if err != nil {
		t.Fatal(err)
	}
	installTestQuadletUnit(t, ctx, f.preparation.Home, initialUnit)
	initialPlanID, err := state.SavePlan(ctx, initialPlan, f.desired)
	if err != nil {
		t.Fatal(err)
	}
	if initialPlan.HostPort == 0 || initialPlan.HostPort > 65535 {
		t.Fatalf("host port %d out of range", initialPlan.HostPort)
	}
	site, err := caddy.CommittedSite(f.desired, spec.Port(initialPlan.HostPort)) // #nosec G115 -- Bounded to valid TCP port range above.
	if err != nil {
		t.Fatal(err)
	}
	siteBytes, err := caddy.Render(site)
	if err != nil {
		t.Fatal(err)
	}
	siteHash := fmt.Sprintf("sha256:%x", sha256.Sum256(siteBytes))
	release := store.Release{
		ID:              "initial-replica-release",
		PlanID:          initialPlanID,
		Image:           initialPlan.Image,
		HostPort:        initialPlan.HostPort,
		Secrets:         initialPlan.Secrets,
		Units:           []target.Unit{{Name: initialUnit.Name(), Hash: initialUnit.Hash()}},
		CaddyFile:       target.CaddyFile{Name: "hello.caddy", Hash: siteHash},
		CaddyGeneration: 1,
	}
	commitHostTestRelease(t, state, "hello", release, "initial-replica-release")

	// Update live snapshot to reflect the committed app artifacts and generation 1.
	snap.Generation = target.Known(uint64(1))
	snap.CaddyConfig = target.Known(target.CaddyConfigSet{
		Generation: 1,
		Files:      []target.CaddyFile{release.CaddyFile},
	})
	snap.LiveCaddyFiles = target.Known([]target.LiveCaddyFile{{
		Name:    "hello.caddy",
		App:     "hello",
		Domains: target.Known([]string{"hello.example.com"}),
	}})
	snap.Apps = target.Known([]target.App{{
		Name:              "hello",
		AllocatedHostPort: target.Known(release.HostPort),
		QuadletUnits:      target.Known(release.Units),
		Image: target.Known(target.Image{
			Digest:   release.Image.Digest,
			Platform: release.Image.Platform,
		}),
		Secrets:        target.Known([]target.Secret{}),
		UDPPublication: target.Observation[target.UDPPublication]{Status: target.Absent},
	}})

	// Build a cadence-only ReviseReplica plan and interrupt it at prepare_data with a RevisionStored cursor.
	revisedDesired := f.desired
	revisedDesired.Databases = append([]data.SQLiteDatabase(nil), f.desired.Databases...)
	revisedDesired.Databases[0].SyncInterval = 2 * time.Minute
	brineState, err := state.LoadBrineState(ctx, snap.Identity, 1)
	if err != nil {
		t.Fatal(err)
	}
	revisePlan, err := plan.Build(plan.Input{
		Desired:  revisedDesired,
		Snapshot: snap,
		Image:    image,
		State:    brineState,
	})
	if err != nil || revisePlan.Lifecycle != plan.ReviseReplica || revisePlan.Kind != plan.Update {
		t.Fatalf("expected ReviseReplica Update plan, got lifecycle=%q kind=%q conflicts=%+v err=%v", revisePlan.Lifecycle, revisePlan.Kind, revisePlan.Conflicts, err)
	}
	revisePlanID, err := state.SavePlan(ctx, revisePlan, revisedDesired)
	if err != nil {
		t.Fatal(err)
	}
	reviseOp, _, err := state.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: revisePlanID}, sqlitePrepRequester, "preview-revise-op")
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetOperationState(ctx, reviseOp.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err := state.SetOperationState(ctx, reviseOp.ID, ops.Preparing); err != nil {
		t.Fatal(err)
	}
	preflightDone, _ := json.Marshal(ops.StepPayload{Step: "preflight", Outcome: "completed"})
	if _, err := state.AppendEvent(ctx, reviseOp.ID, ops.Event{Kind: "step", Payload: preflightDone}); err != nil {
		t.Fatal(err)
	}
	prepareIntent, _ := json.Marshal(ops.StepPayload{Step: "prepare_data", Outcome: "intent"})
	if _, err := state.AppendEvent(ctx, reviseOp.ID, ops.Event{Kind: "step", Payload: prepareIntent}); err != nil {
		t.Fatal(err)
	}
	beforePermit, err := state.ReadReplicaPermit(ctx, f.fact.Database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	_, afterBindings, err := f.preparation.expected(ctx, revisePlan, revisedDesired)
	if err != nil {
		t.Fatal(err)
	}
	cursor := data.ReplicaRevision{
		ID:     revisionID(reviseOp.ID, afterBindings[0]),
		App:    "hello",
		Before: beforePermit.Replica,
		After:  afterBindings[0],
		Stage:  data.RevisionStored,
	}
	if err := state.WriteReplicaRevision(ctx, "", cursor); err != nil {
		t.Fatal(err)
	}

	sd := previewDeadRunnerSystemd("hello.service", true)
	pm := &podman.Fake{ContainerStateFunc: func(context.Context, podman.Name) (podman.ContainerState, error) {
		return podman.ContainerState{Running: true, Status: "running"}, nil
	}}
	previewRT, err := composePreviewRuntime(ctx, previewDeps{
		runner:        enrolledRunner{uid: testRunnerUID(t), home: f.preparation.Home, stateDir: f.preparation.StateRoot},
		authenticated: "deploy",
		loader:        &fakePolicy{p: pol},
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return sqlitePrepRequester, nil },
		execRunner:    &noStorageProbeRunner{t: t},
		images:        staticImageResolver{image: image},
		systemd:       sd,
		podman:        pm,
		services:      f.services,
		data:          f.facts,
		inventory: func(_ context.Context, _ *store.Store) (dispatch.Inventory, error) {
			return staticSnapshotInventory{snap: snap}, nil
		},
	})
	if err != nil {
		t.Fatalf("composePreviewRuntime failed for replica revision: %v", err)
	}
	defer func() { _ = previewRT.Close() }()

	report, err := previewRT.Reconciler.DryRun(ctx)
	if err != nil {
		t.Fatalf("replica revision preview DryRun failed: %v", err)
	}
	if !report.DryRun || len(report.Outcomes) != 1 {
		t.Fatalf("unexpected replica revision preview report: %+v", report)
	}
	got := report.Outcomes[0]
	if got.OperationID != reviseOp.ID || got.Action != string(apply.ResumeForward) || got.After != ops.Succeeded || got.Step != "prepare_data" {
		t.Fatalf("replica revision preview lost continuation: %+v", got)
	}
}

func replicaRevisionPreviewPolicy(t *testing.T, root data.PersistentRoot, e data.RetentionEvidence) policy.Policy {
	t.Helper()
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(raw), "Registry.Example.com:5000", "ghcr.io")
	text = strings.ReplaceAll(text, `persistent_roots = ["/srv/brine/data"]`, fmt.Sprintf("persistent_roots = [%q]", root))
	text += fmt.Sprintf(`
[[backup_destinations]]
reference="primary"
endpoint="https://storage.example"
region="region-1"
bucket="backups"
base_prefix="brine"
credential_ref="primary"
[[backup_retention]]
destination="primary"
endpoint="https://storage.example"
bucket="backups"
base_prefix="brine"
verification_id=%q
verified_at=%q
freshness_seconds=3600
no_object_expiration=true
`, e.VerificationID, e.VerifiedAt)
	pol, err := policy.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return pol
}

func previewDeadRunnerSystemd(appUnit string, appActive bool) *systemd.Fake {
	return &systemd.Fake{
		JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil },
		ShowFunc: func(_ context.Context, unit systemd.Unit) (systemd.Properties, error) {
			if strings.HasPrefix(unit.String(), "brine-op-") {
				return systemd.Properties{}, &localexec.Error{Kind: localexec.NotFound}
			}
			if unit.String() == appUnit && appActive {
				return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
			}
			return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
		},
	}
}

type staticImageResolver struct{ image plan.Image }

func (r staticImageResolver) Resolve(context.Context, spec.ImageReference, target.Platform) (plan.Image, error) {
	return r.image, nil
}

func loadReadySnapshot(t *testing.T) target.Snapshot {
	t.Helper()
	raw, err := os.ReadFile("../target/testdata/ready-arm64.json")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := target.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func installTestQuadletUnit(t *testing.T, ctx context.Context, home string, unit quadlet.Unit) {
	t.Helper()
	manager, err := quadlet.NewManager(home, sqlitePrepValidator{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	if err := manager.Install(ctx, unit, ""); err != nil {
		t.Fatal(err)
	}
}

func updateReplicaPolicyHash(t *testing.T, ctx context.Context, stateDir string, dbID data.DatabaseID, secretID, policyHash string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(stateDir, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, "UPDATE databases SET policy_hash=? WHERE id=?", policyHash, string(dbID)); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := db.QueryRowContext(ctx, "SELECT artifact FROM secrets WHERE id=?", secretID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var rec store.CredentialRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	rec.PolicyHash = policyHash
	updated, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE secrets SET artifact=? WHERE id=?", updated, secretID); err != nil {
		t.Fatal(err)
	}
}

type noopJobLauncher struct {
	launched []string
}

func (l *noopJobLauncher) Launch(_ context.Context, id systemd.OperationID) error {
	l.launched = append(l.launched, id.String())
	return nil
}

func TestSQLiteRetireResolveMetadataSubmissionDoesNotBlockOnHostLock(t *testing.T) {
	// A hang cap, not a speed limit: the host lock stays held for the whole
	// submission, so a submission that waited on it could never succeed.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	source := newUnclaimedRemovalHostRigSource(t, false, false)
	source.service.Journal = removalInterrupt{Store: source.prep.state, stage: archive.Intent}
	r := connectRemovalRig(t, source)
	p := r.plan(t)
	original := r.apply(t, p)
	if err := r.runtime.Runner.Run(ctx, original.OperationID); err == nil {
		t.Fatal("expected interruption at archive.Intent")
	}
	if r.status(t, original.OperationID).Operation.State != ops.RecoveryRequired {
		t.Fatal("expected original sqlite_retire operation in recovery_required")
	}

	// Hold the exclusive host lock (simulating an unrelated running deployment).
	hostLock, err := source.prep.state.AcquireHostLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if hostLock != nil {
			_ = hostLock.Release()
		}
	}()

	launcher := &noopJobLauncher{}
	rt, err := composeMetadataSubmitRuntime(ctx, "sqlite_retire_resolve", metadataSubmitDeps{
		runner:        enrolledRunner{uid: testRunnerUID(t), home: source.host.home, stateDir: source.prep.root},
		authenticated: "deploy",
		loader:        source.host.service.Policy,
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return sqlitePrepRequester, nil },
		execRunner:    &noStorageProbeRunner{t: t},
		launcher:      launcher,
		inventory:     func(context.Context, *store.Store) (dispatch.Inventory, error) { return source.inventory, nil },
	})
	if err != nil {
		t.Fatalf("composeMetadataSubmitRuntime failed under host lock: %v", err)
	}
	defer func() { _ = rt.Close() }()

	accepted, err := rt.SQLiteRetire.ResolveSQLiteArchive(ctx, dispatch.SQLiteRetireResolveArgs{
		OperationID:    original.OperationID,
		Disposition:    "abandon",
		IdempotencyKey: source.prep.key(),
	})
	if err != nil {
		t.Fatalf("sqlite_retire_resolve metadata submission blocked or failed under exclusive host lock: %v", err)
	}
	if accepted.OperationID == "" || len(launcher.launched) != 1 || launcher.launched[0] != accepted.OperationID {
		t.Fatalf("unexpected submission result: accepted=%+v launched=%v", accepted, launcher.launched)
	}

	// Release host lock and verify the worker executes under the host lock and settles cleanly.
	if err := hostLock.Release(); err != nil {
		t.Fatal(err)
	}
	hostLock = nil
	if err := r.runtime.Runner.Run(ctx, accepted.OperationID); err != nil {
		t.Fatalf("resolver worker failed after host lock release: %v", err)
	}
	r.checkResolved(t, original.OperationID, accepted.OperationID, "abandon")
}

func TestPartialV38CatalogRefusesReviewsAndPlanSaving(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"missing_backup_points", "DROP TABLE backup_points"},
		{"missing_target_row", "DELETE FROM target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertPartialV38CatalogHostRefusal(t, tc.name, tc.sql)
		})
	}
}

func assertPartialV38CatalogHostRefusal(t *testing.T, name, stmt string) {
	t.Helper()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	rig := newDeployRig(t)
	deps := readOnlyDeps{
		runner:        enrolledRunner{uid: testRunnerUID(t), home: t.TempDir(), stateDir: dir},
		authenticated: "deploy",
		loader:        rig.policy,
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return rig.service.Requester, nil },
		execRunner:    &noStorageProbeRunner{t: t},
		images:        rig.images,
	}
	if _, err := composeReadOnlyRuntime(ctx, "deploy_state", deps); err == nil {
		t.Fatalf("%s: deploy_state accepted partial v38 store", name)
	}
	if _, err := composeReadOnlyRuntime(ctx, "deploy_checkpoint", deps); err == nil {
		t.Fatalf("%s: deploy_checkpoint accepted partial v38 store", name)
	}
	if _, err := openState(ctx, dir, stateMutating); err == nil {
		t.Fatalf("%s: mutating plan-save opener accepted partial v38 store", name)
	}
	if _, err := composeMetadataSubmitRuntime(ctx, "apply", metadataSubmitDeps{
		runner:        deps.runner,
		authenticated: "deploy",
		loader:        rig.policy,
		loadKey:       deps.loadKey,
		loadRequester: deps.loadRequester,
		execRunner:    deps.execRunner,
	}); err == nil {
		t.Fatalf("%s: metadata submit opener accepted partial v38 store", name)
	}
}
