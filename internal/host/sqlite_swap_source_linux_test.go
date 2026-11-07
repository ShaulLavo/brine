//go:build linux

package host

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

func sqliteChangeSourceRig(t *testing.T) (*sqlitePrepRig, *sqliteChangeSource, *store.SQLiteMutationGuard) {
	t.Helper()
	r := newSQLitePrepRig(t, []string{"v1", "v2"}, "v1")
	_, receipt := r.prepare(t.Context(), "")
	if receipt == nil {
		t.Fatal("genuine preparation failed")
	}
	return sqliteChangeSourceRigFrom(t, r)
}
func sqliteChangeSourceRigFrom(t *testing.T, r *sqlitePrepRig) (*sqlitePrepRig, *sqliteChangeSource, *store.SQLiteMutationGuard) {
	t.Helper()
	guard, err := r.state.AcquireSQLiteMutationGuard(t.Context(), r.database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := guard.HoldSource(t.Context())
	if err != nil {
		_ = guard.Release()
		t.Fatal(err)
	}
	release, err := r.state.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	artifact, _, err := (replicaRotation{state: r.state, stateRoot: r.root, home: r.home}).artifact(t.Context(), r.replica)
	if err != nil {
		t.Fatal(err)
	}
	units := sqliteChangeUnits{session: r.host().session, home: r.home, app: "hello", writer: release.Units[0], before: artifact, after: artifact, paths: []string{r.path("-dir")}}
	for _, unit := range release.Units {
		if unit.Name == "hello.container" {
			units.writer = unit
		}
	}
	check := store.SQLiteChangeCheck{OperationID: strings.Repeat("a", 32), AttemptOperationID: strings.Repeat("a", 32), PlanID: "sha256:" + strings.Repeat("b", 64)}
	definitions := []data.SQLiteSchemaDefinition{{Database: "main", Marker: "v1", CatalogSHA256: sqlitePrepCatalog(t, sqlitePrepSchemas["v1"])}}
	source, err := openSQLiteChangeSource(t.Context(), r.database, check, hold, definitions, units, sqliteChangeTestLimits(), nil)
	if err != nil {
		_ = hold.Release()
		_ = guard.Release()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close(); _ = guard.Release() })
	return r, source, guard
}

func sqliteChangeMechanicsCandidate(t *testing.T, s *sqliteChangeSource) {
	t.Helper()
	err := s.effect(t.Context(), func() error { return sqliteChangeMakeMechanicsCandidate(t, s) })
	if err != nil {
		t.Fatal(err)
	}
}
func sqliteChangeMakeMechanicsCandidate(t *testing.T, s *sqliteChangeSource) error {
	if err := s.tree.prepare(t.Context()); err != nil {
		return err
	}
	p := filepath.Join(s.tree.rootPath, s.stagedPath(), s.tree.filename)
	writeSQLitePrepDatabase(t, p, "v2")
	dir, err := s.tree.pin(s.stagedPath())
	if err != nil {
		return err
	}
	fd, err := unix.Openat(int(dir.Fd()), s.tree.filename, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), s.tree.filename)
	defer func() { _ = file.Close() }()
	if err = file.Sync(); err != nil {
		return err
	}
	if err = dir.Sync(); err != nil {
		return err
	}
	c, err := sqliteSwapCandidate(t.Context(), dir, file, s.tree.filename, s.limits.CandidateBytes, "")
	if err != nil {
		return err
	}
	schema := data.SQLiteSchemaObservation{State: data.VerifiedSchema, Marker: "v2", CatalogSHA256: sqlitePrepCatalog(t, sqlitePrepSchemas["v2"])}
	return s.retainCandidate(t.Context(), dir, c, schema)
}

func TestSQLiteChangeRetainsOriginalAcrossPreservePromote(t *testing.T) {
	r, s, _ := sqliteChangeSourceRig(t)
	before, err := s.RecheckSQLiteChange(t.Context(), s.check)
	if err != nil || sqliteswap.Classify(before.Layout, before.Locations) != sqliteswap.OriginalLive {
		t.Fatal(before, err)
	}
	sqliteChangeMechanicsCandidate(t, s)
	for _, intent := range []sqliteswap.Stage{sqliteswap.PreserveIntent, sqliteswap.PromoteIntent} {
		if err = s.move(t.Context(), intent); err != nil {
			t.Fatal(intent, err)
		}
	}
	after, err := s.RecheckSQLiteChange(t.Context(), s.check)
	if err != nil || after.Source != before.Source || !before.Stopped.Matches(after.Stopped) || after.Durability != store.SQLiteChangeSynced || sqliteswap.Classify(after.Layout, after.Locations) != sqliteswap.TargetLive {
		t.Fatal(after, err)
	}
	if err = s.move(t.Context(), sqliteswap.RevertIntent); err == nil {
		t.Fatal("reverted a promoted candidate")
	}
	if err = s.discardCandidate(t.Context()); err == nil {
		t.Fatal("cleanup followed promoted candidate")
	}
	r.exec.assertNothingStarted(t)
}

func TestSQLiteSwapRenameAndEverySyncFault(t *testing.T) {
	for _, intent := range []sqliteswap.Stage{sqliteswap.PreserveIntent, sqliteswap.PromoteIntent, sqliteswap.RevertIntent} {
		t.Run(string(intent), func(t *testing.T) { sqliteChangeMoveFaults(t, intent) })
	}
}
func sqliteChangeMoveFaults(t *testing.T, intent sqliteswap.Stage) {
	r, source, guard := sqliteChangeSourceRig(t)
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	if err := guard.Release(); err != nil {
		t.Fatal(err)
	}
	for fault := 0; fault < 9; fault++ {
		t.Run(strconv.Itoa(fault), func(t *testing.T) { sqliteChangeMoveFault(t, r, intent, fault) })
	}
	r.exec.assertNothingStarted(t)
}
func sqliteChangeMoveFault(t *testing.T, r *sqlitePrepRig, intent sqliteswap.Stage, fault int) {
	_, s, _ := sqliteChangeSourceRigFrom(t, r)
	t.Cleanup(func() { sqliteChangeRestoreOwnedFixture(t, s) })
	sqliteChangeMechanicsCandidate(t, s)
	if intent != sqliteswap.PreserveIntent {
		if err := s.move(t.Context(), sqliteswap.PreserveIntent); err != nil {
			t.Fatal(err)
		}
	}
	renames, syncs := 0, 0
	rename := s.tree.rename
	s.tree.rename = func(a int, b string, c int, d string, flags uint) error {
		renames++
		if fault == 0 {
			return unix.EIO
		}
		err := rename(a, b, c, d, flags)
		if err == nil && fault == 1 {
			return unix.EIO
		}
		return err
	}
	s.tree.sync = func(f *os.File) error {
		syncs++
		if syncs == fault-1 {
			return unix.EIO
		}
		return f.Sync()
	}
	err := s.move(t.Context(), intent)
	if fault < 8 && err == nil {
		t.Fatalf("fault %d not observed, syncs %d", fault, syncs)
	}
	s.tree.rename = rename
	s.tree.sync = func(f *os.File) error { return f.Sync() }
	if fault == 0 {
		if err = s.move(t.Context(), intent); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Adoption must not call rename, including when the second parent sync fails.
	s.tree.rename = func(int, string, int, string, uint) error {
		t.Error("rename repeated during adoption")
		return unix.EIO
	}
	syncs = 0
	s.tree.sync = func(f *os.File) error {
		syncs++
		if syncs == 2 {
			return unix.EIO
		}
		return f.Sync()
	}
	if err = s.move(t.Context(), intent); err == nil {
		t.Fatal("second adoption sync failure ignored")
	}
	s.tree.sync = func(f *os.File) error { return f.Sync() }
	if err = s.move(t.Context(), intent); err != nil {
		t.Fatal("sync-only adoption", err)
	}
	if renames != 1 {
		t.Fatal(renames)
	}
}

func TestSQLiteChangeRefusesParentSwapAndReleasedHold(t *testing.T) {
	_, s, guard := sqliteChangeSourceRig(t)
	sqliteChangeMechanicsCandidate(t, s)
	parent := filepath.Join(s.tree.rootPath, s.tree.branch(sqliteswap.PreservingBranch))
	if err := os.Rename(parent, parent+"-foreign"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.move(t.Context(), sqliteswap.PreserveIntent); err == nil {
		t.Fatal("swapped parent accepted")
	}
	if err := s.hold.Release(); err != nil {
		t.Fatal(err)
	}
	if err := s.move(t.Context(), sqliteswap.PreserveIntent); !errors.Is(err, store.ErrConflict) {
		t.Fatal("released source effect", err)
	}
	if err := guard.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecheckSQLiteChange(t.Context(), s.check); err == nil {
		t.Fatal("detached namespace accepted")
	}
}

func TestSQLiteChangeBoundedMigrationThroughHeldSource(t *testing.T) {
	_, s, _ := sqliteChangeSourceRig(t)
	sourceSQL := sqlitePrepSchemas["v1"]
	definition := s.source.definitions[0]
	migration, err := data.CompileAdditiveMigration(t.Context(), "main", definition, []data.CatalogRow{{Type: "table", Name: "items", TableName: "items", SQL: &sourceSQL}}, []byte("CREATE INDEX items_name ON items(name);"))
	if err != nil {
		t.Fatal(err)
	}
	migration.Destination.Marker = "v2"
	checks := []data.RestoreInvariant{{Database: "main", Kind: "row_count", Table: "items", Count: 1}}
	intent := sqliteChangeMechanicsIntent(t, s)
	if err = s.prepareMigration(t.Context(), intent); err != nil {
		t.Fatal(err)
	}
	pendingCheck := s.check
	pendingCheck.Stage = sqliteswap.StageIntent
	pending, err := s.RecheckSQLiteChange(t.Context(), pendingCheck)
	if err != nil || pending.Construction == nil || pending.Construction.State != sqliteswap.Constructing || pending.Construction.Child != sqliteswap.ConstructionChildNotStarted || sqliteswap.Classify(pending.Layout, pending.Locations) != sqliteswap.Conflict {
		t.Fatal("unsealed construction was misclassified", pending, err)
	}
	if err = s.stageMigration(t.Context(), migration, checks, intent); err != nil {
		t.Fatal(err)
	}
	o, err := s.RecheckSQLiteChange(t.Context(), s.check)
	if err != nil || o.Candidate == nil || o.CandidateSchema.CatalogSHA256 != migration.Destination.CatalogSHA256 || o.Durability != store.SQLiteChangeSynced {
		t.Fatal(o, err)
	}
	if err = s.discardCandidate(t.Context()); err != nil {
		t.Fatal(err)
	}
	o, err = s.RecheckSQLiteChange(t.Context(), s.check)
	if err != nil || !o.ConstructionAbsent || o.Candidate != nil || sqliteswap.Classify(o.Layout, o.Locations) != sqliteswap.OriginalLive {
		t.Fatal(o, err)
	}
}

func TestSQLiteChangeConstructionRecoveryAndForeignRefusal(t *testing.T) {
	_, s, _ := sqliteChangeSourceRig(t)
	if err := s.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	dir, err := s.tree.pin(s.stagedPath())
	if err != nil {
		t.Fatal(err)
	}
	c, err := sqliteChangeCreate(dir, s.tree.filename)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	private, err := s.prepareInput(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = private.construction.close() }()
	s.stageIntent = sqliteChangeMechanicsIntent(t, s)
	if err = s.recordConstruction(c, private); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Openat(int(dir.Fd()), "foreign", unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(fd)
	if err = s.discardConstruction(t.Context()); err == nil {
		t.Fatal("foreign construction member removed")
	}
	if err = unix.Unlinkat(int(dir.Fd()), "foreign", 0); err != nil {
		t.Fatal(err)
	}
	if err = s.discardConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = s.finalizeConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func sqliteChangeMechanicsIntent(t *testing.T, s *sqliteChangeSource) sqliteswap.Event {
	t.Helper()
	at := time.Now().UTC()
	digest, err := sqliteswap.CanonicalSHA256(s.original)
	if err != nil {
		t.Fatal(err)
	}
	a := sqliteswap.Attempt{Purpose: sqliteswap.MigrateSchema, PlanID: s.check.PlanID, OperationID: s.check.AttemptOperationID, PreparationID: strings.Repeat("c", 32), PreparedSHA256: strings.Repeat("d", 64), ConsumerSHA256: strings.Repeat("e", 64), FenceID: data.FenceID(strings.Repeat("f", 32)), FenceOwnerOpID: strings.Repeat("1", 32), BindingID: data.ReplicaBindingID(strings.Repeat("2", 32)), SourceEpochID: data.ReplicaEpochID(strings.Repeat("3", 32)), NewEpochID: data.ReplicaEpochID(strings.Repeat("4", 32)), SourceSealSHA256: digest, ClaimedAt: at}
	begin, err := sqliteswap.Begin(a)
	if err != nil {
		t.Fatal(err)
	}
	e, err := sqliteswap.RecordIntent(a, begin, sqliteswap.StageIntent, at)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestSQLiteChangeSourceLossAtFinalMoveBoundary(t *testing.T) {
	_, s, _ := sqliteChangeSourceRig(t)
	sqliteChangeMechanicsCandidate(t, s)
	sync := s.tree.sync
	s.tree.sync = func(f *os.File) error {
		if err := s.source.members[s.tree.filename].Close(); err != nil {
			t.Error(err)
		}
		s.tree.sync = sync
		return f.Sync()
	}
	if err := s.move(t.Context(), sqliteswap.PreserveIntent); err == nil {
		t.Fatal("source descriptor loss accepted after rename")
	}
	if s.synced != "" {
		t.Fatal("failed final boundary manufactured durability")
	}
}

func TestSQLiteChangeWrongCandidateInodeAndForeignSealedMember(t *testing.T) {
	_, s, _ := sqliteChangeSourceRig(t)
	sqliteChangeMechanicsCandidate(t, s)
	staged := filepath.Join(s.tree.rootPath, s.stagedPath())
	if err := os.WriteFile(filepath.Join(staged, "foreign"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.move(t.Context(), sqliteswap.PreserveIntent); err == nil {
		t.Fatal("foreign sealed member accepted")
	}
	if err := s.discardCandidate(t.Context()); err == nil {
		t.Fatal("foreign sealed member cleaned")
	}
	if err := os.Remove(filepath.Join(staged, "foreign")); err != nil {
		t.Fatal(err)
	}
	s.candidate.DB.Inode++
	if _, err := s.RecheckSQLiteChange(t.Context(), s.check); err == nil {
		t.Fatal("wrong candidate inode accepted")
	}
}

func TestSQLiteChangeColdConstructionCountsAndBudgetBinding(t *testing.T) {
	_, s, _ := sqliteChangeSourceRig(t)
	if err := s.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	dir, err := s.tree.pin(s.stagedPath())
	if err != nil {
		t.Fatal(err)
	}
	c, err := sqliteChangeCreate(dir, s.tree.filename)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	private, err := s.prepareInput(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = private.construction.close() }()
	s.stageIntent = sqliteChangeMechanicsIntent(t, s)
	if err = s.recordConstruction(c, private); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(s.tree.rootPath, s.tree.base, "sqlite-changes")
	dirs, files := 0, 0
	err = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			dirs++
			return nil
		}
		files++
		return nil
	})
	if err != nil || dirs != 7 || files != 5 {
		t.Fatal("cold peak resources", dirs, files, err)
	}
	op, err := s.tree.pin(filepath.Join(s.tree.base, "sqlite-changes", s.tree.operation))
	if err != nil {
		t.Fatal(err)
	}
	record, err := s.readConstruction(op)
	if err != nil || len(record.Members) != 4 || record.BudgetSHA256 != sqliteChangeBudgetSHA(s.limits) || record.StageIntentSHA256 != s.stageIntent.SHA256() {
		t.Fatal(record, err)
	}
	original := s.limits
	s.limits.CandidateBytes++
	if _, err = s.readConstruction(op); err == nil {
		t.Fatal("changed budget adopted")
	}
	s.limits = original
	if err = s.discardConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = s.finalizeConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteChangeReopensRequireProtectedStagedSettlement(t *testing.T) {
	r, s, guard := sqliteChangeSourceRig(t)
	sqliteChangeMechanicsCandidate(t, s)
	for _, intent := range []sqliteswap.Stage{sqliteswap.PreserveIntent, sqliteswap.PromoteIntent} {
		if err := s.move(t.Context(), intent); err != nil {
			t.Fatal(err)
		}
	}
	original, candidate := s.original, *s.candidate
	units, check, definitions := s.units, s.check, s.source.definitions
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := guard.Release(); err != nil {
		t.Fatal(err)
	}
	next, err := r.state.AcquireSQLiteMutationGuard(t.Context(), r.database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Release() }()
	hold, err := next.HoldSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := openSQLiteChangeSource(t.Context(), r.database, check, hold, definitions, units, sqliteChangeTestLimits(), &original)
	if err != nil {
		_ = hold.Release()
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if err = reopened.reattachCandidate(t.Context(), r.state); err == nil {
		t.Fatal("caller-built seal replaced a genuine staged settlement", candidate)
	}
}

// Test-only teardown restores this synthetic directory fixture between fault
// cases. Production forward-only behavior is never relaxed or called to do it.
func sqliteChangeRestoreOwnedFixture(t *testing.T, s *sqliteChangeSource) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
	defer cancel()
	err := s.effect(ctx, func() error { return sqliteChangeRestoreOwnedFiles(ctx, s) })
	if err != nil {
		t.Error("owned fault fixture cleanup", err)
	}
}
func sqliteChangeRestoreOwnedFiles(ctx context.Context, s *sqliteChangeSource) error {
	l, o, err := s.layout(ctx)
	if err != nil {
		return err
	}
	state := sqliteswap.Classify(l, o)
	if state == sqliteswap.Conflict {
		return errSQLiteSwap
	}
	relative := s.tree.branch(sqliteswap.StagingBranch)
	if state == sqliteswap.TargetLive {
		relative = s.tree.live()
	}
	parent, err := s.tree.pin(relative)
	if err != nil {
		return err
	}
	present, err := sqliteSwapLeaf(parent, string(s.tree.database), s.candidate.Directory)
	if err != nil || !present {
		return errSQLiteSwap
	}
	c := sqliteChangeConstruction{dir: s.candidateDir, files: []sqliteChangeOwned{{name: s.tree.filename, device: s.candidate.DB.Device, inode: s.candidate.DB.Inode}}}
	if err = c.cleanup(); err != nil {
		return err
	}
	if err = unix.Unlinkat(int(parent.Fd()), string(s.tree.database), unix.AT_REMOVEDIR); err != nil {
		return err
	}
	if err = parent.Sync(); err != nil {
		return err
	}
	if state == sqliteswap.OriginalLive {
		return nil
	}
	preserved, err := s.tree.pin(s.tree.branch(sqliteswap.PreservingBranch))
	if err != nil {
		return err
	}
	live, err := s.tree.pin(s.tree.live())
	if err != nil {
		return err
	}
	if err = unix.Renameat2(int(preserved.Fd()), string(s.tree.database), int(live.Fd()), string(s.tree.database), unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return errors.Join(preserved.Sync(), live.Sync())
}

func TestSQLiteChangeReopenedUnsealedRefusesObservationAndUnlink(t *testing.T) {
	r, s, guard := sqliteChangeSourceRig(t)
	intent := sqliteChangeMechanicsIntent(t, s)
	if err := s.prepareMigration(t.Context(), intent); err != nil {
		t.Fatal(err)
	}
	original, check, units, definitions := s.original, s.check, s.units, s.source.definitions
	recordPath := filepath.Join(s.tree.rootPath, s.tree.base, "sqlite-changes", s.tree.operation, sqliteChangeConstructionName)
	before, err := os.ReadFile(recordPath) //nolint:gosec // Exact owned construction record.
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = guard.Release(); err != nil {
		t.Fatal(err)
	}
	next, err := r.state.AcquireSQLiteMutationGuard(t.Context(), r.database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Release() }()
	hold, err := next.HoldSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := openSQLiteChangeSource(t.Context(), r.database, check, hold, definitions, units, sqliteChangeTestLimits(), &original)
	if err != nil {
		_ = hold.Release()
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	reopened.stageIntent = intent
	pending := check
	pending.Stage = sqliteswap.StageIntent
	if _, err = reopened.RecheckSQLiteChange(t.Context(), pending); err == nil {
		t.Fatal("fresh source fabricated old child not_started")
	}
	if err = reopened.discardConstruction(t.Context()); err == nil {
		t.Fatal("unknown old child allowed cleanup")
	}
	after, err := os.ReadFile(recordPath) //nolint:gosec // Exact retained owned record.
	if err != nil || string(before) != string(after) {
		t.Fatal("unknown child removed record", err)
	}
	for _, relative := range []string{reopened.stagedPath(), reopened.inputPath()} {
		dir, err := reopened.tree.pin(relative)
		if err != nil {
			t.Fatal("unknown child removed leaf", err)
		}
		names, err := sqliteSwapNames(dir, 3)
		if err != nil || len(names) != 2 {
			t.Fatal("unknown child unlinked members", names, err)
		}
	}
}
func TestSQLiteChangeOriginalAdoptionSyncsWithoutNamespaceGrowth(t *testing.T) {
	_, s, _ := sqliteChangeSourceRig(t)
	if err := s.syncOriginal(t.Context()); err != nil {
		t.Fatal(err)
	}
	observed, err := s.RecheckSQLiteChange(t.Context(), s.check)
	if err != nil || observed.Durability != store.SQLiteChangeSynced || !observed.ConstructionAbsent {
		t.Fatal(observed, err)
	}
}
