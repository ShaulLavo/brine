//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/podman"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/reconcile"
	"github.com/ShaulLavo/brine/internal/registryauth"
	"github.com/ShaulLavo/brine/internal/replicapermits"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

// A preview cannot invent absent lock files. Report that limitation rather than
// weakening the launcher/host fence or writing a file in order to inspect it.
type readOnlyReconciler struct{ inner dispatch.ReconcileOperations }

func (r readOnlyReconciler) DryRun(ctx context.Context) (reconcile.Report, error) {
	report, err := r.inner.DryRun(ctx)
	if errors.Is(err, os.ErrNotExist) {
		return controlPreview{"preview_unavailable"}.DryRun(ctx)
	}
	return report, err
}
func (readOnlyReconciler) Reconcile(context.Context) (reconcile.Report, error) {
	return reconcile.Report{}, result.New(result.DispatchOperationRefused, nil)
}

type hostExecRunner interface {
	localexec.Executor
	localexec.Runner
	localexec.CaptureRunner
}

type enrolledRunner struct {
	uid      uint32
	home     string
	stateDir string
}

func enrolledIdentity() (enrolledRunner, error) {
	identity, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil || identity.Username != "brine" || identity.HomeDir != "/home/brine" || os.Geteuid() == 0 {
		return enrolledRunner{}, result.New(result.DispatchOperationRefused, nil)
	}
	uid, err := strconv.ParseUint(identity.Uid, 10, 32)
	if err != nil {
		return enrolledRunner{}, err
	}
	return enrolledRunner{
		uid:      uint32(uid),
		home:     identity.HomeDir,
		stateDir: filepath.Join(identity.HomeDir, ".local/state/brine"),
	}, nil
}

func readEnrolledRequester(ctx context.Context, authenticated string) (string, error) {
	if authenticated != "deploy" {
		return "", nil
	}
	raw, err := trustedRead(ctx, RequesterPath, 256)
	if err != nil {
		return "", err
	}
	requester := strings.TrimSpace(string(raw))
	if !regexpRequester(requester) {
		return "", errors.New("host: invalid requester identity")
	}
	return requester, nil
}

func readInventoryKey(ctx context.Context) ([]byte, error) {
	key, err := trustedRead(ctx, "/etc/ssh/brine/inventory-key", 32)
	if err != nil || len(key) != 32 {
		return nil, result.New(result.DependencyMissing, nil)
	}
	return key, nil
}

func readOnlyNoOpLock(context.Context) (func() error, error) {
	return func() error { return nil }, nil
}

type previewDeps struct {
	runner        enrolledRunner
	authenticated string
	loader        PolicyLoader
	loadKey       func(context.Context) ([]byte, error)
	loadRequester func(context.Context, string) (string, error)
	execRunner    hostExecRunner
	images        ImageResolver
	inventory     func(context.Context, *store.Store) (dispatch.Inventory, error)
	systemd       systemd.Adapter
	podman        podman.Adapter
	services      apply.ReplicaServices
	data          PersistentFacts
}

// OpenPreview opens a lock-free, read-only reconciliation preview runtime without
// storage probes, Caddy mutator, or host/launch locks.
func OpenPreview(ctx context.Context, authenticated string) (*Runtime, error) {
	runner, err := enrolledIdentity()
	if err != nil {
		return nil, err
	}
	return composePreviewRuntime(ctx, previewDeps{
		runner:        runner,
		authenticated: authenticated,
		loader:        DiskPolicy{},
		loadKey:       readInventoryKey,
		loadRequester: readEnrolledRequester,
		execRunner:    localexec.ExecRunner{},
		images:        Registry{},
	})
}

func composePreviewRuntime(ctx context.Context, deps previewDeps) (_ *Runtime, err error) {
	read, err := openPreviewState(ctx, deps.runner.stateDir)
	if err != nil || read.previewStore == nil {
		return read, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, read.Close())
		}
	}()
	if _, err = deps.loader.Load(ctx); err != nil {
		return nil, result.New(result.DependencyMissing, err)
	}
	requester, err := deps.loadRequester(ctx, deps.authenticated)
	if err != nil {
		return nil, err
	}
	session, err := localexec.NewSession(deps.execRunner, deps.runner.uid, deps.runner.home, time.Minute)
	if err != nil {
		return nil, result.New(result.DependencyMissing, err)
	}
	state := read.previewStore
	collector, err := buildPreviewInventory(ctx, deps, state)
	if err != nil {
		return nil, err
	}
	runtimeSystemd := deps.systemd
	if runtimeSystemd == nil {
		runtimeSystemd = systemd.New(session)
	}
	runtimePodman := deps.podman
	if runtimePodman == nil {
		runtimePodman = podman.New(session).WithRegistryAuth(registryauth.RunnerAuthFile(deps.runner.uid))
	}
	replicaServices := deps.services
	if replicaServices == nil {
		replicaServices = previewReplicaServices{services: replication.NewServices(session)}
	}
	images := deps.images
	if images == nil {
		images = Registry{}
	}
	dataReader := deps.data
	if dataReader == nil {
		dataReader = DataFacts{
			StateRoot:     deps.runner.stateDir,
			Store:         state,
			Runner:        deps.execRunner,
			ExcludedRoots: PersistentExcludedRoots(deps.runner.home, deps.runner.stateDir),
		}
	}
	service := Service{
		Data:      dataReader,
		Store:     state,
		Inventory: collector,
		Policy:    deps.loader,
		Images:    images,
		Requester: requester,
	}
	permits := replicapermits.StorePermits{
		State:   state,
		Configs: replication.DiskConfigs{},
		Writers: writerEvidence{
			Operations: replicapermits.Operations{Units: runtimeSystemd},
			Home:       deps.runner.home,
		},
	}
	preparation := DataPreparation{
		Runner:    deps.execRunner,
		State:     state,
		StateRoot: deps.runner.stateDir,
		Home:      deps.runner.home,
		Permits:   permits,
		Services:  replicaServices,
		Units:     runtimeSystemd,
		// Same runner auth file as app pulls.
		RegistryAuth: registryauth.RunnerAuthFile(deps.runner.uid),
	}
	engine := apply.Executor{
		UDPReservations: state,
		PersistentData:  preparation,
		WriterStarts:    DataWriterStarts{Store: state},
		Compatibility:   DataCompatibility{Store: state},
		Journal:         state,
		Releases:        releases{state},
		Plans:           state,
		Podman:          runtimePodman,
		Systemd:         runtimeSystemd,
		Units:           previewUnits{home: deps.runner.home},
		Health:          policyHealth{loader: deps.loader},
	}
	if udpCollector, ok := collector.(udpProofCollector); ok {
		engine.UDPChecks = udpProof{store: state, inventory: udpCollector}
	}
	reconciler := newReconciler(service, engine, runtimeSystemd)
	return &Runtime{
		Inventory:  collector,
		Reconciler: readOnlyReconciler{reconciler},
		Authorize:  service.Authorize,
		close:      read.Close,
	}, nil
}

func buildPreviewInventory(ctx context.Context, deps previewDeps, state *store.Store) (dispatch.Inventory, error) {
	if deps.inventory != nil {
		return deps.inventory(ctx, state)
	}
	key, err := deps.loadKey(ctx)
	if err != nil {
		return nil, err
	}
	return &inventory.Collector{
		FS:             inventory.HostFS{},
		Runner:         deps.execRunner,
		IdentityKey:    key,
		StateInventory: state.InventoryState,
		OperationState: state.OperationInventoryState,
	}, nil
}

type previewReplicaServices struct {
	services *replication.Services
}

func (previewReplicaServices) Start(context.Context, string) error {
	return replication.ErrPermit
}
func (previewReplicaServices) Stop(context.Context, string) error {
	return replication.ErrPermit
}
func (previewReplicaServices) ReplicaReady(context.Context, string) (bool, error) {
	return false, replication.ErrPermit
}
func (s previewReplicaServices) ReplicaStopped(ctx context.Context, name string) (bool, error) {
	return s.services.ReplicaStopped(ctx, name)
}

type previewUnits struct{ home string }

func (u previewUnits) VerifyCurrent(ctx context.Context, name string, hashes ...string) error {
	return quadlet.VerifyCurrent(ctx, u.home, name, hashes...)
}
func (previewUnits) Stage(context.Context, quadlet.Unit) error {
	return result.New(result.DispatchOperationRefused, nil)
}
func (previewUnits) Install(context.Context, quadlet.Unit, string) error {
	return result.New(result.DispatchOperationRefused, nil)
}
func (previewUnits) Rollback(context.Context, string, string, string) error {
	return result.New(result.DispatchOperationRefused, nil)
}
func (u previewUnits) VerifyRemove(ctx context.Context, name, hash string) error {
	return quadlet.VerifyRemove(ctx, u.home, name, hash)
}
func (previewUnits) Remove(context.Context, string, string) error {
	return result.New(result.DispatchOperationRefused, nil)
}
func (u previewUnits) VerifyArchiveRemove(ctx context.Context, name, hash string) error {
	return quadlet.VerifyArchiveRemove(ctx, u.home, name, hash)
}
func (previewUnits) RemoveArchived(context.Context, string, string) error {
	return result.New(result.DispatchOperationRefused, nil)
}
func (u previewUnits) InspectArchiveRemove(ctx context.Context, name, hash string) (bool, error) {
	return quadlet.InspectArchiveRemove(ctx, u.home, name, hash)
}

type readOnlyDeps struct {
	runner        enrolledRunner
	authenticated string
	loader        PolicyLoader
	loadKey       func(context.Context) ([]byte, error)
	loadRequester func(context.Context, string) (string, error)
	execRunner    hostExecRunner
	images        ImageResolver
	inventory     func(context.Context, *store.Store) (dispatch.Inventory, error)
}

func openReadOnlyRuntime(ctx context.Context, op, authenticated string) (*Runtime, error) {
	runner, err := enrolledIdentity()
	if err != nil {
		return nil, err
	}
	return composeReadOnlyRuntime(ctx, op, readOnlyDeps{
		runner:        runner,
		authenticated: authenticated,
		loader:        DiskPolicy{},
		loadKey:       readInventoryKey,
		loadRequester: readEnrolledRequester,
		execRunner:    localexec.ExecRunner{},
		images:        Registry{},
	})
}

func composeReadOnlyRuntime(ctx context.Context, op string, deps readOnlyDeps) (*Runtime, error) {
	switch op {
	case "status":
		return composeReadOnlyStatus(ctx, deps)
	case "deploy_operation":
		return composeReadOnlyDeployOperation(ctx, deps)
	case "deploy_state", "deploy_checkpoint":
		return composeReadOnlyDeployReview(ctx, deps)
	case "archive_status":
		return composeReadOnlyArchiveStatus(ctx, deps)
	case "sqlite_retire_inspect":
		return composeReadOnlySQLiteRetireInspect(ctx, deps)
	default:
		return nil, result.New(result.DispatchOperationRefused, nil)
	}
}

func composeReadOnlyStatus(ctx context.Context, deps readOnlyDeps) (*Runtime, error) {
	passive, err := openPassiveState(ctx, deps.runner.stateDir)
	if err != nil {
		return nil, wrapStateOpenError(err, result.DependencyMissing)
	}
	collector, err := buildPassiveInventory(ctx, deps, passive)
	if err != nil {
		return nil, errors.Join(err, passive.Close())
	}
	service := apps.Service{Store: passive, Inventory: collector, Probe: apps.HTTPProbe{}}
	return &Runtime{
		Inventory: collector,
		Apps:      readOnlyAppStatus{service},
		close:     passive.Close,
	}, nil
}

func buildPassiveInventory(ctx context.Context, deps readOnlyDeps, passive passiveControlStore) (dispatch.Inventory, error) {
	if deps.inventory != nil {
		var st *store.Store
		if gated, ok := passive.(*gatedStore); ok {
			st = gated.Store
		}
		return deps.inventory(ctx, st)
	}
	return newReadOnlyInventoryCollector(ctx, deps.loadKey, deps.execRunner, passive.InventoryState)
}

func newReadOnlyInventoryCollector(
	ctx context.Context,
	loadKey func(context.Context) ([]byte, error),
	execRunner hostExecRunner,
	stateInventory func(context.Context) (target.ControlInventory, error),
) (dispatch.Inventory, error) {
	key, err := loadKey(ctx)
	if err != nil {
		return nil, err
	}
	return &inventory.Collector{
		FS:             inventory.HostFS{},
		Runner:         execRunner,
		IdentityKey:    key,
		StateInventory: stateInventory,
	}, nil
}

func composeReadOnlyDeployOperation(ctx context.Context, deps readOnlyDeps) (*Runtime, error) {
	requester, err := deps.loadRequester(ctx, deps.authenticated)
	if err != nil {
		return nil, err
	}
	state, err := openState(ctx, deps.runner.stateDir, stateReadOnly)
	if err != nil {
		return nil, wrapStateOpenError(err, result.DependencyMissing)
	}
	service := Service{Store: state.Store, Requester: requester}
	return &Runtime{
		Planner: readOnlyDeploymentPlanner{service},
		close:   state.Close,
	}, nil
}

func composeReadOnlyDeployReview(ctx context.Context, deps readOnlyDeps) (*Runtime, error) {
	requester, err := deps.loadRequester(ctx, deps.authenticated)
	if err != nil {
		return nil, err
	}
	state, err := openState(ctx, deps.runner.stateDir, stateReadOnly)
	if err != nil {
		return nil, wrapStateOpenError(err, result.DependencyMissing)
	}
	if _, err := deps.loader.Load(ctx); err != nil {
		return nil, errors.Join(result.New(result.DependencyMissing, err), state.Close())
	}
	collector, err := buildReadOnlyInventory(ctx, deps, state.Store)
	if err != nil {
		return nil, errors.Join(err, state.Close())
	}
	service := Service{
		Data:      DataFacts{StateRoot: deps.runner.stateDir, Store: state.Store, Runner: deps.execRunner, ExcludedRoots: PersistentExcludedRoots(deps.runner.home, deps.runner.stateDir)},
		Store:     state.Store,
		Inventory: collector,
		Policy:    deps.loader,
		Images:    deps.images,
		Requester: requester,
	}
	return &Runtime{
		Inventory: collector,
		Planner:   readOnlyDeploymentPlanner{service},
		close:     state.Close,
	}, nil
}

func composeReadOnlyArchiveStatus(ctx context.Context, deps readOnlyDeps) (*Runtime, error) {
	service, session, closeState, err := openReadOnlyArchiveService(ctx, deps)
	if err != nil {
		return nil, err
	}
	adapter := archiveHost{
		service:   service,
		stateRoot: deps.runner.stateDir,
		session:   session,
		executor:  deps.execRunner,
		home:      deps.runner.home,
	}
	maintenance := archive.MaintenanceService{
		Journal:   service.Store,
		Host:      adapter,
		Requester: service.Requester,
		Authorize: func(ctx context.Context) error { _, err := deps.loader.Load(ctx); return err },
		Lock:      readOnlyNoOpLock,
	}
	return &Runtime{
		Inventory:                service.Inventory,
		PublicArchiveMaintenance: readOnlyArchiveStatus{maintenance},
		close:                    closeState,
	}, nil
}

func composeReadOnlySQLiteRetireInspect(ctx context.Context, deps readOnlyDeps) (*Runtime, error) {
	service, session, closeState, err := openReadOnlyArchiveService(ctx, deps)
	if err != nil {
		return nil, err
	}
	workflow := newSQLiteRetireInspector(service, deps.runner.stateDir, deps.runner.home, session, deps.execRunner)
	retire := sqliteRetireOperations{
		workflow: workflow,
		jobs:     jobs.Service{Requester: service.Requester},
		state:    service.Store,
	}
	return &Runtime{
		Inventory:    service.Inventory,
		SQLiteRetire: readOnlySQLiteRetire{retire},
		close:        closeState,
	}, nil
}

func newSQLiteRetireInspector(service Service, stateRoot, home string, session localexec.Session, execRunner hostExecRunner) archive.Service {
	adapter := archiveHost{
		service:   service,
		stateRoot: stateRoot,
		session:   session,
		executor:  execRunner,
		home:      home,
		units:     previewUnits{home: home},
		removal:   true,
	}
	return archive.Service{
		Journal:   service.Store,
		Host:      adapter,
		Requester: service.Requester,
		Authorize: func(ctx context.Context) error { _, err := service.Policy.Load(ctx); return err },
		Lock:      readOnlyNoOpLock,
	}
}

func openReadOnlyArchiveService(ctx context.Context, deps readOnlyDeps) (Service, localexec.Session, func() error, error) {
	requester, err := deps.loadRequester(ctx, deps.authenticated)
	if err != nil {
		return Service{}, localexec.Session{}, nil, err
	}
	state, err := openState(ctx, deps.runner.stateDir, stateReadOnly)
	if err != nil {
		return Service{}, localexec.Session{}, nil, wrapStateOpenError(err, result.DependencyMissing)
	}
	if _, err := deps.loader.Load(ctx); err != nil {
		return Service{}, localexec.Session{}, nil, errors.Join(result.New(result.DependencyMissing, err), state.Close())
	}
	collector, err := buildReadOnlyInventory(ctx, deps, state.Store)
	if err != nil {
		return Service{}, localexec.Session{}, nil, errors.Join(err, state.Close())
	}
	session, err := localexec.NewSession(deps.execRunner, deps.runner.uid, deps.runner.home, time.Minute)
	if err != nil {
		return Service{}, localexec.Session{}, nil, errors.Join(result.New(result.DependencyMissing, err), state.Close())
	}
	service := Service{
		Store:     state.Store,
		Inventory: collector,
		Policy:    deps.loader,
		Requester: requester,
	}
	return service, session, state.Close, nil
}

func buildReadOnlyInventory(ctx context.Context, deps readOnlyDeps, state *store.Store) (dispatch.Inventory, error) {
	if deps.inventory != nil {
		return deps.inventory(ctx, state)
	}
	key, err := deps.loadKey(ctx)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return inventoryCollector(key, deps.runner.stateDir), nil
	}
	return &inventory.Collector{
		FS:             inventory.HostFS{},
		Runner:         deps.execRunner,
		IdentityKey:    key,
		StateInventory: state.InventoryState,
	}, nil
}

// openMetadataPlanRuntime opens current-only read/write control metadata and
// read-only inventory for saved-plan operations without storage probes, Caddy
// mutator, or startup permits.
func openMetadataPlanRuntime(ctx context.Context, _ string, authenticated string) (*Runtime, error) {
	runner, err := enrolledIdentity()
	if err != nil {
		return nil, err
	}
	return composeMetadataPlanRuntime(ctx, runner, authenticated)
}

func composeMetadataPlanRuntime(ctx context.Context, runner enrolledRunner, authenticated string) (_ *Runtime, err error) {
	session, err := localexec.NewSession(localexec.ExecRunner{}, runner.uid, runner.home, time.Minute)
	if err != nil {
		return nil, result.New(result.DependencyMissing, err)
	}
	state, err := openState(ctx, runner.stateDir, stateMutating)
	if err != nil {
		return nil, wrapStateOpenError(err, result.DependencyMissing)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, state.Close())
		}
	}()
	loader := DiskPolicy{}
	if _, err = loader.Load(ctx); err != nil {
		return nil, result.New(result.DependencyMissing, err)
	}
	key, err := readInventoryKey(ctx)
	if err != nil {
		return nil, err
	}
	requester, err := readEnrolledRequester(ctx, authenticated)
	if err != nil {
		return nil, err
	}
	collector := inventory.Collector{
		FS:             inventory.HostFS{},
		Runner:         localexec.ExecRunner{},
		IdentityKey:    key,
		StateInventory: state.InventoryState,
		OperationState: state.OperationInventoryState,
	}
	service := Service{
		Data:      DataFacts{StateRoot: runner.stateDir, Store: state.Store, Runner: localexec.ExecRunner{}, ExcludedRoots: PersistentExcludedRoots(runner.home, runner.stateDir)},
		Store:     state.Store,
		Inventory: collector,
		Policy:    loader,
		Images:    Registry{},
		Requester: requester,
	}
	units := lazyUnits{home: runner.home, validator: quadletValidator{}}
	workflow := newArchiveService(service, runner.stateDir, runner.home, session, localexec.ExecRunner{}, nil, units)
	adapter := workflow.Host.(archiveHost)
	adapter.removal = true
	workflow.Host = adapter
	removal := sqliteRetireOperations{workflow: workflow, state: state.Store}
	appService := apps.Service{
		PersistentRemoval: removal.plan,
		Data:              service.Data,
		Store:             state.Store,
		Inventory:         collector,
		Probe:             apps.HTTPProbe{},
		LoadPolicy:        loader.Load,
	}
	archiveCreds := backupcredentials.ArchiveService{
		Requester: requester,
		Journal:   state.Store,
		Files:     backupcredentials.Files{Root: filepath.Join(runner.stateDir, "credentials")},
		Scope:     adapter.archiveCredentialScope,
		Lock:      workflow.Lock,
	}
	initEngine := dataInitializationService(service, runner.stateDir)
	return &Runtime{
		Inventory:                collector,
		Planner:                  service,
		Apps:                     appService,
		Config:                   appService,
		BackupCredentials:        credentialOperations{service: service, stateRoot: runner.stateDir},
		DataInitialization:       initializationOperations{engine: initEngine},
		PublicArchiveMaintenance: newPublicArchiveMaintenance(archive.MaintenanceService{}, archiveCreds),
		Authorize:                service.Authorize,
		close:                    state.Close,
	}, nil
}

type metadataSubmitDeps struct {
	runner        enrolledRunner
	authenticated string
	loader        PolicyLoader
	loadKey       func(context.Context) ([]byte, error)
	loadRequester func(context.Context, string) (string, error)
	execRunner    hostExecRunner
	launcher      jobs.Launcher
	inventory     func(context.Context, *store.Store) (dispatch.Inventory, error)
}

// openMetadataSubmitRuntime opens current-only read/write control metadata and
// the transient job launcher for detached submissions without initializing the
// deploy runtime, storage probes, Caddy mutator, or startup permits.
func openMetadataSubmitRuntime(ctx context.Context, op, authenticated string) (*Runtime, error) {
	if op == "restore_test" {
		return openRestoreSubmitRuntime(ctx, authenticated)
	}
	runner, err := enrolledIdentity()
	if err != nil {
		return nil, err
	}
	return composeMetadataSubmitRuntime(ctx, op, metadataSubmitDeps{
		runner:        runner,
		authenticated: authenticated,
		loader:        DiskPolicy{},
		loadKey:       readInventoryKey,
		loadRequester: readEnrolledRequester,
		execRunner:    localexec.ExecRunner{},
	})
}

func openRestoreSubmitRuntime(ctx context.Context, authenticated string) (*Runtime, error) {
	if authenticated != "deploy" {
		return nil, result.New(result.DispatchOperationRefused, nil)
	}
	runner, err := enrolledIdentity()
	if err != nil {
		return nil, err
	}
	service, state, err := openMetadataJobs(ctx, runner.stateDir, true)
	if err != nil {
		return nil, err
	}
	return &Runtime{
		RestoreTests: restoreSubmitter{jobs: service},
		Authorize:    metadataAuthorizer(service.Requester, state.Store),
		close:        state.Close,
	}, nil
}

func composeMetadataSubmitRuntime(ctx context.Context, op string, deps metadataSubmitDeps) (_ *Runtime, err error) {
	session, err := localexec.NewSession(deps.execRunner, deps.runner.uid, deps.runner.home, time.Minute)
	if err != nil {
		return nil, result.New(result.DependencyMissing, err)
	}
	state, err := openState(ctx, deps.runner.stateDir, stateMutating)
	if err != nil {
		return nil, wrapStateOpenError(err, result.DependencyMissing)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, state.Close())
		}
	}()
	if _, err = deps.loader.Load(ctx); err != nil {
		return nil, result.New(result.DependencyMissing, err)
	}
	requester, err := deps.loadRequester(ctx, deps.authenticated)
	if err != nil {
		return nil, err
	}
	service := Service{Store: state.Store, Policy: deps.loader, Requester: requester}
	launcher := deps.launcher
	if launcher == nil {
		launcher = systemd.NewJobLauncher(session, deps.runner.uid)
	}
	taskJobs := jobs.Service{Store: state.Store, Launcher: launcher, Requester: requester}
	r := &Runtime{
		Jobs:      sqliteRetireOperations{jobs: taskJobs, state: state.Store},
		Authorize: service.Authorize,
		close:     state.Close,
	}
	switch op {
	case "data_init_apply":
		initEngine := dataInitializationService(service, deps.runner.stateDir)
		initTasks := jobs.Service{Store: state.Store, Launcher: launcher, Requester: initEngine.Requester.String()}
		r.DataInitialization = initializationOperations{engine: initEngine, tasks: initTasks}
	case "sqlite_prepare", "sqlite_prepare_abandon":
		r.SQLitePreparation = sqlitePreparations{service: service, jobs: taskJobs}
	case "sqlite_retire_resolve":
		collector, colErr := buildSubmitInventory(ctx, deps, state.Store)
		if colErr != nil {
			return nil, colErr
		}
		service.Inventory = collector
		workflow := newSQLiteRetireInspector(service, deps.runner.stateDir, deps.runner.home, session, deps.execRunner)
		r.SQLiteRetire = sqliteRetireOperations{workflow: workflow, jobs: taskJobs, state: state.Store}
	}
	return r, nil
}

func buildSubmitInventory(ctx context.Context, deps metadataSubmitDeps, state *store.Store) (dispatch.Inventory, error) {
	if deps.inventory != nil {
		return deps.inventory(ctx, state)
	}
	return newReadOnlyInventoryCollector(ctx, deps.loadKey, deps.execRunner, state.InventoryState)
}

func metadataAuthorizer(requester string, state *store.Store) dispatch.Authorization {
	return func(ctx context.Context, _ dispatch.Class) error {
		if requester == "" {
			return result.New(result.DispatchOperationRefused, nil)
		}
		if state == nil {
			return result.New(result.DependencyMissing, nil)
		}
		return ctx.Err()
	}
}

type readOnlyAppStatus struct{ apps.Service }

func (readOnlyAppStatus) Rollback(context.Context, string, string) (apps.RollbackPlan, error) {
	return apps.RollbackPlan{}, result.New(result.DispatchOperationRefused, nil)
}

type readOnlyDeploymentPlanner struct{ Service }

func (readOnlyDeploymentPlanner) Plan(context.Context, spec.App) (dispatch.Planned, error) {
	return dispatch.Planned{}, result.New(result.DispatchOperationRefused, nil)
}
func (readOnlyDeploymentPlanner) PlanDataPreparation(context.Context, spec.App) (dispatch.Planned, error) {
	return dispatch.Planned{}, result.New(result.DispatchOperationRefused, nil)
}

type readOnlyArchiveStatus struct{ maintenance archive.MaintenanceService }

func (o readOnlyArchiveStatus) ArchiveStatus(ctx context.Context, a dispatch.ArchiveMaintenanceStatusArgs) (archive.MaintenanceStatus, error) {
	return o.maintenance.Status(ctx, a.ArchiveID)
}
func (readOnlyArchiveStatus) PlanArchiveCredentials(context.Context, dispatch.ArchiveCredentialPlanArgs) (backupcredentials.ArchivePlan, error) {
	return backupcredentials.ArchivePlan{}, result.New(result.DispatchOperationRefused, nil)
}
func (readOnlyArchiveStatus) SetArchiveCredentials(context.Context, dispatch.ArchiveCredentialSetArgs) (backupcredentials.ArchiveReceipt, error) {
	return backupcredentials.ArchiveReceipt{}, result.New(result.DispatchOperationRefused, nil)
}

type readOnlySQLiteRetire struct{ operations sqliteRetireOperations }

func (o readOnlySQLiteRetire) InspectSQLiteArchive(ctx context.Context, a dispatch.SQLiteRetireInspectArgs) (archive.Inspection, error) {
	return o.operations.InspectSQLiteArchive(ctx, a)
}
func (readOnlySQLiteRetire) ResolveSQLiteArchive(context.Context, dispatch.SQLiteRetireResolveArgs) (jobs.Accepted, error) {
	return jobs.Accepted{}, result.New(result.DispatchOperationRefused, nil)
}
