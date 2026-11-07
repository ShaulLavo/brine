//go:build linux

package host

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/store"
)

// The initialized writer and bridge definition come from ordinary factory/jobs
// deploys. This fixture publishes their exact recorded artifacts for physical
// observation; it does not seed any registry, prepared point or success proof.
func sqliteChangeConnectedPreparation(t *testing.T) (sqliteChangeBridgeFixture, *sqlitePrepRig, store.SQLiteChangeFacts) {
	t.Helper()
	f := newSQLiteChangeBridgeFixture(t)
	r := f.Rig
	scopes, err := r.store.ReadCredentialScopes(t.Context(), "hello")
	if err != nil || len(scopes) != 1 {
		t.Fatal(err)
	}
	scope := scopes[0]
	physical := &sqlitePrepRig{t: t, state: r.store, root: r.stateRoot, home: f.Preparation.Home, database: scope.Database, replica: scope.Replica, proc: sqliteChangePrivateDir(t)}
	release, err := r.store.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	plan, desired, err := r.store.LoadPlan(t.Context(), release.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := quadlet.Render(desired, plan, *plan.Image.ManifestDigest.Value)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quadlet.NewManager(physical.home, sqlitePrepValidator{})
	if err != nil {
		t.Fatal(err)
	}
	if err = manager.Install(t.Context(), unit, ""); err != nil {
		t.Fatal(err)
	}
	if err = manager.Close(); err != nil {
		t.Fatal(err)
	}
	physical.exec = &sqlitePrepExecutor{home: physical.home, units: map[string]string{"hello.service": "running", physical.replicaUnit(): "stopped"}, dbPath: physical.path("")}
	physical.writeProc("4243/cgroup", "0::/user.slice/app.slice/hello.service\n")
	physical.remote = newSQLitePrepRemote(t)
	if physical.source, err = os.ReadFile(physical.path("")); err != nil {
		t.Fatal(err)
	} //nolint:gosec // Private owned fixture source.
	o := sqlitePreparations{service: r.service, jobs: jobs.Service{Store: r.store, Requester: r.service.Requester, Launcher: credentialTestLauncher{}}, host: physical.host()}
	accepted, err := o.Prepare(t.Context(), dispatch.SQLitePrepareArgs{App: "hello", Database: "main", IdempotencyKey: "11111111111111111111111111111111"})
	if err != nil {
		t.Fatal(err)
	}
	runner := jobs.Runner{Store: r.store, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.SQLitePrepare: o.task(sqliteprep.PrepareTask)}}
	if err = runner.Run(t.Context(), accepted.OperationID); err != nil {
		t.Fatal("physical prepare", err)
	}
	facts, err := r.store.ReadSQLiteChangeFacts(t.Context(), "hello", scope.Database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	return f, physical, facts
}

func TestSQLiteChangeConcreteSourceBindsGenuineBridgeTask(t *testing.T) {
	f, r, facts := sqliteChangeConnectedPreparation(t)
	var sqlText string
	db, err := sql.Open("sqlite", sqliteChangeURI(r.path(""), "ro"))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_schema WHERE name='t'").Scan(&sqlText); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	artifact := []byte("CREATE TABLE notes(id INTEGER);")
	definitions, err := r.state.ReadSchemaDefinitions(t.Context(), r.database.IncarnationID)
	if err != nil {
		t.Fatal(err)
	}
	var source, destination data.SQLiteSchemaDefinition
	for _, definition := range definitions {
		if definition.Marker == "v1" {
			source = definition
		}
		if definition.Marker == "v2" {
			destination = definition
		}
	}
	migration, err := data.CompileAdditiveMigration(t.Context(), "main", source, []data.CatalogRow{{Type: "table", Name: "t", TableName: "t", SQL: &sqlText}}, artifact)
	if err != nil || migration.Destination.CatalogSHA256 != destination.CatalogSHA256 {
		t.Fatal("bridge catalog does not match compiler", err)
	}
	migration.Destination = destination
	budget, err := sqliteChangeBudget(sqliteChangeTestLimits())
	if err != nil {
		t.Fatal(err)
	}
	budgetSHA, err := budget.SHA256()
	if err != nil {
		t.Fatal(err)
	}
	review := sqliteswap.Review{Artifact: artifact, Migration: migration, BudgetSHA256: budgetSHA}
	raw, err := sqliteswap.EncodeReview(review)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(raw)
	requester, err := datainit.ParseRequester(f.Rig.service.Requester)
	if err != nil {
		t.Fatal(err)
	}
	bounds, _ := f.Rig.policy.p.SQLiteChangeBounds()
	epoch, err := data.NewID()
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := data.RemotePrefix(facts.Replica.Destination.BasePrefix, r.database.IncarnationID, r.database.DatabaseID, data.ReplicaEpochID(epoch))
	if err != nil {
		t.Fatal(err)
	}
	release, err := r.state.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	_, desired, err := r.state.LoadPlan(t.Context(), release.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := sqliteswap.CanonicalSHA256(desired.SchemaCompatibility)
	if err != nil {
		t.Fatal(err)
	}
	manifest := sqliteswap.Manifest{Purpose: sqliteswap.MigrateSchema, Budget: budget, Requester: requester, Facts: facts.Facts, Safety: facts.Safety, Review: sqliteswap.ReviewRef{SHA256: hex.EncodeToString(hash[:]), Size: len(raw)}, Source: source, Destination: destination, Compatible: []sqliteswap.ReleaseRef{{ReleaseID: release.ID, DeclarationSHA256: declaration}}, Bounds: bounds, NewEpoch: data.ReplicaEpochID(epoch), NewPrefix: prefix, RetentionSHA256: facts.Scope.Retention.EvidenceSHA256, IssuedAt: time.Now().UTC(), ExpiresAt: facts.Safety.ExpiresAt}
	planID, err := r.state.SaveSQLiteChangePlan(t.Context(), manifest, review)
	if err != nil {
		t.Fatal(err)
	}
	input, err := r.state.SaveSQLiteChangeInput(t.Context(), sqliteswap.Input{App: "hello", PlanID: planID})
	if err != nil {
		t.Fatal(err)
	}
	submission := jobs.Service{Store: r.state, Requester: requester.String(), Launcher: credentialTestLauncher{}}
	accepted, err := submission.Submit(t.Context(), ops.Intent{Kind: ops.SQLiteMigrate, App: "hello", SecretRef: input}, "22222222222222222222222222222222")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.state.TransitionOperation(t.Context(), accepted.OperationID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	observedTarget, err := f.Rig.inventory.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	targetSHA, err := sqliteswap.CanonicalSHA256(observedTarget.Identity)
	if err != nil || targetSHA != facts.Facts.TargetSHA256 {
		t.Fatal("separately observed target changed", err)
	}
	currentPolicy, err := f.Rig.policy.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Ordinary submission is complete before taking this one host guard.
	guard, err := r.state.AcquireSQLiteMutationGuard(t.Context(), r.database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Release() }()
	hold, err := guard.HoldSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := (replicaRotation{state: r.state, stateRoot: r.root, home: r.home}).artifact(t.Context(), r.replica)
	if err != nil {
		t.Fatal(err)
	}
	units := sqliteChangeUnits{session: r.host().session, home: r.home, app: "hello", writer: release.Units[0], before: before, after: before, paths: []string{r.path("-dir")}}
	check := store.SQLiteChangeCheck{OperationID: accepted.OperationID, AttemptOperationID: accepted.OperationID, PlanID: planID, Stage: sqliteswap.Claimed}
	physical, err := openSQLiteChangeSource(t.Context(), r.database, check, hold, definitions, units, sqliteChangeTestLimits(), nil)
	if err != nil {
		_ = hold.Release()
		t.Fatal(err)
	}
	defer func() { _ = physical.Close() }()
	capability, err := r.state.BindSQLiteChangeSource(t.Context(), accepted.OperationID, guard, physical, currentPolicy, targetSHA)
	if err != nil {
		t.Fatal("concrete bind", err)
	}
	defer func() { _ = capability.Close() }()
	observed, err := physical.RecheckSQLiteChange(t.Context(), check)
	if err != nil || observed.Layout.OperationID != accepted.OperationID || !facts.Prepared.Stopped.Matches(observed.Stopped) {
		t.Fatal(observed, err)
	}
	// No invented prefix observation. The exact access/probe prerequisite remains
	// mandatory, so the real journal must refuse rather than create an attempt.
	_, err = r.state.SQLiteChangeJournal(capability).Claim(t.Context())
	var refusal *sqliteswap.Refusal
	if !errors.As(err, &refusal) || refusal.Code != "new_epoch_authorization_required" {
		t.Fatal("claim did not reach exact prospective authorization gate", err)
	}
	if _, err = r.state.ReadSQLiteChangeAttempt(t.Context(), accepted.OperationID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("refused claim left an attempt", err)
	}
	r.exec.assertNothingStarted(t)
}
