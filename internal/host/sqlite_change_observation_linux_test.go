//go:build linux

package host

import (
	"errors"
	"os"
	"path"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

func TestSQLiteChangeFailedCandidateSyncRemainsObservable(t *testing.T) {
	_, source, _ := sqliteChangeSourceRig(t)
	migration := sqliteChangeObservationMigration(t, source)
	intent := sqliteChangeMechanicsIntent(t, source)
	if err := source.prepareMigration(t.Context(), intent); err != nil {
		t.Fatal(err)
	}
	dir := source.construction.dir
	source.tree.sync = func(file *os.File) error {
		if file == dir {
			return unix.EIO
		}
		return file.Sync()
	}
	err := source.stageMigration(t.Context(), migration, nil, intent)
	source.tree.sync = func(file *os.File) error { return file.Sync() }
	if !errors.Is(err, unix.EIO) {
		t.Fatal("candidate-directory sync fault not reached", err)
	}
	if !source.childKnown || source.child != sqliteswap.ConstructionChildDrained || source.candidate != nil {
		t.Fatal("failed sync manufactured child or candidate evidence", source.child, source.childKnown, source.candidate)
	}
	check := source.check
	check.Stage = sqliteswap.AbandonIntent
	observed, err := source.RecheckSQLiteChange(t.Context(), check)
	if err != nil {
		t.Fatal("known drained partial construction cannot be observed for abandon", err)
	}
	if observed.Construction == nil || observed.Construction.State != sqliteswap.Constructing || observed.Construction.Child != sqliteswap.ConstructionChildDrained || observed.Candidate != nil || observed.Durability == store.SQLiteChangeSynced {
		t.Fatal("partial construction was treated as sealed or synced", observed)
	}
	assertSQLiteChangeOriginalUnchanged(t, source)
	if err = source.discardConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertSQLiteChangeDisposedObservable(t, source)
}

func TestSQLiteChangeInputRemovalSyncFailureWithholdsDurability(t *testing.T) {
	_, source, _ := sqliteChangeSourceRig(t)
	migration := sqliteChangeObservationMigration(t, source)
	intent := sqliteChangeMechanicsIntent(t, source)
	if err := source.prepareMigration(t.Context(), intent); err != nil {
		t.Fatal(err)
	}
	parent, err := source.tree.pin(path.Dir(source.inputPath()))
	if err != nil {
		t.Fatal(err)
	}
	source.tree.sync = func(file *os.File) error {
		if file == parent {
			return unix.EIO
		}
		return file.Sync()
	}
	err = source.stageMigration(t.Context(), migration, nil, intent)
	source.tree.sync = func(file *os.File) error { return file.Sync() }
	if !errors.Is(err, unix.EIO) || source.candidate == nil {
		t.Fatal("input-parent sync fault did not follow durable candidate retention", err)
	}
	check := source.check
	check.Stage = sqliteswap.AbandonIntent
	observed, err := source.RecheckSQLiteChange(t.Context(), check)
	if err != nil || observed.Construction == nil || observed.Construction.State != sqliteswap.ConstructionSealed || observed.Durability == store.SQLiteChangeSynced {
		t.Fatal("failed input sync lost observation or invented durability", err, observed.Durability)
	}
	assertSQLiteChangeOriginalUnchanged(t, source)
	if err = source.discardConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertSQLiteChangeDisposedObservable(t, source)
}

func TestSQLiteChangeDisposedConstructionRemainsObservable(t *testing.T) {
	_, source, _ := sqliteChangeSourceRig(t)
	intent := sqliteChangeMechanicsIntent(t, source)
	if err := source.prepareMigration(t.Context(), intent); err != nil {
		t.Fatal(err)
	}
	if err := source.discardConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertSQLiteChangeDisposedObservable(t, source)
	if err := source.finalizeConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := source.check
	check.Stage = sqliteswap.AbandonIntent
	observed, err := source.RecheckSQLiteChange(t.Context(), check)
	if err != nil || observed.Construction != nil || !observed.ConstructionAbsent {
		t.Fatal("finalized construction is not independently absent", observed, err)
	}
	op, err := source.tree.pin(path.Join(source.tree.base, "sqlite-changes", source.tree.operation))
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := sqliteChangeCreateFile(op, "foreign")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreign.file.Close() }()
	if absent, err := source.constructionAbsent(); absent || err == nil {
		t.Fatal("foreign operation metadata admitted", absent, err)
	}
}

func sqliteChangeObservationMigration(t *testing.T, source *sqliteChangeSource) data.AdditiveMigration {
	t.Helper()
	sourceSQL := sqlitePrepSchemas["v1"]
	migration, err := data.CompileAdditiveMigration(t.Context(), "main", source.source.definitions[0], []data.CatalogRow{{Type: "table", Name: "items", TableName: "items", SQL: &sourceSQL}}, []byte("CREATE INDEX items_name ON items(name);"))
	if err != nil {
		t.Fatal(err)
	}
	migration.Destination.Marker = "v2"
	return migration
}

func assertSQLiteChangeDisposedObservable(t *testing.T, source *sqliteChangeSource) {
	t.Helper()
	check := source.check
	check.Stage = sqliteswap.AbandonIntent
	observed, err := source.RecheckSQLiteChange(t.Context(), check)
	if err != nil || observed.Construction == nil || observed.Construction.State != sqliteswap.ConstructionDisposed || observed.ConstructionAbsent {
		t.Fatal("disposed ownership record cannot be observed before finalization", observed.ConstructionAbsent, err)
	}
	op, err := source.tree.pin(path.Join(source.tree.base, "sqlite-changes", source.tree.operation))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = source.readConstruction(op); err != nil {
		t.Fatal("ownership record removed before protected disposal", err)
	}
	assertSQLiteChangeOriginalUnchanged(t, source)
}

func assertSQLiteChangeOriginalUnchanged(t *testing.T, source *sqliteChangeSource) {
	t.Helper()
	bundle, seal, err := sqliteSwapBundle(t.Context(), source.source, source.limits.SourceBytes)
	if err != nil || !bundle.Matches(source.stopped) || seal != source.original {
		t.Fatal("original changed during candidate cleanup", err)
	}
}
