package store

import (
	"context"
	"database/sql"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/policy"
)

// CandidateWriterSchema resolves an exact plan candidate before a first release
// exists. It returns no compatibility verdict: the host must freshly observe
// Bindings with WriterCompatibleWithAllocations. All held fences refuse.
func (s *Store) CandidateWriterSchema(ctx context.Context, id data.AppIncarnationID, desired policy.Desired) (WriterSchema, error) {
	return s.candidateSchema(ctx, id, desired, false)
}

// ReplicaRevisionSchema validates replica-only preparation, not writer admission.
// A held fence permits storing a revision; fresh ReplicaPermit gates activation.
func (s *Store) ReplicaRevisionSchema(ctx context.Context, id data.AppIncarnationID, desired policy.Desired) (WriterSchema, error) {
	return s.candidateSchema(ctx, id, desired, true)
}

func (s *Store) candidateSchema(ctx context.Context, id data.AppIncarnationID, desired policy.Desired, allowHeld bool) (_ WriterSchema, resultErr error) {
	if !data.ValidID(string(id)) {
		return WriterSchema{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WriterSchema{}, err
	}
	defer rollbackOnExit(tx, &resultErr)
	out, err := candidateSchema(ctx, tx, s, id, desired, allowHeld)
	if err != nil {
		return WriterSchema{}, err
	}
	return out, tx.Commit()
}
func candidateWriterSchema(ctx context.Context, tx *sql.Tx, s *Store, id data.AppIncarnationID, desired policy.Desired) (WriterSchema, error) {
	return candidateSchema(ctx, tx, s, id, desired, false)
}
func candidateSchema(ctx context.Context, tx *sql.Tx, s *Store, id data.AppIncarnationID, desired policy.Desired, allowHeld bool) (WriterSchema, error) {
	if len(desired.Databases) == 0 || len(desired.Databases) > 16 || desired.Runtime == nil || desired.Runtime.Validate() != nil {
		return WriterSchema{}, ErrConflict
	}
	var app string
	if err := tx.QueryRowContext(ctx, "SELECT app FROM data_active_incarnations WHERE incarnation_id=?", id).Scan(&app); err != nil {
		return WriterSchema{}, err
	}
	if app != string(desired.Name) {
		return WriterSchema{}, ErrConflict
	}
	out := WriterSchema{Desired: desired, Bindings: make([]data.SQLiteDatabaseBinding, 0, len(desired.Databases)), Allocations: map[data.DatabaseID]data.AllocationReceipt{}}
	definitions, err := readSchemaDefinitions(ctx, tx, id)
	if err != nil {
		return WriterSchema{}, err
	}

	definitions, err = data.MergeSQLiteSchemaDefinitions(definitions, desired.SchemaDefinitions, desired.SchemaArtifacts)
	if err != nil {
		return WriterSchema{}, ErrConflict
	}
	out.Definitions = definitions
	registry := map[[2]string]string{}
	for _, d := range definitions {
		registry[[2]string{string(d.Database), d.Marker}] = d.CatalogSHA256
	}

	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM data_databases WHERE incarnation_id=?", id).Scan(&count); err != nil {
		return WriterSchema{}, err
	}
	if count != len(desired.Databases) {
		return WriterSchema{}, ErrConflict
	}
	seen := map[data.DatabaseName]bool{}
	for _, declaration := range desired.Databases {
		if declaration.Validate() != nil || seen[declaration.Name] {
			return WriterSchema{}, ErrConflict
		}
		seen[declaration.Name] = true
		var database data.DatabaseID
		if err = tx.QueryRowContext(ctx, "SELECT id FROM data_databases WHERE incarnation_id=? AND name=?", id, declaration.Name).Scan(&database); err != nil {
			return WriterSchema{}, ErrConflict
		}
		permit, err := readReplicaPermit(ctx, tx, database)
		if err != nil {
			return WriterSchema{}, err
		}
		if err = s.validateReplicaPermit(ctx, tx, permit); err != nil {
			return WriterSchema{}, err
		}
		binding := permit.Database
		if binding.IncarnationID != id || binding.Root != declaration.PersistentRoot || binding.MountPath != declaration.MountPath || binding.Filename != declaration.Filename || permit.Replica.Destination.Reference != declaration.BackupDestination || (!allowHeld && permit.FenceState == "held") {
			return WriterSchema{}, ErrConflict
		}
		if !candidateSchemaCompatibility(desired.SchemaCompatibility, binding.Name, registry) {
			return WriterSchema{}, ErrConflict
		}
		receipt, err := readAllocation(ctx, tx, database)
		if err != nil {
			return WriterSchema{}, err
		}
		if receipt != nil && receipt.IncarnationID != id {
			return WriterSchema{}, ErrConflict
		}
		if receipt != nil {
			out.Allocations[database] = *receipt
		}
		out.Bindings = append(out.Bindings, binding)
	}
	return out, nil
}

func candidateSchemaCompatibility(sets []data.SQLiteSchemaCompatibility, name data.DatabaseName, registry map[[2]string]string) bool {
	found := false
	for _, c := range sets {
		if c.Database != name {
			continue
		}
		if found || c.Startup != "preserve" || len(c.Accepts) == 0 {
			return false
		}
		found = true
		if !candidateMarkersRegistered(c.Accepts, name, registry) {
			return false
		}
	}
	return found
}
func candidateMarkersRegistered(markers []string, name data.DatabaseName, registry map[[2]string]string) bool {
	for _, marker := range markers {
		if registry[[2]string{string(name), marker}] == "" {
			return false
		}
	}
	return true
}
