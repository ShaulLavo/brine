package host

import (
	"context"

	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/logs"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

type ServerFactory struct {
	version            string
	authenticated      string
	openReadOnly       func(context.Context, string, string) (*Runtime, error)
	previewOpen        func(context.Context, string) (*Runtime, error)
	openMetadataPlan   func(context.Context, string, string) (*Runtime, error)
	openMetadataSubmit func(context.Context, string, string) (*Runtime, error)
	openHostMutating   func(context.Context, string) (*Runtime, error)
	inventory          func(context.Context) (dispatch.Inventory, error)
	readinessInventory func(context.Context) (dispatch.Inventory, error)
	closeRuntime       func() error
	diagnosticStateDir string
}

func NewServerFactory(version, capturedMarker string) *ServerFactory {
	return &ServerFactory{
		version:            version,
		authenticated:      capturedMarker,
		openReadOnly:       openReadOnlyRuntime,
		previewOpen:        OpenPreview,
		openMetadataPlan:   openMetadataPlanRuntime,
		openMetadataSubmit: openMetadataSubmitRuntime,
		openHostMutating:   Open,
		inventory:          func(ctx context.Context) (dispatch.Inventory, error) { return NewInventory(ctx) },
		readinessInventory: newReadinessInventory,
		diagnosticStateDir: "/home/brine/.local/state/brine",
	}
}

func (f *ServerFactory) Build(ctx context.Context, op string) (*dispatch.Server, error) {
	capability, ok := dispatch.ResolveCapability(ctx, op)
	if !ok {
		return nil, result.New(result.DispatchOperationRefused, nil)
	}
	if capability == dispatch.CapabilityPure {
		return nil, nil
	}
	if f.authenticated != "deploy" {
		return nil, result.New(result.DispatchOperationRefused, nil)
	}
	switch capability {
	case dispatch.CapabilityReadOnly:
		return f.buildReadOnly(ctx, op)
	case dispatch.CapabilityMetadataPlan:
		return f.buildRuntime(ctx, op, f.openMetadataPlan)
	case dispatch.CapabilityMetadataSubmit:
		return f.buildRuntime(ctx, op, f.openMetadataSubmit)
	case dispatch.CapabilityHostMutating:
		return f.buildHostMutating(ctx)
	default:
		return nil, result.New(result.DispatchOperationRefused, nil)
	}
}

func (f *ServerFactory) buildReadOnly(ctx context.Context, op string) (*dispatch.Server, error) {
	switch op {
	case "operation":
		return dispatch.NewServer(f.version, nil).WithJobs(metadataStatus{dir: f.diagnosticStateDir}, nil), nil
	case "sqlite_backup_status":
		server := dispatch.NewServer(f.version, nil)
		server.SQLiteBackupStatus = newSQLiteBackupStatusReader(f.diagnosticStateDir)
		return server, nil
	case "readiness":
		server := dispatch.NewServer(f.version, nil)
		server.Readiness = readinessReader(f.diagnosticStateDir, f.readinessInventory)
		return server, nil
	case "inventory", "diagnose", "logs":
		return f.buildInventoryReadOnly(ctx, op)
	case "reconcile":
		return f.buildPreview(ctx)
	default:
		return f.buildRuntime(ctx, op, f.openReadOnly)
	}
}

func (f *ServerFactory) buildInventoryReadOnly(ctx context.Context, op string) (*dispatch.Server, error) {
	if f.inventory == nil {
		return nil, result.New(result.DependencyMissing, nil)
	}
	collector, err := f.inventory(ctx)
	if err != nil {
		return nil, err
	}
	collector = readOnlyInventoryCollector(f.diagnosticStateDir, collector)
	server := dispatch.NewServer(f.version, collector)
	if op == "diagnose" {
		server.Diagnose, server.Logs = diagnosticReaders(f.diagnosticStateDir, collector)
	}
	return server, nil
}

func (f *ServerFactory) buildPreview(ctx context.Context) (*dispatch.Server, error) {
	if f.previewOpen == nil {
		return nil, result.New(result.DependencyMissing, nil)
	}
	runtime, err := f.previewOpen(ctx, f.authenticated)
	if err != nil {
		return nil, err
	}
	f.closeRuntime = runtime.Close
	server := dispatch.NewServer(f.version, runtime.Inventory).WithJobs(nil, runtime.Authorize)
	server.Reconciler = runtime.Reconciler
	return server, nil
}

func (f *ServerFactory) buildHostMutating(ctx context.Context) (*dispatch.Server, error) {
	if f.openHostMutating == nil {
		return nil, result.New(result.DependencyMissing, nil)
	}
	runtime, err := f.openHostMutating(ctx, f.authenticated)
	if err != nil {
		return nil, err
	}
	f.closeRuntime = runtime.Close
	return serverFromRuntime(f.version, runtime), nil
}

func (f *ServerFactory) buildRuntime(ctx context.Context, op string, opener func(context.Context, string, string) (*Runtime, error)) (*dispatch.Server, error) {
	if opener == nil {
		return nil, result.New(result.DependencyMissing, nil)
	}
	runtime, err := opener(ctx, op, f.authenticated)
	if err != nil {
		return nil, err
	}
	f.closeRuntime = runtime.Close
	return serverFromRuntime(f.version, runtime), nil
}

func serverFromRuntime(version string, runtime *Runtime) *dispatch.Server {
	server := dispatch.NewServer(version, runtime.Inventory).WithJobs(runtime.Jobs, runtime.Authorize)
	server.Reconciler = runtime.Reconciler
	server.Planner = runtime.Planner
	server.Apps = runtime.Apps
	server.Config = runtime.Config
	server.Secrets = runtime.Secrets
	server.RestoreTests = runtime.RestoreTests
	server.SQLitePreparation = runtime.SQLitePreparation
	server.SQLiteRetire = runtime.SQLiteRetire
	server.ArchiveMaintenance = runtime.PublicArchiveMaintenance
	server.BackupCredentials = runtime.BackupCredentials
	server.DataInitialization = runtime.DataInitialization
	server.Logs = runtime.Logs
	server.Diagnose = runtime.Diagnose
	return server
}

func (f *ServerFactory) Close() error {
	if f.closeRuntime != nil {
		return f.closeRuntime()
	}
	return nil
}

func readOnlyInventoryCollector(dir string, collector dispatch.Inventory) dispatch.Inventory {
	hostCollector, ok := collector.(*inventory.Collector)
	if !ok {
		return collector
	}
	readCollector := *hostCollector
	readCollector.StateInventory = func(ctx context.Context) (target.ControlInventory, error) { return readControlInventory(ctx, dir) }
	return &readCollector
}

// Diagnosis has no mutation runtime or preview fencing. DiskStore opens each
// bounded read through openPassiveState so empty or unavailable state never
// mutates the filesystem.
func diagnosticReaders(dir string, collector dispatch.Inventory) (dispatch.DiagnosticReader, dispatch.LogReader) {
	collector = readOnlyInventoryCollector(dir, collector)
	logReader := logs.Reader{Inventory: collector, Executor: localexec.ExecRunner{}}
	reader := diagnose.Reader{Inventory: collector, Store: diagnose.DiskStore{Open: func(ctx context.Context) (diagnose.OpenedStore, error) {
		return openPassiveState(ctx, dir)
	}}, Logs: logReader, Runner: localexec.ExecRunner{}, FS: inventory.HostFS{}, MinimumFreeDiskBytes: diagnosticMinimumFreeDiskBytes}
	return reader, logReader
}
