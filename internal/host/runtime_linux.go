//go:build linux

package host

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/appfiles"
	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/logs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/podman"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/registryauth"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/secrets"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

func Open(ctx context.Context, authenticated string) (_ *Runtime, err error) {
	runner, err := enrolledIdentity()
	if err != nil {
		return nil, err
	}
	session, err := localexec.NewSession(localexec.ExecRunner{}, runner.uid, runner.home, time.Minute)
	if err != nil {
		return nil, refuseStart(ops.StartRuntime, err)
	}
	if err = validateRunnerStorage(ctx, session); err != nil {
		return nil, refuseStart(ops.StartRunnerStorage, err)
	}
	pullSession, err := session.WithTimeout(podman.PullTimeout)
	if err != nil {
		return nil, err
	}
	stateDir := runner.stateDir
	gated, err := openState(ctx, stateDir, stateMutating)
	if err != nil {
		if result.HasCode(err, result.HostVersionMismatch) {
			return nil, err
		}
		return nil, refuseStart(ops.StartControlStore, err)
	}
	state := gated.Store
	closers := []func() error{gated.Close}
	defer func() {
		if err != nil {
			err = errors.Join(err, closeRuntimeResources(closers))
		}
	}()
	loader := DiskPolicy{}
	_, err = loader.Load(ctx)
	if err != nil {
		return nil, refuseStart(ops.StartPolicy, err)
	}
	key, err := readInventoryKey(ctx)
	if err != nil {
		return nil, err
	}
	collector := inventory.Collector{FS: inventory.HostFS{}, Runner: localexec.ExecRunner{}, IdentityKey: key, StateInventory: state.InventoryState, OperationState: state.OperationInventoryState}
	runtimeSystemd := systemd.New(session)
	units := lazyUnits{home: runner.home, validator: quadletValidator{}}
	manager, err := caddy.NewManager("/etc/caddy/brine", caddyValidator{session}, caddyReloader{runtimeSystemd})
	if err != nil {
		return nil, err
	}
	closers = append(closers, manager.Close)
	requester, err := readEnrolledRequester(ctx, authenticated)
	if err != nil {
		return nil, err
	}
	service := Service{Data: DataFacts{StateRoot: stateDir, Store: state, Runner: localexec.ExecRunner{}, ExcludedRoots: PersistentExcludedRoots(runner.home, stateDir)}, Store: state, Inventory: collector, Policy: loader, Images: Registry{}, Requester: requester}
	permits, err := OpenPermits(ctx)
	if err != nil {
		return nil, err
	}
	closers = append(closers, permits.Close)
	preparation := DataPreparation{Runner: localexec.ExecRunner{}, State: state, StateRoot: stateDir, Home: runner.home, Permits: permits.Reader, Publisher: replication.ArtifactPublisher{StateRoot: stateDir, UnitRoot: filepath.Join(runner.home, ".config/systemd/user")}, Services: replication.NewServices(session).WithStateRoot(stateDir), Units: runtimeSystemd, RegistryAuth: registryauth.RunnerAuthFile(runner.uid)}
	engine := apply.Executor{UDPReservations: state, UDPChecks: udpProof{store: state, inventory: collector}, PersistentData: preparation, WriterStarts: DataWriterStarts{Store: state}, Compatibility: DataCompatibility{Store: state}, Journal: state, Releases: releases{state}, Plans: state, Podman: podman.NewWithPullSession(session, pullSession).WithRegistryAuth(registryauth.RunnerAuthFile(runner.uid)), Systemd: runtimeSystemd, Units: units, Files: appfiles.Store{Home: runner.home}, Health: policyHealth{loader: loader}, Routes: apply.GenerationRoutes{
		Manager: manager,
		Main:    func(ctx context.Context) ([]byte, error) { return trustedRead(ctx, "/etc/caddy/Caddyfile", 1<<20) },
		Site: func(d policy.Desired, port target.Port) (caddy.Site, error) {
			p, err := loader.Load(context.Background())
			if err != nil {
				return caddy.Site{}, err
			}
			return caddy.NewSite(App(d), p, spec.Port(port))
		},
	}}
	reconciler := newReconciler(service, engine, runtimeSystemd)
	logReader := logs.Reader{Inventory: collector, Executor: localexec.ExecRunner{}}
	appService := apps.Service{Data: service.Data, Store: state, Inventory: collector, Probe: apps.HTTPProbe{}, LoadPolicy: loader.Load}
	secretService := secrets.Service{Store: state, Podman: podman.New(session), LoadPolicy: loader.Load, Requester: requester}
	rotation := backupcredentials.Rotator{Journal: rotationJournal{state: state}, Host: replicaRotation{state: state, stateRoot: stateDir, home: runner.home, services: replication.NewServices(session).WithStateRoot(stateDir), units: runtimeSystemd, permits: permits.Reader}}
	taskJobs := jobs.Service{Store: state, Launcher: systemd.NewJobLauncher(session, runner.uid), Requester: requester}
	r := &Runtime{BackupCredentials: credentialOperations{service: service, stateRoot: stateDir, jobs: taskJobs}, Config: appService, Secrets: secretService, Reconciler: reconciler, Inventory: collector, Planner: service, Jobs: jobs.Service{Store: state, Launcher: systemd.NewJobLauncher(session, runner.uid), Requester: requester}, Runner: jobs.Runner{Recovery: recoveryJob(reconciler), Reconciler: runnerReconciler{reconciler}, Store: state, Executor: Executor{Service: service, Engine: engine}, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.CredentialActivation: credentialTaskHandler(service, stateDir, rotation), ops.RestoreTest: restoreTaskHandler(state, stateDir)}}, Apps: appService, Logs: logReader, Diagnose: diagnose.Reader{Inventory: collector, Store: state, Logs: logReader, Runner: localexec.ExecRunner{}, FS: inventory.HostFS{}, MinimumFreeDiskBytes: func(ctx context.Context) (uint64, error) {
		p, err := loader.Load(ctx)
		if err != nil {
			return 0, err
		}
		return p.MinimumFreeDiskBytes(), nil
	}}}
	sqlitePreparation := sqlitePreparations{service: service, jobs: taskJobs, host: sqlitePreparationHost{policy: service.Policy, identity: collector.Identity, state: state, stateRoot: stateDir, home: runner.home, session: session, executor: localexec.ExecRunner{}}}
	r.SQLitePreparation = sqlitePreparation
	r.Runner.TaskHandlers[ops.SQLitePrepare] = sqlitePreparation.task(sqliteprep.PrepareTask)
	r.Runner.TaskHandlers[ops.SQLitePrepareAbandon] = sqlitePreparation.task(sqliteprep.AbandonTask)
	r.Archives = newArchiveService(service, stateDir, runner.home, session, localexec.ExecRunner{}, engine.Routes.(apply.RemovalRoutes), units)
	wireSQLiteRemoval(r, appService, r.Archives, taskJobs, state)
	archiveAdapter := r.Archives.Host.(archiveHost)
	r.ArchiveMaintenance = archive.MaintenanceService{Journal: state, Host: archiveAdapter, Requester: requester, Authorize: r.Archives.Authorize, Lock: r.Archives.Lock}
	r.ArchiveCredentials = backupcredentials.ArchiveService{Requester: requester, Journal: state, Files: backupcredentials.Files{Root: filepath.Join(stateDir, "credentials")}, Scope: archiveAdapter.archiveCredentialScope, Lock: r.Archives.Lock}
	publicArchive := newPublicArchiveMaintenance(r.ArchiveMaintenance, r.ArchiveCredentials)
	r.PublicArchiveMaintenance = publicArchive
	initEngine := dataInitializationService(service, stateDir)
	initTasks := jobs.Service{Store: state, Launcher: systemd.NewJobLauncher(session, runner.uid), Requester: requester}
	initTasks.Requester = initEngine.Requester.String()
	r.DataInitialization = initializationOperations{engine: initEngine, tasks: initTasks}
	r.Runner.TaskHandlers[ops.DataInitApply] = initializationTask(service, stateDir)
	initialization := initializationReconciler{Reconciler: reconciler, service: service, stateRoot: stateDir}
	r.Reconciler = initialization
	r.Runner.Recovery = initialization.recoveryJob()

	r.Authorize = service.Authorize
	r.close = func() error { return closeRuntimeResources(closers) }
	return r, nil
}
func regexpRequester(s string) bool {
	return strings.HasPrefix(s, "deploy:") && len(s) == len("deploy:")+64 && digestPattern.MatchString("sha256:"+strings.TrimPrefix(s, "deploy:"))
}

type caddyValidator struct{ session localexec.Session }

func (v caddyValidator) Validate(ctx context.Context, path string) error {
	_, err := v.session.Execute(ctx, "caddy", []string{"validate", "--adapter", "caddyfile", "--config", path}, nil, false)
	return err
}
func (v caddyValidator) Adapt(ctx context.Context, path string) ([]byte, error) {
	out, err := v.session.Execute(ctx, "caddy", []string{"adapt", "--adapter", "caddyfile", "--config", path}, nil, false)
	return []byte(out.Stdout), err
}

type caddyReloader struct{ adapter systemd.Adapter }

func (r caddyReloader) Reload(ctx context.Context) error { return r.adapter.ReloadCaddy(ctx) }

type quadletValidator struct{}

func (quadletValidator) Validate(ctx context.Context, candidate quadlet.Candidate) error {
	out, err := (localexec.ExecRunner{}).Execute(ctx, localexec.Command{Path: "/usr/lib/systemd/system-generators/podman-system-generator", Args: []string{"--user", "--dryrun"}, Env: []string{"QUADLET_UNIT_DIRS=" + candidate.Directory}, Timeout: 10 * time.Second})
	if err != nil || out.Truncated {
		return errors.New("host: Quadlet validation failed")
	}
	if !strings.Contains(out.Stdout, "---"+strings.TrimSuffix(candidate.UnitName, ".container")+".service---") {
		return errors.New("host: generated service missing")
	}
	return nil
}

type policyHealth struct {
	loader    PolicyLoader
	transport http.RoundTripper // Nil uses the forced loopback transport.
}

// Check requires the policy hash of d before and after the probe. An operator
// edits the policy without the host lock, and a probe can wait for minutes.
func (h policyHealth) Check(ctx context.Context, d policy.Desired, port target.Port, routed bool) error {
	p, err := h.approved(ctx, d)
	if err != nil {
		return err
	}
	if err := (apply.HTTPHealth{CaddyPort: p.CaddyPort(), Transport: h.transport}).Check(ctx, d, port, routed); err != nil {
		return err
	}
	_, err = h.approved(ctx, d)
	return err
}

func (h policyHealth) approved(ctx context.Context, d policy.Desired) (policy.Policy, error) {
	p, err := h.loader.Load(ctx)
	if err != nil {
		return policy.Policy{}, err
	}
	if p.Hash() != d.PolicyHash || p.CaddyPort() == 0 {
		return policy.Policy{}, errors.New("host: health policy drift")
	}
	return p, nil
}

type lazyUnits struct {
	home      string
	validator quadlet.Validator
}

func (u lazyUnits) withManager(fn func(*quadlet.Manager) error) error {
	m, err := quadlet.NewManager(u.home, u.validator)
	if err != nil {
		return err
	}
	defer m.Close()
	return fn(m)
}
func (u lazyUnits) VerifyCurrent(ctx context.Context, name string, hashes ...string) error {
	return quadlet.VerifyCurrent(ctx, u.home, name, hashes...)
}
func (u lazyUnits) Stage(ctx context.Context, unit quadlet.Unit) error {
	return u.withManager(func(m *quadlet.Manager) error { return m.Stage(ctx, unit) })
}
func (u lazyUnits) Install(ctx context.Context, unit quadlet.Unit, old string) error {
	return u.withManager(func(m *quadlet.Manager) error { return m.Install(ctx, unit, old) })
}
func (u lazyUnits) Rollback(ctx context.Context, name, installed, previous string) error {
	return u.withManager(func(m *quadlet.Manager) error { return m.Rollback(ctx, name, installed, previous) })
}

func NewInventory(ctx context.Context) (*inventory.Collector, error) {
	runner, err := enrolledIdentity()
	if err != nil {
		return nil, err
	}
	key, err := readInventoryKey(ctx)
	if err != nil {
		return nil, err
	}
	return inventoryCollector(key, runner.stateDir), nil
}

func inventoryCollector(key []byte, stateDir string) *inventory.Collector {
	return &inventory.Collector{FS: inventory.HostFS{}, Runner: localexec.ExecRunner{}, IdentityKey: key, StateInventory: func(ctx context.Context) (target.ControlInventory, error) { return readControlInventory(ctx, stateDir) }}
}

func (u lazyUnits) VerifyRemove(ctx context.Context, name, hash string) error {
	return u.withManager(func(m *quadlet.Manager) error { return m.VerifyRemove(ctx, name, hash) })
}

// Remove and RemoveArchived delete the app's delivered files once its unit,
// the only reader of those files, is gone.
func (u lazyUnits) Remove(ctx context.Context, name, hash string) error {
	if err := u.withManager(func(m *quadlet.Manager) error { return m.Remove(ctx, name, hash) }); err != nil {
		return err
	}
	u.removeFiles(ctx, name)
	return nil
}

// removeFiles is best effort and outside the removal outcome. The store is a
// cache of plan bytes that nothing reads once the unit is gone, so a failure
// must not strand a removal or archive retirement. A leftover entry is
// harmless: a later deploy of the same name verifies or replaces it and its
// commit prunes the rest.
func (u lazyUnits) removeFiles(ctx context.Context, name string) {
	_ = appfiles.Store{Home: u.home}.Remove(ctx, strings.TrimSuffix(name, ".container"))
}

func diagnosticMinimumFreeDiskBytes(ctx context.Context) (uint64, error) {
	p, err := (DiskPolicy{}).Load(ctx)
	if err != nil {
		return 0, err
	}
	return p.MinimumFreeDiskBytes(), nil
}

func (u lazyUnits) VerifyArchiveRemove(ctx context.Context, name, hash string) error {
	return u.withManager(func(m *quadlet.Manager) error { return m.VerifyArchiveRemove(ctx, name, hash) })
}
func (u lazyUnits) RemoveArchived(ctx context.Context, name, hash string) error {
	if err := u.withManager(func(m *quadlet.Manager) error { return m.RemoveArchived(ctx, name, hash) }); err != nil {
		return err
	}
	u.removeFiles(ctx, name)
	return nil
}

func (u lazyUnits) InspectArchiveRemove(ctx context.Context, name, hash string) (bool, error) {
	return quadlet.InspectArchiveRemove(ctx, u.home, name, hash)
}

func closeRuntimeResources(closers []func() error) error {
	var failures []error
	for i := len(closers) - 1; i >= 0; i-- {
		failures = append(failures, closers[i]())
	}
	return errors.Join(failures...)
}
