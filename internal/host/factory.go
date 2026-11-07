package host

import (
	"context"

	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/logs"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

type ServerFactory struct {
	version            string
	authenticated      string
	open               func(context.Context, string) (*Runtime, error)
	previewOpen        func(context.Context, string) (*Runtime, error)
	inventory          func(context.Context) (dispatch.Inventory, error)
	readinessInventory func(context.Context) (dispatch.Inventory, error)
	closeRuntime       func() error
	diagnosticStateDir string
}

func NewServerFactory(version, capturedMarker string) *ServerFactory {
	factory := newServerFactory(version, capturedMarker, Open, func(ctx context.Context) (dispatch.Inventory, error) { return NewInventory(ctx) })
	factory.readinessInventory = newReadinessInventory
	return factory
}
func newServerFactory(version, marker string, open func(context.Context, string) (*Runtime, error), inventory func(context.Context) (dispatch.Inventory, error)) *ServerFactory {
	return &ServerFactory{version: version, authenticated: marker, open: open, previewOpen: OpenPreview, inventory: inventory, readinessInventory: inventory, diagnosticStateDir: "/home/brine/.local/state/brine"}
}
func (f *ServerFactory) Build(ctx context.Context, op string) (*dispatch.Server, error) {
	if _, ok := dispatch.ClassOf(op); !ok {
		return nil, result.New(result.DispatchOperationRefused, nil)
	}
	if op == "ping" {
		return nil, nil
	}
	if f.authenticated != "deploy" {
		return nil, result.New(result.DispatchOperationRefused, nil)
	}
	if op == "operation" {
		return dispatch.NewServer(f.version, nil).WithJobs(metadataStatus{dir: f.diagnosticStateDir}, nil), nil
	}
	if op == "restore_test" {
		server := dispatch.NewServer(f.version, nil)
		server.RestoreTests = newRestoreTests(f.diagnosticStateDir)
		return server, nil
	}
	if op == "native_material_status" {
		server := dispatch.NewServer(f.version, nil)
		server.NativeMaterial = nativeMaterialStatusReader{stateDir: f.diagnosticStateDir}
		return server, nil
	}
	if op == "sqlite_backup_status" {
		server := dispatch.NewServer(f.version, nil)
		server.SQLiteBackupStatus = newSQLiteBackupStatusReader(f.diagnosticStateDir)
		return server, nil
	}
	if op == "native_backup_status" {
		server := dispatch.NewServer(f.version, nil)
		server.NativeBackupStatus = nativeBackupStatusReader{stateDir: f.diagnosticStateDir}
		return server, nil
	}
	if op == "native_point" {
		server := dispatch.NewServer(f.version, nil)
		server.NativePoints = nativePointInspection{stateDir: f.diagnosticStateDir}
		return server, nil
	}
	if op == "readiness" {
		server := dispatch.NewServer(f.version, nil)
		server.Readiness = readinessReader(f.diagnosticStateDir, f.readinessInventory)
		return server, nil
	}
	if op == "inventory" || op == "diagnose" {
		collector, err := f.inventory(ctx)
		if err != nil {
			return nil, err
		}
		server := dispatch.NewServer(f.version, collector)
		if op == "diagnose" {
			server.Diagnose, server.Logs = diagnosticReaders(f.diagnosticStateDir, collector)
		}
		return server, nil
	}
	open := f.open
	if op == "reconcile" && dispatch.IsReconcilePreview(ctx) {
		open = f.previewOpen
	}
	runtime, err := open(ctx, f.authenticated)
	if err != nil {
		return nil, err
	}
	f.closeRuntime = runtime.Close
	server := dispatch.NewServer(f.version, runtime.Inventory).WithJobs(runtime.Jobs, runtime.Authorize)
	server.Reconciler = runtime.Reconciler
	server.Planner = runtime.Planner
	server.Apps = runtime.Apps
	server.Config = runtime.Config
	server.Secrets = runtime.Secrets
	server.NativeBackupResolution = runtime.NativeBackupResolution
	server.NativeBackups = runtime.NativeBackups
	server.SQLitePreparation = runtime.SQLitePreparation
	server.Drops = runtime.Drops
	server.ModulePublications = runtime.ModulePublications
	server.NativeBackupStatus = runtime.NativeBackupStatus
	server.NativeBackupPolicy = runtime.NativeBackupPolicy
	server.NativeRecovery = runtime.NativeRecovery
	server.NativeMaterial = runtime.NativeMaterial
	server.CDN = runtime.CDN
	server.NativeLiveRestore = runtime.NativeLiveRestore
	server.NativeRetire = runtime.NativeRetire
	server.ArchiveMaintenance = runtime.PublicArchiveMaintenance
	server.BackupCredentials = runtime.BackupCredentials
	server.DataInitialization = runtime.DataInitialization
	server.Logs = runtime.Logs
	server.Diagnose = runtime.Diagnose
	return server, nil
}
func (f *ServerFactory) Close() error {
	if f.closeRuntime != nil {
		return f.closeRuntime()
	}
	return nil
}

// Diagnosis has no mutation runtime or preview fencing. DiskStore opens each
// bounded read with OpenReadOnly so unavailable state remains a partial report.
func diagnosticReaders(dir string, collector dispatch.Inventory) (dispatch.DiagnosticReader, dispatch.LogReader) {
	if hostCollector, ok := collector.(*inventory.Collector); ok {
		readCollector := *hostCollector
		readCollector.StateInventory = func(ctx context.Context) (target.ControlInventory, error) {
			state, err := store.OpenReadOnly(ctx, dir)
			if err != nil {
				return target.ControlInventory{}, err
			}
			defer state.Close()
			return state.InventoryState(ctx)
		}
		collector = &readCollector
	}
	logReader := logs.Reader{Inventory: collector, Executor: localexec.ExecRunner{}}
	reader := diagnose.Reader{Inventory: collector, Store: diagnose.DiskStore{Dir: dir}, Logs: logReader, Runner: localexec.ExecRunner{}, FS: inventory.HostFS{}, MinimumFreeDiskBytes: diagnosticMinimumFreeDiskBytes}
	return reader, logReader
}
