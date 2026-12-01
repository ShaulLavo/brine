//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

func incarnationInitializationRig(t *testing.T) (*deployRig, datainit.Service, datainit.Request) {
	t.Helper()
	r, _, _, _ := connectedPreparationRig(t)
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.ReplaceAll(string(raw), "Registry.Example.com:5000", "ghcr.io"))
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.ReplaceAll(string(raw), `persistent_roots = ["/srv/brine/data"]`, fmt.Sprintf("persistent_roots = [%q]", app.Databases[0].PersistentRoot)))
	raw = append(raw, []byte(fmt.Sprintf(`
[data_initialization]
max_backup_age_seconds=300
max_restore_test_age_seconds=300
recovery_window_seconds=3600
[sqlite_archive_removal]
max_backup_age_seconds=300
max_restore_test_age_seconds=300
recovery_window_seconds=86400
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
verification_id="11111111111111111111111111111111"
verified_at=%q
freshness_seconds=3600
no_object_expiration=true
`, time.Now().UTC().Format(time.RFC3339Nano)))...)
	r.policy.p, err = policy.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	r.service.Requester = initializationRequester(t).String()
	initializer := data.SchemaInitializer{Definition: data.SQLiteSchemaDefinition{Database: "main", Marker: "v1", CatalogSHA256: "688d95e9133c228079e32bcbdad7325064146b7b1be403a7bbe4a8b83a9c4134"}, Statements: []string{"CREATE TABLE t(x TEXT)"}}
	artifact, bytes, err := initializer.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	app.SchemaDefinitions = []data.SQLiteSchemaDefinition{initializer.Definition}
	app.SchemaArtifacts = []data.SchemaArtifact{artifact}
	app.Initializers = []data.SchemaInitializer{initializer}
	app.SchemaCompatibility[0].Accepts = []string{initializer.Definition.Marker}
	preparation, err := r.service.PlanDataPreparation(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: preparation.PlanID, IdempotencyKey: "init-incarnation"}).Data.(jobs.Accepted)
	if err = r.runner.Run(t.Context(), accepted.OperationID); err != nil {
		t.Fatal(err)
	}
	engine := dataInitializationService(r.service, t.TempDir())
	engine.PrepareRestorePoint = func(_ context.Context, p datainit.Plan, op datainit.Operation) (datainit.VerifiedRestorePoint, error) {
		return initializationRecoveryPoint(p, op), nil
	}
	return r, engine, datainit.Request{App: "hello", FirstReleasePlan: preparation.PlanID, Artifact: artifact.Digest, ArtifactBytes: bytes}
}

func initializedApp(t *testing.T, r *deployRig, request datainit.Request) spec.App {
	t.Helper()
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	initializer, err := datainit.DecodeArtifact(request.ArtifactBytes, request.Artifact)
	if err != nil {
		t.Fatal(err)
	}
	app.SchemaDefinitions = []data.SQLiteSchemaDefinition{initializer.Definition}
	app.SchemaArtifacts = []data.SchemaArtifact{{Definition: initializer.Definition, Digest: request.Artifact}}
	app.Initializers = []data.SchemaInitializer{initializer}
	app.SchemaCompatibility[0].Accepts = []string{initializer.Definition.Marker}
	return app
}

func TestInitializationSameNamedRuntime(t *testing.T) {
	for _, test := range []struct {
		name    string
		mutate  func(*target.App)
		allowed bool
	}{
		{name: "retired", allowed: true},
		{name: "live-image", mutate: func(a *target.App) { a.Image = target.Known(target.Image{}) }},
		{name: "retained-port", mutate: func(a *target.App) { a.AllocatedHostPort = target.Known(target.Port(20000)) }},
		{name: "unknown-image", mutate: func(a *target.App) { a.Image = target.Observation[target.Image]{Status: target.Unknown} }},
		{name: "unknown-port", mutate: func(a *target.App) { a.AllocatedHostPort = target.Observation[target.Port]{Status: target.Unknown} }},
		{name: "unknown-units", mutate: func(a *target.App) { a.QuadletUnits = target.Observation[[]target.Unit]{Status: target.Unknown} }},
		{name: "missing-unit-evidence", mutate: func(a *target.App) { a.QuadletUnits = target.Observation[[]target.Unit]{Status: target.KnownStatus} }},
		{name: "retained-secret", allowed: true, mutate: func(a *target.App) {
			a.Secrets = target.Known([]target.Secret{{Name: "brine.hello.token.v1", ID: "retained"}})
		}},
		{name: "unknown-active", mutate: func(a *target.App) {
			active := target.Observation[bool]{Status: target.Unknown}
			a.UnitActive = &active
		}},
		{name: "active", mutate: func(a *target.App) { active := target.Known(true); a.UnitActive = &active }},
		{name: "owned-unit", mutate: func(a *target.App) { a.QuadletUnits = target.Known([]target.Unit{{Name: "hello.container"}}) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, engine, request := incarnationInitializationRig(t)
			app := target.App{UDPPublication: target.Observation[target.UDPPublication]{Status: target.Absent}, Name: "hello", Image: target.Observation[target.Image]{Status: target.Absent}, AllocatedHostPort: target.Observation[target.Port]{Status: target.Absent}, QuadletUnits: target.Known([]target.Unit{}), Secrets: target.Known([]target.Secret{})}
			if test.mutate != nil {
				test.mutate(&app)
			}
			r.inventory.snapshot.Apps = target.Known([]target.App{app})
			planned, err := engine.Plan(t.Context(), request)
			if (err == nil) != test.allowed {
				t.Fatalf("initialization allowed=%t: %v", test.allowed, err)
			}
			if test.allowed {
				startHostInitOp(t, r.store, planned, "same-named-runtime-"+test.name)
				if _, err = engine.Apply(t.Context(), request.App, planned.ID); err != nil {
					t.Fatal("retired app refused during fresh quiescence", err)
				}
			}
		})
	}
}

func retireInitializedIncarnation(t *testing.T, r *deployRig, request datainit.Request) (data.AppIncarnationID, store.Release) {
	t.Helper()
	ctx := t.Context()
	app := initializedApp(t, r, request)
	planned, err := r.service.Plan(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := r.store.LoadPlan(ctx, planned.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	release := store.Release{ID: "old-release", PlanID: planned.PlanID, Image: p.Image, HostPort: p.HostPort, Secrets: p.Secrets, Units: []target.Unit{{Name: "hello.container", Hash: "sha256:" + strings.Repeat("b", 64)}}, CaddyFile: target.CaddyFile{Name: "hello.caddy", Hash: "sha256:" + strings.Repeat("c", 64)}}
	release = commitHostTestRelease(t, r.store, request.App, release, "old-release")
	candidate, err := r.store.ArchiveCandidate(ctx, request.App)
	if err != nil {
		t.Fatal(err)
	}
	db := sqliteArchiveDatabase(t, candidate.Databases[0])
	prepareInitializedDatabaseForRemoval(t, r, request.App, db)
	candidate, refs, err := r.store.RemovalCandidate(ctx, request.App)
	if err != nil || len(refs) != 1 {
		t.Fatalf("removal candidate failed: %+v refs=%+v err=%v", candidate, refs, err)
	}
	retention, ok := r.policy.p.BackupRetention("primary")
	if !ok {
		t.Fatal("missing retention")
	}
	candidate.Databases[0] = candidate.Databases[0].WithRetention([]data.RetentionEvidence{retention})
	id, err := data.NewID()
	if err != nil {
		t.Fatal(err)
	}
	db = sqliteArchiveDatabase(t, candidate.Databases[0])
	allocation := db.Allocation
	generation, err := r.store.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bounds, ok := r.policy.p.SQLiteRemovalBounds()
	if !ok {
		t.Fatal("missing removal bounds")
	}
	archivePlan := archive.Plan{ArchiveID: data.ArchiveID(id), Requester: r.service.Requester, PolicyHash: r.policy.p.Hash(), TargetHash: "sha256:" + strings.Repeat("d", 64), Generation: generation, CreatedAt: time.Now().UTC(), Candidate: candidate, Removal: &archive.Removal{Bounds: bounds, Points: refs, ExpiresAt: refs[0].ExpiresAt}, Trees: []data.ArchiveTree{{Root: db.Binding.Root, RootDevice: allocation.RootDevice, RootInode: allocation.RootInode, SourceDevice: allocation.DirectoryDevice, SourceInode: allocation.DirectoryInode, SourceRelative: "apps/" + string(candidate.Incarnation), ArchiveRelative: "archives/" + id}}}
	archivePlan.ID, err = archivePlan.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	if err = r.store.SaveArchivePlan(ctx, archivePlan); err != nil {
		t.Fatal(err)
	}
	retireInputID, err := r.store.SaveSQLiteRetireInput(ctx, store.SQLiteRetireInput{Kind: ops.SQLiteRetire, App: request.App, PlanID: archivePlan.ID})
	if err != nil {
		t.Fatal(err)
	}
	retireTask, _, err := r.store.CreateOperation(ctx, ops.Intent{Kind: ops.SQLiteRetire, App: request.App, SecretRef: retireInputID}, r.service.Requester, "retire-"+id)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.store.TransitionOperation(ctx, retireTask.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	guard, err := r.store.AcquireSQLiteRemovalGuard(ctx, []data.DatabaseID{db.Binding.DatabaseID})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := guard.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err = guard.BindAuthority(r.policy.p, archivePlan.TargetHash); err != nil {
		t.Fatal(err)
	}
	child, err := guard.Child(db.Binding.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := child.HoldSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	preparedSource, err := r.store.ReadSQLitePreparedSource(ctx, request.App, string(db.Binding.Name), refs[0].PreparationID)
	if err != nil {
		_ = hold.Release()
		t.Fatal(err)
	}
	held, err := openSQLiteSource(db.Binding, preparedSource.Definitions, preparedSource.Scope.EmptyAllocation, hold)
	if err != nil {
		_ = hold.Release()
		t.Fatal(err)
	}
	if err = guard.AttachSource(ctx, db.Binding.DatabaseID, held); err != nil {
		_ = held.Close()
		t.Fatal(err)
	}
	operation, err := r.store.ClaimRemoval(ctx, archivePlan, retireTask.ID, guard)
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []archive.Stage{archive.WritersStopIntent, archive.WritersStopped, archive.CoverageIntent} {
		operation, err = r.store.AdvanceArchive(ctx, operation, stage)
		if err != nil {
			t.Fatal(err)
		}
	}
	removalPoint, claimedAt, err := r.store.ReadSQLiteRemovalPoint(ctx, archivePlan.ID, db.Binding.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	coverage := []archive.Coverage{archive.SQLiteCoverageVariant(archive.SQLiteCoverage{DatabaseID: db.Binding.DatabaseID, WritersQuiescedAt: removalPoint.Source.Cutoff, Observation: removalPoint.Source.Point.Schema, Point: &removalPoint.Source.Point, Receipt: &removalPoint.Verification, Prepared: &archive.PreparedCoverage{Ref: refs[0], ClaimedAt: claimedAt}})}
	operation, err = r.store.SaveArchiveCoverage(ctx, operation, coverage)
	if err != nil {
		t.Fatal("archive coverage", err)
	}
	for _, stage := range []archive.Stage{archive.ReplicaStopIntent, archive.Quiesced} {
		operation, err = r.store.AdvanceArchive(ctx, operation, stage)
		if err != nil {
			t.Fatal(err)
		}
	}
	manifest := archive.Manifest{Plan: archivePlan, OperationID: operation.ID, Coverage: coverage, QuiescedAt: time.Now().UTC(), PreparedAt: time.Now().UTC()}
	operation, err = r.store.SaveArchiveManifest(ctx, operation, manifest)
	if err != nil {
		t.Fatal(err)
	}
	disposition := archive.Disposition{}
	for _, stage := range []archive.DispositionStage{archive.CleanupIntent, archive.RuntimeRetired, archive.RenameIntent, archive.Renamed} {
		disposition, err = r.store.AdvanceArchiveDisposition(ctx, operation, disposition, archive.Disposition{ArchiveID: archivePlan.ArchiveID, Sequence: disposition.Sequence + 1, Stage: stage})
		if err != nil {
			t.Fatal(err)
		}
	}
	tree := archivePlan.Trees[0]
	if err = os.MkdirAll(filepath.Join(string(tree.Root), "archives"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(filepath.Join(string(tree.Root), tree.SourceRelative), filepath.Join(string(tree.Root), tree.ArchiveRelative)); err != nil {
		t.Fatal(err)
	}
	_, _, err = r.store.FinishRemoval(ctx, retireTask.ID, operation, disposition, archive.Disposition{ArchiveID: archivePlan.ArchiveID, Sequence: disposition.Sequence + 1, Stage: archive.Retired}, guard)
	if err != nil {
		t.Fatal(err)
	}
	if err = guard.Close(); err != nil {
		t.Fatal(err)
	}
	inventory, err := r.store.InventoryState(ctx)
	if err != nil || len(inventory.Apps) != 1 || inventory.Apps[0].Status != target.Absent {
		t.Fatal("missing historical absence", inventory, err)
	}
	r.inventory.snapshot.Apps = target.Known([]target.App{{UDPPublication: target.Observation[target.UDPPublication]{Status: target.Absent}, Name: request.App, Image: target.Observation[target.Image]{Status: target.Absent}, AllocatedHostPort: target.Observation[target.Port]{Status: target.Absent}, QuadletUnits: target.Known([]target.Unit{}), Secrets: target.Known([]target.Secret{})}})
	return candidate.Incarnation, release
}

type initRemovalPrepHost struct {
	store *store.Store
	db    archive.SQLiteDatabase
}

type initRemovalPrepGuard struct {
	guard  *store.SQLiteMutationGuard
	db     archive.SQLiteDatabase
	bundle sqliteprep.StoppedBundle
	schema data.SQLiteSchemaObservation
}

func (h initRemovalPrepHost) Acquire(ctx context.Context, _ sqliteprep.Input, _ sqliteprep.Scope, _ data.QuiescenceFence) (sqliteprep.HostGuard, error) {
	guard, err := h.store.AcquireSQLiteMutationGuard(ctx, h.db.Binding.DatabaseID)
	if err != nil {
		return nil, err
	}
	return &initRemovalPrepGuard{guard: guard, db: h.db}, nil
}

func (g *initRemovalPrepGuard) Observe(ctx context.Context) (sqliteprep.Observation, error) {
	schema := g.schema
	if schema.State == "" {
		schema = data.ObserveSQLiteSchemaWithAllocation(ctx, g.db.Binding, g.db.Definitions, g.db.Allocation)
	}
	return sqliteprep.Observation{Replica: sqliteprep.Stopped, WritersStopped: true, JobsAbsent: true, Owned: true, Schema: schema}, nil
}
func (g *initRemovalPrepGuard) StopWriters(context.Context, sqliteprep.Intent) error { return nil }
func (g *initRemovalPrepGuard) Barrier(context.Context, sqliteprep.Intent, time.Time) (sqliteprep.RemoteSource, error) {
	return sqliteprep.RemoteSource{}, archive.ErrRefused
}
func (g *initRemovalPrepGuard) StopReplica(context.Context, sqliteprep.Intent) error { return nil }
func (g *initRemovalPrepGuard) HoldStopped(ctx context.Context) (sqliteprep.StoppedSource, error) {
	hold, err := g.guard.HoldSource(ctx)
	if err != nil {
		return nil, err
	}
	held, err := openSQLiteSource(g.db.Binding, g.db.Definitions, nil, hold)
	if err != nil {
		_ = hold.Release()
		return nil, err
	}
	g.bundle, err = held.Recheck(ctx)
	if err != nil {
		_ = held.Close()
		return nil, err
	}
	g.schema, err = held.Schema(ctx)
	if err != nil {
		_ = held.Close()
		return nil, err
	}
	return held, nil
}
func (g *initRemovalPrepGuard) Capture(_ context.Context, intent sqliteprep.Intent, _ sqliteprep.StoppedSource, cutoff time.Time) (sqliteprep.SnapshotPlan, error) {
	pointID := intent.Input.PreparationID
	epoch := g.db.Epochs[0]
	point := data.SQLiteRestorePoint{ID: pointID, BindingID: epoch.BindingID, EpochID: epoch.EpochID, Kind: data.RestorePointSnapshot, Schema: g.schema, RecordedAt: cutoff, Snapshot: &data.RestoreSnapshotPoint{ObjectKey: path.Join(epoch.RemotePrefix, "restore-points", pointID, "snapshot.sqlite"), SHA256: strings.Repeat("a", 64), Size: 4096}}
	return sqliteprep.SnapshotPlan{Point: point, Cutoff: cutoff}, nil
}
func (g *initRemovalPrepGuard) Upload(_ context.Context, _ sqliteprep.Intent, plan sqliteprep.SnapshotPlan) (sqliteprep.RemoteSource, error) {
	now := time.Now().UTC()
	point := plan.Point
	point.RecordedAt = now
	return sqliteprep.RemoteSource{Origin: point.ID, Point: point, Cutoff: plan.Cutoff, UploadedAt: now}, nil
}
func (g *initRemovalPrepGuard) Verify(_ context.Context, i sqliteprep.Intent, src sqliteprep.RemoteSource) (restore.SQLiteReceipt, error) {
	now := time.Now().UTC()
	s := src.RestoreSource()
	invariant := "unknown"
	if len(i.Scope.Checks) > 0 {
		invariant = "passed"
	}
	return restore.SQLiteReceipt{OperationID: i.Task.OperationID, Source: s, ToolVersion: restore.SnapshotToolVersion, ObservedAt: now, Schema: restore.SQLiteSchemaObservation{State: restore.VerifiedSchema, Marker: src.Point.Schema.Marker, CatalogSHA256: src.Point.Schema.CatalogSHA256}, IntegrityCheck: "passed", ForeignKeyCheck: "passed", InvariantCheck: invariant, Coverage: &restore.CoverageEvidence{Source: s, CoveredThrough: src.Cutoff}, LossWindow: restore.LossWindow{State: restore.LossBounded, From: src.Cutoff, To: now, Reason: "Independent source-bound coverage proof bounds possible loss; later writes may be absent."}}, nil
}
func (g *initRemovalPrepGuard) OldObject(context.Context, sqliteprep.SnapshotPlan) (sqliteprep.ObjectState, error) {
	return sqliteprep.ObjectAbsent, nil
}
func (g *initRemovalPrepGuard) SQLiteMutationGuard() *store.SQLiteMutationGuard { return g.guard }
func (g *initRemovalPrepGuard) Close() error                                    { return g.guard.Release() }

func prepareInitializedDatabaseForRemoval(t *testing.T, r *deployRig, app string, db archive.SQLiteDatabase) {
	t.Helper()
	ctx := t.Context()
	permit, err := r.store.ReadReplicaPermit(ctx, db.Binding.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot := r.stateRoot
	if err := os.MkdirAll(filepath.Join(stateRoot, "replica-locks"), 0700); err != nil {
		t.Fatal(err)
	}
	if !permit.Replica.Committed {
		binding := permit.Replica
		binding.ConfigContent = "dbs: []\n"
		sum := sha256.Sum256([]byte(binding.ConfigContent))
		binding.ConfigSHA256 = hex.EncodeToString(sum[:])
		binding.ConfigFile = filepath.Join(stateRoot, "replication", string(binding.BindingID), "configs", binding.ConfigSHA256+".yml")
		binding.SocketFile = filepath.Join(stateRoot, "replication", string(binding.BindingID), "control.sock")
		binding.LifetimeLockFile = filepath.Join(stateRoot, "replica-locks", string(binding.BindingID)+".lock")
		binding.UnitSHA256 = strings.Repeat("c", 64)
		binding.CredentialVersion = 1
		binding.CredentialFile = filepath.Join(stateRoot, "credentials/s3/primary/v1.env")
		if err := r.store.CommitReplicaBinding(ctx, binding); err != nil {
			t.Fatal(err)
		}
	}
	expires := time.Now().UTC().Add(2 * time.Hour)
	if err := r.store.SaveCredentialRecord(ctx, store.CredentialRecord{
		ID:            strings.Repeat("e", 32),
		Kind:          "receipt",
		App:           app,
		CredentialRef: db.Epochs[0].Destination.CredentialRef,
		Requester:     r.service.Requester,
		PlanID:        "sha256:" + strings.Repeat("f", 64),
		PlanHash:      "sha256:" + strings.Repeat("f", 64),
		TargetHash:    "sha256:" + strings.Repeat("d", 64),
		PolicyHash:    r.policy.p.Hash(),
		BindingID:     db.Epochs[0].BindingID,
		Destination:   db.Epochs[0].Destination.Reference,
		EpochID:       db.Epochs[0].EpochID,
		Version:       1,
		ReceivedAt:    time.Now().UTC().Add(-time.Minute),
		ExpiresAt:     &expires,
	}); err != nil {
		t.Fatal(err)
	}
	prepID, err := data.NewID()
	if err != nil {
		t.Fatal(err)
	}
	input := sqliteprep.Input{Kind: sqliteprep.PrepareTask, PreparationID: prepID, App: app, DatabaseID: db.Binding.DatabaseID}
	inputID, err := r.store.SaveSQLiteTaskInput(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	op, _, err := r.store.CreateOperation(ctx, ops.Intent{Kind: ops.SQLitePrepare, App: app, SecretRef: inputID}, r.service.Requester, "prep-"+string(db.Binding.DatabaseID))
	if err != nil {
		t.Fatal(err)
	}
	if err = r.store.TransitionOperation(ctx, op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	task := sqliteprep.Task{OperationID: op.ID, Kind: sqliteprep.PrepareTask, Requester: r.service.Requester, App: app, InputSHA256: inputID}
	svc := sqliteprep.Service{
		Journal: r.store.SQLiteObservedPreparationJournal(observeSQLiteLocation, observeSQLiteSchema),
		Host:    initRemovalPrepHost{store: r.store, db: db},
	}
	if _, err := svc.Prepare(ctx, task, input); err != nil {
		t.Fatal("prepare initialized database for removal:", err)
	}
}

func TestInitializationAfterArchiveRetirementAndRecreation(t *testing.T) {
	for _, retainHead := range []bool{false, true} {
		t.Run(fmt.Sprintf("retained-head-%t", retainHead), func(t *testing.T) {
			r, engine, request := incarnationInitializationRig(t)
			initial, err := engine.Plan(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			op := startHostInitOp(t, r.store, initial, "init-before-retire")
			if _, err = engine.Apply(t.Context(), request.App, initial.ID); err != nil {
				t.Fatal(err)
			}
			if err = r.store.TransitionOperation(t.Context(), op.ID, ops.Preflight, ops.Succeeded); err != nil {
				t.Fatal(err)
			}
			old, release := retireInitializedIncarnation(t, r, request)
			prepared, err := r.service.PlanDataPreparation(t.Context(), initializedApp(t, r, request))
			if err != nil {
				t.Fatal(err)
			}
			accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: prepared.PlanID, IdempotencyKey: "recreated-incarnation"}).Data.(jobs.Accepted)
			if err = r.runner.Run(t.Context(), accepted.OperationID); err != nil {
				t.Fatal(err)
			}
			fresh, err := r.store.ActiveDataIncarnation(t.Context(), request.App)
			if err != nil || fresh == old {
				t.Fatal("incarnation reused", err)
			}
			if retainHead {
				commitHostTestRelease(t, r.store, request.App, release, "retained-old-release")
			}
			request.FirstReleasePlan = prepared.PlanID
			_, candidateErr := r.store.InitializationCandidate(t.Context(), request.App, request.FirstReleasePlan)
			if (candidateErr != nil) != retainHead {
				t.Fatalf("retained head refused=%t: %v", retainHead, candidateErr)
			}
			planned, err := engine.Plan(t.Context(), request)
			if retainHead {
				if err == nil {
					t.Fatal("old incarnation head admitted")
				}
				return
			}
			if err != nil {
				t.Fatal("recreated initialization refused", err)
			}
			if planned.Database.IncarnationID != fresh {
				t.Fatal("initialization bound old data")
			}
			op2 := startHostInitOp(t, r.store, planned, "init-after-recreate")
			if _, err = engine.Apply(t.Context(), request.App, planned.ID); err != nil {
				t.Fatal(err)
			}
			if err = r.store.TransitionOperation(t.Context(), op2.ID, ops.Preflight, ops.Succeeded); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInitializationRechecksRetiredRuntimeBeforeApply(t *testing.T) {
	r, engine, request := incarnationInitializationRig(t)
	r.inventory.snapshot.Apps = target.Known([]target.App{{UDPPublication: target.Observation[target.UDPPublication]{Status: target.Absent}, Name: request.App, Image: target.Observation[target.Image]{Status: target.Absent}, AllocatedHostPort: target.Observation[target.Port]{Status: target.Absent}, QuadletUnits: target.Known([]target.Unit{}), Secrets: target.Known([]target.Secret{})}})
	planned, err := engine.Plan(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	(*r.inventory.snapshot.Apps.Value)[0].Image = target.Observation[target.Image]{Status: target.Unknown}
	if _, err = engine.Apply(t.Context(), request.App, planned.ID); err == nil {
		t.Fatal("unknown runtime admitted after review")
	}
	if _, exists, err := r.store.ReadInitOperation(t.Context(), planned.ID); err != nil || exists {
		t.Fatal("refusal claimed initialization", exists, err)
	}
}
