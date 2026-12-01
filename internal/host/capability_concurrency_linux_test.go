//go:build linux

package host

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/logs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/reconcile"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/runnerstorage"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

// noStorageProbeRunner fails immediately if any read-only path invokes
// fuse-overlayfs --version or podman info storage checks.
type noStorageProbeRunner struct {
	t            *testing.T
	onExecute    func(context.Context, localexec.Command) (localexec.Result, error)
	onRunStdout  func(context.Context, string, ...string) (string, error)
	storageCalls int
}

func (r *noStorageProbeRunner) checkForbidden(name string, args []string) {
	if name == runnerstorage.FusePath || strings.HasSuffix(name, "/fuse-overlayfs") || name == "fuse-overlayfs" {
		r.storageCalls++
		r.t.Errorf("read-only path invoked forbidden storage probe: %s %v", name, args)
	}
	if (name == "/usr/bin/podman" || name == "podman") && len(args) > 0 && args[0] == "info" {
		r.storageCalls++
		r.t.Errorf("read-only path invoked forbidden podman info probe: %s %v", name, args)
	}
}

func (r *noStorageProbeRunner) Execute(ctx context.Context, c localexec.Command) (localexec.Result, error) {
	r.checkForbidden(c.Path, c.Args)
	if r.onExecute != nil {
		return r.onExecute(ctx, c)
	}
	return localexec.Result{}, &localexec.Error{Kind: localexec.NotFound}
}

func (r *noStorageProbeRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	r.checkForbidden(name, args)
	if r.onRunStdout != nil {
		return r.onRunStdout(ctx, name, args...)
	}
	return "", &localexec.Error{Kind: localexec.NotFound}
}

func (r *noStorageProbeRunner) CaptureStdout(ctx context.Context, _ int, name string, args ...string) (localexec.Capture, error) {
	r.checkForbidden(name, args)
	if r.onRunStdout != nil {
		out, err := r.onRunStdout(ctx, name, args...)
		return localexec.Capture{Stdout: out}, err
	}
	return localexec.Capture{}, &localexec.Error{Kind: localexec.NotFound}
}

func testRunnerUID(t *testing.T) uint32 {
	t.Helper()
	uid := os.Geteuid()
	if uid < 0 || uid > math.MaxUint32 {
		t.Fatalf("uid %d out of uint32 range", uid)
	}
	return uint32(uid) // #nosec G115 -- OS uid fits uint32 after bounds check.
}

func holdSQLiteWriteTxAndLocks(t *testing.T, state *store.Store, stateDir string) func() {
	t.Helper()
	launch, err := state.AcquireLaunchLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	hostLock, err := state.AcquireHostLock(t.Context())
	if err != nil {
		_ = launch.Release()
		t.Fatal(err)
	}
	writerDB, err := sql.Open("sqlite", filepath.Join(stateDir, "control.db"))
	if err != nil {
		_ = hostLock.Release()
		_ = launch.Release()
		t.Fatal(err)
	}
	if _, err := writerDB.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		_ = writerDB.Close()
		_ = hostLock.Release()
		_ = launch.Release()
		t.Fatal(err)
	}
	return func() {
		_, _ = writerDB.Exec("ROLLBACK")
		_ = writerDB.Close()
		_ = hostLock.Release()
		_ = launch.Release()
	}
}

func TestReadOnlyOperationsSucceedUnderSQLiteWriteTxAndHeldLocksWithoutStorageProbes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// 1. Deployed app fixture for status, logs, operation, inventory, readiness, diagnose,
	//    deploy_state, deploy_checkpoint, deploy_operation, and dry-run reconcile.
	dir := t.TempDir()
	// #nosec G302 -- Private state directory owned by test runner.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	r := newDeployRigAt(t, dir)
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "ro-concurrency-key"}).Data.(jobs.Accepted)
	if err := r.runner.Run(ctx, accepted.OperationID); err != nil {
		t.Fatal(err)
	}
	appSpec, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	runner := &noStorageProbeRunner{
		t: t,
		onExecute: func(_ context.Context, c localexec.Command) (localexec.Result, error) {
			if strings.HasSuffix(c.Path, "podman") && len(c.Args) > 1 && c.Args[1] == "inspect" {
				return localexec.Result{Stdout: `{"id":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","name":"systemd-hello","unit":"hello.service","driver":"k8s-file"}`}, nil
			}
			if strings.HasSuffix(c.Path, "podman") && len(c.Args) > 1 && c.Args[1] == "logs" {
				return localexec.Result{Stdout: "2026-12-01T12:00:00.000000000Z hello-log-line\n"}, nil
			}
			return localexec.Result{}, &localexec.Error{Kind: localexec.NotFound}
		},
	}

	release := holdSQLiteWriteTxAndLocks(t, r.store, dir)
	defer release()

	readOnlyInv := func(_ context.Context, st *store.Store) (dispatch.Inventory, error) {
		copyInv := *r.inventory
		if st != nil {
			copyInv.store = st
		} else {
			ro, err := store.OpenReadOnly(ctx, dir)
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { _ = ro.Close() })
			copyInv.store = ro
		}
		return &copyInv, nil
	}
	deps := readOnlyDeps{
		runner:        enrolledRunner{uid: testRunnerUID(t), home: t.TempDir(), stateDir: dir},
		authenticated: "deploy",
		loader:        r.policy,
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return r.service.Requester, nil },
		execRunner:    runner,
		images:        r.images,
		inventory:     readOnlyInv,
	}

	// Passive status
	statusRT, err := composeReadOnlyRuntime(ctx, "status", deps)
	if err != nil {
		t.Fatalf("status runtime open failed under write tx + locks: %v", err)
	}
	report, err := statusRT.Apps.Status(ctx, "hello")
	_ = statusRT.Close()
	if err != nil || len(report.Apps) != 1 || report.Apps[0].App != "hello" {
		t.Fatalf("status failed under write tx + locks: %+v %v", report, err)
	}

	// Owned logs
	logInv, err := readOnlyInv(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	logLines, err := (logs.Reader{Inventory: logInv, Executor: runner}).Read(ctx, logs.Request{App: "hello", Tail: 10})
	if err != nil || len(logLines) != 1 || logLines[0].Message != "hello-log-line" {
		t.Fatalf("owned logs failed under write tx + locks: %+v %v", logLines, err)
	}

	// Operation lookup
	opStatus, err := (metadataStatus{dir: dir}).Operation(ctx, accepted.OperationID, 0)
	if err != nil || opStatus.Operation.State != ops.Succeeded {
		t.Fatalf("operation lookup failed under write tx + locks: %+v %v", opStatus, err)
	}

	// Inventory control read
	ctrlInv, err := readControlInventory(ctx, dir)
	if err != nil || ctrlInv.Generation != 1 || len(ctrlInv.Apps) != 1 {
		t.Fatalf("inventory control read failed under write tx + locks: %+v %v", ctrlInv, err)
	}

	// Readiness control read
	readinessCtrl, err := (readinessControl{dir: dir}).Control(ctx)
	if err != nil || readinessCtrl.State != "current" {
		t.Fatalf("readiness control failed under write tx + locks: %+v %v", readinessCtrl, err)
	}

	// Diagnose read
	diagReader, _ := diagnosticReaders(dir, &inventory.Collector{Runner: runner})
	names, err := diagReader.(diagnose.Reader).Store.AppNames(ctx)
	if err != nil || len(names) != 1 || names[0] != "hello" {
		t.Fatalf("diagnose store read failed under write tx + locks: %v %v", names, err)
	}

	// deploy_state
	deployStateRT, err := composeReadOnlyRuntime(ctx, "deploy_state", deps)
	if err != nil {
		t.Fatalf("deploy_state runtime failed: %v", err)
	}
	ds, err := deployStateRT.Planner.(dispatch.DeploymentReader).DeploymentState(ctx, appSpec)
	_ = deployStateRT.Close()
	if err != nil || ds.ReviewHash == "" {
		t.Fatalf("deploy_state failed under write tx + locks: %+v %v", ds, err)
	}

	// deploy_checkpoint
	checkpointRT, err := composeReadOnlyRuntime(ctx, "deploy_checkpoint", deps)
	if err != nil {
		t.Fatalf("deploy_checkpoint runtime failed: %v", err)
	}
	cp, err := checkpointRT.Planner.(dispatch.DeploymentCheckpointReader).DeploymentCheckpoint(ctx, appSpec, dispatch.DeploymentCheckpointArgs{Spec: r.spec, PlanID: planned.PlanID, Step: "release"})
	_ = checkpointRT.Close()
	if err != nil || cp.Planned == nil || cp.Planned.PlanID != planned.PlanID {
		t.Fatalf("deploy_checkpoint failed under write tx + locks: %+v %v", cp, err)
	}

	// deploy_operation
	deployOpRT, err := composeReadOnlyRuntime(ctx, "deploy_operation", deps)
	if err != nil {
		t.Fatalf("deploy_operation runtime failed: %v", err)
	}
	do, err := deployOpRT.Planner.(dispatch.DeploymentOperationReader).DeploymentOperation(ctx, dispatch.DeploymentOperationQuery{Kind: ops.Deploy, PlanID: planned.PlanID, Key: "ro-concurrency-key"})
	_ = deployOpRT.Close()
	if err != nil || do.OperationID != accepted.OperationID {
		t.Fatalf("deploy_operation failed under write tx + locks: %+v %v", do, err)
	}

	// Dry-run reconcile
	previewRT, err := composePreviewRuntime(ctx, previewDeps{
		runner:        deps.runner,
		authenticated: "deploy",
		loader:        r.policy,
		loadKey:       deps.loadKey,
		loadRequester: deps.loadRequester,
		execRunner:    runner,
	})
	if err != nil {
		t.Fatalf("preview runtime failed under write tx + locks: %v", err)
	}
	previewReport, err := previewRT.Reconciler.DryRun(ctx)
	_ = previewRT.Close()
	if err != nil || !previewReport.DryRun || len(previewReport.Outcomes) != 0 {
		t.Fatalf("dry-run reconcile failed under write tx + locks: %+v %v", previewReport, err)
	}
	if _, err := previewRT.Reconciler.Reconcile(ctx); result.Classify(err).Code() != result.DispatchOperationRefused {
		t.Fatalf("preview reconciler allowed non-dry-run reconcile: %v", err)
	}

	// 2. sqlite_backup_status under BEGIN IMMEDIATE + held locks
	t.Run("sqlite_backup_status", func(t *testing.T) {
		prepRig, _, _, _ := connectedPreparationRig(t)
		prepPlan := prepRig.call(t, "data_prepare_plan", dispatch.PlanArgs{Spec: prepRig.spec}).Data.(dispatch.Planned)
		prepOp := prepRig.call(t, "apply", dispatch.ApplyArgs{PlanID: prepPlan.PlanID, IdempotencyKey: "prep-status-ro"}).Data.(jobs.Accepted)
		if err := prepRig.runner.Run(ctx, prepOp.OperationID); err != nil {
			t.Fatal(err)
		}
		releasePrep := holdSQLiteWriteTxAndLocks(t, prepRig.store, prepRig.stateRoot)
		defer releasePrep()
		statusReader := newSQLiteBackupStatusReader(prepRig.stateRoot).(*sqliteBackupStatusReader)
		statusReader.policy = prepRig.policy
		statusReader.executor = runner
		statusReader.probe = func(context.Context, restore.Destination, restore.Credentials) restore.RemoteProbe {
			return restore.RemoteProbe{State: restore.RemoteNotChecked, ObservedAt: time.Now().UTC()}
		}
		status, err := statusReader.SQLiteBackupStatus(ctx, dispatch.SQLiteBackupStatusArgs{App: "hello", Database: "main"})
		if err != nil || status.App != "hello" || status.Database != "main" {
			t.Fatalf("sqlite_backup_status failed under write tx + locks: %+v %v", status, err)
		}
	})

	// 3. archive_status under BEGIN IMMEDIATE + held locks
	t.Run("archive_status", func(t *testing.T) {
		h, p, _, _ := retainedHostFixture(t)
		releaseArchive := holdSQLiteWriteTxAndLocks(t, h.service.Store, h.stateRoot)
		defer releaseArchive()
		archDeps := readOnlyDeps{
			runner:        enrolledRunner{uid: testRunnerUID(t), home: h.home, stateDir: h.stateRoot},
			authenticated: "deploy",
			loader:        h.service.Policy,
			loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
			loadRequester: func(context.Context, string) (string, error) { return p.Requester, nil },
			execRunner:    runner,
			inventory:     func(context.Context, *store.Store) (dispatch.Inventory, error) { return h.service.Inventory, nil },
		}
		rt, err := composeReadOnlyRuntime(ctx, "archive_status", archDeps)
		if err != nil {
			t.Fatalf("archive_status runtime failed under write tx + locks: %v", err)
		}
		defer func() { _ = rt.Close() }()
		view, err := rt.PublicArchiveMaintenance.ArchiveStatus(ctx, dispatch.ArchiveMaintenanceStatusArgs{ArchiveID: p.ArchiveID})
		if err != nil || view.ArchiveID != p.ArchiveID {
			t.Fatalf("archive_status failed under write tx + locks: %+v %v", view, err)
		}
	})

	// 4. sqlite_retire_inspect under BEGIN IMMEDIATE + held locks
	t.Run("sqlite_retire_inspect", func(t *testing.T) {
		rig := newRemovalHostRig(t)
		p, err := rig.service.Plan(ctx, "hello")
		if err != nil {
			t.Fatal(err)
		}
		releaseRetire := holdSQLiteWriteTxAndLocks(t, rig.prep.state, rig.prep.root)
		defer releaseRetire()
		retireDeps := readOnlyDeps{
			runner:        enrolledRunner{uid: testRunnerUID(t), home: rig.host.home, stateDir: rig.prep.root},
			authenticated: "deploy",
			loader:        rig.host.service.Policy,
			loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
			loadRequester: func(context.Context, string) (string, error) { return p.Requester, nil },
			execRunner:    runner,
			inventory:     func(context.Context, *store.Store) (dispatch.Inventory, error) { return rig.inventory, nil },
		}
		rt, err := composeReadOnlyRuntime(ctx, "sqlite_retire_inspect", retireDeps)
		if err != nil {
			t.Fatalf("sqlite_retire_inspect runtime failed under write tx + locks: %v", err)
		}
		defer func() { _ = rt.Close() }()
		// A planned-only retirement has no archive operation yet, so Inspect returns
		// archive.ErrRecovery after opening OpenReadOnly without touching host/launch locks!
		_, inspectErr := rt.SQLiteRetire.InspectSQLiteArchive(ctx, dispatch.SQLiteRetireInspectArgs{ArchiveID: p.ArchiveID})
		if inspectErr != nil && !errors.Is(inspectErr, archive.ErrRecovery) {
			t.Fatalf("unexpected sqlite_retire_inspect error under write tx + locks: %v", inspectErr)
		}
	})

	if runner.storageCalls != 0 {
		t.Fatalf("read-only operations invoked %d storage probes", runner.storageCalls)
	}
}

func TestPassiveEmptyDirReadOnlyAndDeploymentReviewRefusal(t *testing.T) {
	ctx := t.Context()
	emptyDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(emptyDir, 0700); err != nil {
		t.Fatal(err)
	}
	rig := newDeployRig(t)
	snap := rig.inventory.snapshot
	snap.Generation = target.Known(uint64(0))
	emptyInv := func(context.Context, *store.Store) (dispatch.Inventory, error) {
		return staticSnapshotInventory{snap}, nil
	}
	deps := readOnlyDeps{
		runner:        enrolledRunner{uid: testRunnerUID(t), home: t.TempDir(), stateDir: emptyDir},
		authenticated: "deploy",
		loader:        rig.policy,
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return rig.service.Requester, nil },
		execRunner:    localexec.ExecRunner{},
		images:        rig.images,
		inventory:     emptyInv,
	}

	// Passive status succeeds on a valid empty 0700 directory without creating any files.
	rt, err := composeReadOnlyRuntime(ctx, "status", deps)
	if err != nil {
		t.Fatalf("status failed on valid empty dir: %v", err)
	}
	report, err := rt.Apps.Status(ctx, "")
	if err != nil || len(report.Apps) != 0 {
		t.Fatalf("empty dir status = %+v %v", report, err)
	}
	if _, err := rt.Apps.Status(ctx, "hello"); result.Classify(err).Code() != result.AppNotFound {
		t.Fatalf("empty dir named status = %v, want app_not_found", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify zero files created and mode unchanged.
	entries, err := os.ReadDir(emptyDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("passive empty-dir read created files: %v %v", entries, err)
	}
	info, err := os.Stat(emptyDir)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("passive empty-dir read altered mode: %v %v", info, err)
	}

	// Deployment review MUST refuse on uninitialized empty dir.
	if _, err := composeReadOnlyRuntime(ctx, "deploy_state", deps); err == nil {
		t.Fatal("deploy_state opened uninitialized empty directory")
	}
	if _, err := composeReadOnlyRuntime(ctx, "deploy_checkpoint", deps); err == nil {
		t.Fatal("deploy_checkpoint opened uninitialized empty directory")
	}

	// Non-private empty directory refuses without chmodding it.
	// #nosec G302 -- Deliberately non-private directory fixture.
	if err := os.Chmod(emptyDir, 0750); err != nil {
		t.Fatal(err)
	}
	if _, err := composeReadOnlyRuntime(ctx, "status", deps); err == nil {
		t.Fatal("status accepted non-private 0750 empty directory")
	}
	info, err = os.Stat(emptyDir)
	if err != nil || info.Mode().Perm() != 0750 {
		t.Fatalf("passive read chmodded non-private directory: %v %v", info, err)
	}
}

type staticSnapshotInventory struct{ snap target.Snapshot }

func (s staticSnapshotInventory) Collect(context.Context) (target.Snapshot, error) {
	return s.snap, nil
}

func TestFreshlyEnrolledHostOrderStatusLogsDeployStatePlanApply(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Step 0: enrollment initializes the control store via store.Initialize.
	if err := store.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	r := newDeployRigAt(t, dir)
	appSpec, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	readOnlyInv := func(_ context.Context, st *store.Store) (dispatch.Inventory, error) {
		copyInv := *r.inventory
		if st != nil {
			copyInv.store = st
		} else {
			ro, err := store.OpenReadOnly(ctx, dir)
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { _ = ro.Close() })
			copyInv.store = ro
		}
		return &copyInv, nil
	}
	deps := readOnlyDeps{
		runner:        enrolledRunner{uid: testRunnerUID(t), home: t.TempDir(), stateDir: dir},
		authenticated: "deploy",
		loader:        r.policy,
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return r.service.Requester, nil },
		execRunner:    &noStorageProbeRunner{t: t},
		images:        r.images,
		inventory:     readOnlyInv,
	}

	// 1. status on freshly enrolled host
	statusRT, err := composeReadOnlyRuntime(ctx, "status", deps)
	if err != nil {
		t.Fatalf("1. status open failed: %v", err)
	}
	emptyReport, err := statusRT.Apps.Status(ctx, "")
	_ = statusRT.Close()
	if err != nil || len(emptyReport.Apps) != 0 {
		t.Fatalf("1. status on fresh host = %+v %v", emptyReport, err)
	}

	// 2. logs on freshly enrolled host (cleanly refuses unowned app without creating files)
	logInv, err := readOnlyInv(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (logs.Reader{Inventory: logInv, Executor: &noStorageProbeRunner{t: t}}).Read(ctx, logs.Request{App: "hello", Tail: 10}); result.Classify(err).Code() != result.LogsOwnershipRefused {
		t.Fatalf("2. logs on fresh host = %v, want logs_ownership_refused", err)
	}

	// 3. deploy_state on freshly enrolled host
	dsRT, err := composeReadOnlyRuntime(ctx, "deploy_state", deps)
	if err != nil {
		t.Fatalf("3. deploy_state open failed: %v", err)
	}
	ds, err := dsRT.Planner.(dispatch.DeploymentReader).DeploymentState(ctx, appSpec)
	_ = dsRT.Close()
	if err != nil || ds.ReviewHash == "" {
		t.Fatalf("3. deploy_state on fresh host = %+v %v", ds, err)
	}

	// 4. first plan on freshly enrolled host
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	if planned.Kind != plan.Create || planned.PlanID == "" {
		t.Fatalf("4. first plan = %+v", planned)
	}

	// 5. first apply on freshly enrolled host
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fresh-first-apply"}).Data.(jobs.Accepted)
	if err := r.runner.Run(ctx, accepted.OperationID); err != nil {
		t.Fatalf("5. first apply failed: %v", err)
	}

	// 6. read-only status reflects the newly deployed app
	postStatusRT, err := composeReadOnlyRuntime(ctx, "status", deps)
	if err != nil {
		t.Fatalf("6. post-deploy status open failed: %v", err)
	}
	postReport, err := postStatusRT.Apps.Status(ctx, "hello")
	_ = postStatusRT.Close()
	if err != nil || len(postReport.Apps) != 1 || postReport.Apps[0].Drift.State != "in_sync" {
		t.Fatalf("6. post-deploy status = %+v %v", postReport, err)
	}
	_ = apps.Report{}
	_ = reconcile.Report{}
}
