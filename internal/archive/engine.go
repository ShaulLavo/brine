package archive

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

// Database carries one concrete review record. Syntax and fingerprints never
// establish current ownership, exact coverage, or retirement authority.
type Database struct {
	engine data.EngineKind
	sqlite SQLiteDatabase
}

type DatabaseReference struct {
	Engine            data.EngineKind
	IncarnationID     data.AppIncarnationID
	DatabaseID        data.DatabaseID
	BindingID         data.ReplicaBindingID
	Root              data.PersistentRoot
	RelativeDirectory string
}

func SQLiteDatabaseVariant(record SQLiteDatabase) Database {
	return Database{engine: data.EngineSQLite, sqlite: cloneSQLiteDatabase(record)}
}

func (d Database) Engine() data.EngineKind { return d.engine }
func (d Database) SQLite() (SQLiteDatabase, bool) {
	return cloneSQLiteDatabase(d.sqlite), d.engine == data.EngineSQLite
}
func (d Database) Reference() DatabaseReference {
	if d.engine == data.EngineSQLite {
		b := d.sqlite.Binding
		return DatabaseReference{Engine: d.engine, IncarnationID: b.IncarnationID, DatabaseID: b.DatabaseID, BindingID: b.ReplicaBindingID, Root: b.Root, RelativeDirectory: b.RelativeDirectory}
	}
	return DatabaseReference{}
}

func (d Database) Written() bool {
	return d.engine == data.EngineSQLite && d.sqlite.Written
}

func (d Database) Allocation() *data.AllocationReceipt {
	if d.engine == data.EngineSQLite {
		return cloneAllocation(d.sqlite.Allocation)
	}
	return nil
}

func (d Database) Retention() []data.RetentionEvidence {
	if d.engine == data.EngineSQLite {
		return slices.Clone(d.sqlite.Retention)
	}
	return nil
}

func (d Database) WithRetention(evidence []data.RetentionEvidence) Database {
	if d.engine == data.EngineSQLite {
		value := cloneSQLiteDatabase(d.sqlite)
		value.Retention = slices.Clone(evidence)
		return SQLiteDatabaseVariant(value)
	}
	return Database{}
}

func (d Database) ArchiveBindings() []data.ArchiveBinding {
	if d.engine != data.EngineSQLite {
		return nil
	}
	return mapSQLiteArchiveBindings(d.sqlite.Epochs)
}

func mapSQLiteArchiveBindings(epochs []data.ReplicaBinding) []data.ArchiveBinding {
	bindings := make([]data.ArchiveBinding, len(epochs))
	for i, epoch := range epochs {
		bindings[i] = data.ArchiveBinding{BindingID: epoch.BindingID, DatabaseID: epoch.DatabaseID, EpochID: epoch.EpochID, Destination: epoch.Destination, RemotePrefix: epoch.RemotePrefix}
	}
	return bindings
}

func cloneSQLiteDatabase(d SQLiteDatabase) SQLiteDatabase {
	d.Allocation = cloneAllocation(d.Allocation)
	d.Epochs = slices.Clone(d.Epochs)
	d.Definitions = slices.Clone(d.Definitions)
	d.Invariants = slices.Clone(d.Invariants)
	d.Retention = slices.Clone(d.Retention)
	return d
}

func cloneAllocation(receipt *data.AllocationReceipt) *data.AllocationReceipt {
	if receipt == nil {
		return nil
	}
	value := *receipt
	value.RootProof = cloneAllocationRoot(value.RootProof)
	if value.MappingProof != nil {
		mapping := *value.MappingProof
		value.MappingProof = &mapping
	}
	return &value
}

func cloneAllocationRoot(root *data.RootEvidence) *data.RootEvidence {
	if root == nil {
		return nil
	}
	value := *root
	if value.OperatorQuota != nil {
		quota := *value.OperatorQuota
		value.OperatorQuota = &quota
	}
	return &value
}

func verifyDatabaseAllocation(d Database, id data.ArchiveID, archived bool) error {
	concrete, sqlite := d.SQLite()
	if !sqlite || concrete.Allocation == nil {
		return ErrRefused
	}
	if archived {
		return data.VerifyArchivedAllocation(concrete.Binding, *concrete.Allocation, id)
	}
	return data.VerifyArchiveAllocation(concrete.Binding, *concrete.Allocation)
}

func (d Database) MarshalJSON() ([]byte, error) {
	if d.engine == data.EngineSQLite {
		return json.Marshal(d.sqlite)
	}
	return nil, ErrRefused
}

type Coverage struct {
	engine data.EngineKind
	sqlite SQLiteCoverage
}

func SQLiteCoverageVariant(record SQLiteCoverage) Coverage {
	return Coverage{engine: data.EngineSQLite, sqlite: cloneSQLiteCoverage(record)}
}
func (c Coverage) Engine() data.EngineKind { return c.engine }
func (c Coverage) SQLite() (SQLiteCoverage, bool) {
	return cloneSQLiteCoverage(c.sqlite), c.engine == data.EngineSQLite
}
func (c Coverage) WritersQuiescedAt() time.Time {
	if c.engine == data.EngineSQLite {
		return c.sqlite.WritersQuiescedAt
	}
	return time.Time{}
}

func (c Coverage) Admits(p Plan, d Database, operation string, now time.Time) bool {
	if c.engine != d.engine {
		return false
	}
	if c.engine == data.EngineSQLite {
		return c.sqlite.Admits(p, d.sqlite, operation, now)
	}
	return false
}

func (c Coverage) MarshalJSON() ([]byte, error) {
	if c.engine == data.EngineSQLite {
		return json.Marshal(c.sqlite)
	}
	return nil, ErrRefused
}
