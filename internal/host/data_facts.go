package host

import (
	"context"
	"errors"
	"path/filepath"
	"slices"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

type PersistentFacts interface {
	Collect(context.Context, policy.Desired) (target.Observation[[]target.PersistentDatabase], error)
}

// DataFacts observes existing approved reservations. It never allocates identities,
// data directories, receipts or schema definitions while inventory/planning runs.
type DataFacts struct {
	StateRoot            string
	Store                *store.Store
	Runner               localexec.Runner
	ExcludedRoots        []string
	ProbeRoot            func(context.Context, string) (data.RootEvidence, error)
	InspectSQLiteStorage func(context.Context, data.SQLiteDatabaseBinding) (data.SQLiteStorageObservation, error)
	ProbeMapping         func(context.Context, localexec.Runner, data.RootEvidence, data.RuntimeIdentity) (data.MappingEvidence, error)
}

func (f DataFacts) Collect(ctx context.Context, desired policy.Desired) (target.Observation[[]target.PersistentDatabase], error) {
	unknown := target.Observation[[]target.PersistentDatabase]{Status: target.Unknown}
	if f.Store == nil || desired.Runtime == nil || len(desired.Databases) == 0 {
		return unknown, nil
	}
	if _, err := f.InspectPreparationRoots(ctx, desired); err != nil {
		return unknown, nil //nolint:nilerr // Unsafe policy-root inspection remains unknown evidence.
	}
	reservations, err := f.sqliteReservations(ctx, desired)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
		return unknown, nil
	}
	if err != nil {
		return unknown, err
	}
	incarnation := reservations[0].Database.IncarnationID
	definitions, err := f.Store.ReadSchemaDefinitions(ctx, incarnation)
	if err != nil {
		return unknown, err
	}
	facts := make([]target.PersistentDatabase, 0, len(reservations))
	for _, reserved := range reservations {
		fact, err := f.sqliteDatabaseFact(ctx, desired, reserved.Database, definitions)
		if errors.Is(err, errSQLiteStorageUnavailable) {
			return unknown, nil
		}
		if err != nil {
			return unknown, err
		}
		facts = append(facts, fact)
	}

	return target.Known(facts), nil
}

func PersistentExcludedRoots(home, stateDir string) []string {
	return []string{stateDir, filepath.Join(home, ".config/containers"), filepath.Join(home, ".config/systemd"), filepath.Join(home, ".local/share/containers")}
}

// InspectPreparationRoots reads policy-authorized ancestry and capacity without
// running filesystem probes, pulling images, or claiming mapping safety.
func (f DataFacts) InspectPreparationRoots(ctx context.Context, desired policy.Desired) ([]data.RootEvidence, error) {
	roots := []data.RootEvidence{}
	seen := map[data.PersistentRoot]bool{}
	declared := make([]data.PersistentRoot, 0, len(desired.Databases)+1)
	for _, declaration := range desired.Databases {
		declared = append(declared, declaration.PersistentRoot)
	}
	if desired.SpacetimeDB != nil {
		declared = append(declared, desired.SpacetimeDB.PersistentRoot)
	}
	for _, persistentRoot := range declared {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !slices.Contains(desired.PersistentRoots, persistentRoot) {
			return nil, data.ErrInvalid
		}
		if f.sqliteRootExcluded(persistentRoot) {
			return nil, data.ErrInvalid
		}
		if seen[persistentRoot] {
			continue
		}
		seen[persistentRoot] = true
		root, err := data.InspectRoot(string(persistentRoot))
		if err != nil {
			return nil, err
		}
		roots = append(roots, root)
	}
	return roots, nil
}
