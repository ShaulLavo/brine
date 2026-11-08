package host

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

var errSQLiteStorageUnavailable = errors.New("SQLite storage inspection unavailable")

func (f DataFacts) sqliteReservations(ctx context.Context, desired policy.Desired) ([]store.ReservedDatabase, error) {
	reservations := make([]store.ReservedDatabase, 0, len(desired.Databases))
	for _, declaration := range desired.Databases {
		destination, found := sqliteDeclaredDestination(desired.BackupDestinations, declaration.BackupDestination)
		if !found {
			return nil, store.ErrNotFound
		}
		reserved, err := f.Store.ExistingDatabase(ctx, store.DataReservation{App: string(desired.Name), PolicyHash: desired.PolicyHash, Database: declaration, Destination: destination})
		if err != nil {
			return nil, err
		}
		reservations = append(reservations, reserved)
	}
	return reservations, nil
}

func sqliteDeclaredDestination(destinations []data.Destination, reference data.BackupDestinationRef) (data.Destination, bool) {
	for _, d := range destinations {
		if d.Reference == reference {
			return d, true
		}
	}
	return data.Destination{}, false
}

func (f DataFacts) sqliteRootExcluded(root data.PersistentRoot) bool {
	for _, excluded := range f.ExcludedRoots {
		if data.OverlappingPaths(string(root), excluded) {
			return true
		}
	}
	return false
}

func (f DataFacts) sqliteStorageFacts(ctx context.Context, desired policy.Desired, b data.SQLiteDatabaseBinding) (data.RootEvidence, data.MappingEvidence, *data.SQLiteStorageView, error) {
	history, err := f.Store.ReadSQLiteStorageHistory(ctx, b.DatabaseID)
	if errors.Is(err, store.ErrNotFound) {
		return f.sqliteLegacyStorage(ctx, desired, b)
	}
	if errors.Is(err, store.ErrSQLiteStorageUnqualified) {
		return data.RootEvidence{}, data.MappingEvidence{}, nil, errSQLiteStorageUnavailable
	}
	if err != nil {
		return data.RootEvidence{}, data.MappingEvidence{}, nil, err
	}
	if history.Database != b || history.RootQualification.App != string(desired.Name) {
		return data.RootEvidence{}, data.MappingEvidence{}, nil, data.ErrInvalid
	}
	inspect := f.InspectSQLiteStorage
	if inspect == nil {
		inspect = inspectSQLiteStorage
	}
	current, err := inspect(ctx, b)
	if err != nil {
		return data.RootEvidence{}, data.MappingEvidence{}, nil, errors.Join(errSQLiteStorageUnavailable, err)
	}
	view, err := data.QualifySQLiteStorage(history, current)
	if err != nil || view.AdmitRoot(b.Root, desired.MinimumFreeDiskBytes) != nil || desired.Runtime == nil || view.AdmitMapping(*desired.Runtime) != nil {
		return data.RootEvidence{}, data.MappingEvidence{}, nil, errors.Join(errSQLiteStorageUnavailable, err)
	}
	return current.Root, history.RootQualification.Observation.Mapping, &view, nil
}

// The legacy path is ordinary evidence only. It never constructs a storage view
// and cannot supply the stronger identity needed by a future change gate.
func (f DataFacts) sqliteLegacyStorage(ctx context.Context, desired policy.Desired, b data.SQLiteDatabaseBinding) (data.RootEvidence, data.MappingEvidence, *data.SQLiteStorageView, error) {
	receipt, err := f.Store.ReadPreparationEvidence(ctx, b.DatabaseID)
	if err != nil {
		return data.RootEvidence{}, data.MappingEvidence{}, nil, err
	}
	if receipt == nil || receipt.RootProof == nil || receipt.MappingProof == nil {
		return data.RootEvidence{}, data.MappingEvidence{}, nil, errSQLiteStorageUnavailable
	}
	root, err := data.InspectRoot(string(b.Root))
	if err == nil {
		root, err = root.WithPreparationProof(receipt.RootProof)
	}
	if err != nil || !root.Admits(b.Root, desired.MinimumFreeDiskBytes) || desired.Runtime == nil || !receipt.MappingProof.Admits(*desired.Runtime, root) {
		return data.RootEvidence{}, data.MappingEvidence{}, nil, errors.Join(errSQLiteStorageUnavailable, err)
	}
	return root, *receipt.MappingProof, nil, nil
}

func (f DataFacts) sqliteDatabaseFact(ctx context.Context, desired policy.Desired, b data.SQLiteDatabaseBinding, definitions []data.SQLiteSchemaDefinition) (target.PersistentDatabase, error) {
	var fact target.PersistentDatabase
	root, mapping, storage, err := f.sqliteStorageFacts(ctx, desired, b)
	if err != nil {
		return fact, err
	}
	receipt, err := f.Store.ReadAllocation(ctx, b.DatabaseID)
	if err != nil {
		return fact, err
	}
	schema := data.ObserveSQLiteSchemaWithAllocation(ctx, b, definitions, receipt)
	permit, err := f.Store.ReadReplicaPermit(ctx, b.DatabaseID)
	if err != nil {
		return fact, err
	}
	if storage != nil && (storage.History.Placement.EpochID != permit.Replica.EpochID || storage.History.Placement.BindingID != permit.Replica.BindingID) {
		return fact, data.ErrInvalid
	}
	retention := target.Observation[data.RetentionEvidence]{Status: target.Unknown}
	for _, e := range desired.BackupRetention {
		if e.Admits(permit.Replica.Destination, time.Now().UTC()) {
			retention = target.Known(e)
		}
	}
	retained := make([]data.SQLiteSchemaDefinition, 0)
	for _, definition := range definitions {
		if definition.Database == b.Name {
			retained = append(retained, definition)
		}
	}
	usage := target.Observation[data.StorageUsage]{Status: target.Unknown}
	if measured, err := data.ObserveUsage(ctx, b); err == nil {
		usage = target.Known(measured)
	}
	credentials := f.sqliteCredentialFact(ctx, desired, b, permit, schema.ObservedAt)
	return target.PersistentDatabase{Storage: storage, Credentials: credentials, Usage: usage, Definitions: retained, Database: b, Root: root, Mapping: target.Known(mapping), Retention: retention, Schema: schema, Fenced: permit.FenceState == "held"}, nil
}

func (f DataFacts) sqliteCredentialFact(ctx context.Context, desired policy.Desired, b data.SQLiteDatabaseBinding, permit store.ReplicaPermit, at time.Time) target.Observation[data.CredentialEvidence] {
	unknown := target.Observation[data.CredentialEvidence]{Status: target.Unknown}
	if f.StateRoot == "" {
		return unknown
	}
	record, err := f.Store.CredentialReceipt(ctx, b.ReplicaBindingID, permit.Replica.CredentialVersion)
	if err != nil || record.EpochID != permit.Replica.EpochID || record.Destination != permit.Replica.Destination.Reference || record.CredentialRef != permit.Replica.Destination.CredentialRef {
		return unknown
	}
	proof := data.CredentialEvidence{BindingID: record.BindingID, EpochID: record.EpochID, Destination: record.Destination, Reference: record.CredentialRef, Version: record.Version, PolicyHash: record.PolicyHash, ReceivedAt: record.ReceivedAt, ExpiresAt: record.ExpiresAt}
	files := backupcredentials.Files{Root: filepath.Join(f.StateRoot, "credentials")}
	secret, err := files.Read(record.CredentialRef, record.Version)
	if err != nil {
		return unknown
	}
	secret.Clear()
	if !proof.Admits(b.ReplicaBindingID, desired.PolicyHash, at, time.Minute) {
		return unknown
	}
	return target.Known(proof)
}
