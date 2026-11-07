//go:build linux

package host

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/replicapermits"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/systemd"
)

type sqliteChangeBridgeFixture struct {
	Rig            *deployRig
	App            spec.App
	Initialization datainit.Request
	Preparation    DataPreparation
}

func TestSQLiteChangeBridgeRegistersThroughFactoryDeploy(t *testing.T) {
	_ = newSQLiteChangeBridgeFixture(t)
}
func newSQLiteChangeBridgeFixture(t *testing.T) sqliteChangeBridgeFixture {
	t.Helper()
	root, err := os.MkdirTemp("/work/tmp", "b9-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	return newSQLiteChangeBridgeFixtureAt(t, root)
}
func newSQLiteChangeBridgeFixtureAt(t *testing.T, root string) sqliteChangeBridgeFixture {
	t.Helper()
	r, initializer, request := incarnationInitializationRigPolicyAt(t, root, true)
	initial, err := initializer.Plan(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = initializer.Apply(t.Context(), request.App, initial.ID); err != nil {
		t.Fatal("initialize", err)
	}
	application := initializedApp(t, r, request)
	credentials := backupCredentialService(r.service, r.stateRoot, "main")
	credentialPlan, err := credentials.Plan(t.Context(), request.App, nil)
	if err != nil {
		t.Fatal("credential plan", err)
	}
	packet, err := backupcredentials.DecodePacket([]byte(`{"access_key_id":"bridge-fixture","secret_access_key":"bridge-fixture-secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer packet.Clear()
	if _, err = credentials.Deliver(t.Context(), credentialPlan, packet); err != nil {
		t.Fatal("delivery", err)
	}
	facts := r.service.Data.(DataFacts)
	facts.StateRoot = r.stateRoot
	r.service.Data = facts
	ordinary := r.ordinary
	preparation := r.runner.Executor.(Executor).Engine.PersistentData.(DataPreparation)
	preparation.StateRoot, preparation.Home = r.stateRoot, filepath.Join(t.TempDir(), "home")
	if err = os.Mkdir(preparation.Home, 0700); err != nil {
		t.Fatal(err)
	}
	preparation.Permits = replicapermits.StorePermits{State: r.store, Configs: replication.DiskConfigs{}}
	preparation.Publisher = replication.ArtifactPublisher{StateRoot: r.stateRoot, UnitRoot: filepath.Join(preparation.Home, ".config/systemd/user")}
	services := &preparedServices{}
	preparation.Services = services
	preparation.Units = &systemd.Fake{DaemonReloadFunc: func(context.Context) error { return nil }, JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil }, ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
		if services.active {
			return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
		}
		return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
	}}
	ordinary.PersistentData = preparation
	ordinary.WriterStarts = DataWriterStarts{Store: r.store}
	ordinary.Compatibility = DataCompatibility{Store: r.store}
	r.runner.Executor = Executor{Service: r.service, Engine: ordinary}
	first, err := r.service.Plan(t.Context(), application)
	if err != nil || first.Kind == plan.Conflict {
		t.Fatal("initial writer plan", first.Conflicts, err)
	}
	deployBridgeFactoryPlan(t, r, first.PlanID, "first-writer")
	incarnation, err := r.store.ActiveDataIncarnation(t.Context(), request.App)
	if err != nil {
		t.Fatal(err)
	}
	registered, err := r.store.ReadSchemaDefinitions(t.Context(), incarnation)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := data.CompileSchemaFile(t.Context(), "main", "v2", []byte("CREATE TABLE t(x TEXT); CREATE TABLE notes(id INTEGER);"))
	if err != nil {
		t.Fatal(err)
	}
	sourceCatalog := sqliteChangeStoppedCatalog(t, sqliteChangeDatabasePath(t, r))
	migration, err := data.CompileAdditiveMigration(t.Context(), "main", application.SchemaDefinitions[0], sourceCatalog, []byte("CREATE TABLE notes(id INTEGER);"))
	if err != nil || migration.Destination.CatalogSHA256 != bridge.Definition.CatalogSHA256 {
		t.Fatal("physical source additive catalog differs from bridge", migration.Destination, bridge.Definition, err)
	}
	artifact, _, err := bridge.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	application.SchemaDefinitions = []data.SQLiteSchemaDefinition{bridge.Definition}
	application.SchemaArtifacts = []data.SchemaArtifact{artifact}
	application.Initializers = []data.SchemaInitializer{bridge}
	application.SchemaCompatibility[0].Accepts = []string{"v1", "v2"}
	reviewed, err := r.service.Plan(t.Context(), application)
	if err != nil || reviewed.Kind == plan.Conflict {
		t.Fatal("bridge plan", reviewed.Conflicts, err)
	}
	before, err := r.store.ReadSchemaDefinitions(t.Context(), incarnation)
	if err != nil || !slices.Equal(before, registered) {
		t.Fatal("planning registered a definition", err)
	}
	permits, err := r.store.ReadWriterPermits(t.Context(), incarnation)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(string(permits[0].Database.Root), permits[0].Database.RelativeDirectory, string(permits[0].Database.Filename))
	bytesBefore, err := readSQLiteChangeFixtureFile(path)
	if err != nil {
		t.Fatal(err)
	}
	deployBridgeFactoryPlan(t, r, reviewed.PlanID, "bridge-writer")
	after, err := r.store.ReadSchemaDefinitions(t.Context(), incarnation)
	if err != nil || !slices.Contains(after, bridge.Definition) || len(after) != len(registered)+1 {
		t.Fatal("bridge definition missing", after, err)
	}
	bytesAfter, err := readSQLiteChangeFixtureFile(path)
	if err != nil || !slices.Equal(bytesBefore, bytesAfter) {
		t.Fatal("bridge ran schema SQL", err)
	}
	schemas, err := r.store.ReadSQLiteChangeFacts(t.Context(), request.App, permits[0].Database.DatabaseID)
	if err == nil {
		t.Fatal("bridge invented prepared point", schemas)
	}
	return sqliteChangeBridgeFixture{Rig: r, App: application, Initialization: request, Preparation: preparation}
}
func deployBridgeFactoryPlan(t *testing.T, r *deployRig, planID, key string) {
	t.Helper()
	factory := newServerFactory("test", "deploy", func(context.Context, string) (*Runtime, error) {
		return &Runtime{Inventory: r.inventory, Planner: r.service, Jobs: jobs.Service{Store: r.store, Launcher: r.launcher, Requester: r.service.Requester}, Authorize: r.service.Authorize, close: func() error { return nil }}, nil
	}, nil)
	server, err := factory.Build(t.Context(), "apply")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = factory.Close() }()
	args, _ := json.Marshal(dispatch.ApplyArgs{PlanID: planID, IdempotencyKey: key})
	request, err := dispatch.EncodeRequest(dispatch.Request{SchemaVersion: 1, Op: "apply", RequestID: "bridge-test", Args: args})
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := server.Handle(t.Context(), bytes.NewReader(request))
	if err != nil {
		t.Fatal("factory apply", err)
	}
	accepted := envelope.Data.(jobs.Accepted)
	if err = r.runner.Run(t.Context(), accepted.OperationID); err != nil {
		t.Fatal("deploy runner", err)
	}
}

func sqliteChangeDatabasePath(t *testing.T, r *deployRig) string {
	t.Helper()
	incarnation, err := r.store.ActiveDataIncarnation(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	permits, err := r.store.ReadWriterPermits(t.Context(), incarnation)
	if err != nil || len(permits) != 1 {
		t.Fatal("exact fixture database", err)
	}
	b := permits[0].Database
	return filepath.Join(string(b.Root), b.RelativeDirectory, string(b.Filename))
}
func sqliteChangeStoppedCatalog(t *testing.T, path string) []data.CatalogRow {
	t.Helper()
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=query_only(ON)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(t.Context(), "SELECT type,name,tbl_name,sql FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' AND name<>'brine_schema_marker' ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	catalog := []data.CatalogRow{}
	for rows.Next() {
		catalog = append(catalog, scanSQLiteChangeCatalog(t, rows))
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return catalog
}
func scanSQLiteChangeCatalog(t *testing.T, rows *sql.Rows) data.CatalogRow {
	t.Helper()
	var row data.CatalogRow
	var text sql.NullString
	if err := rows.Scan(&row.Type, &row.Name, &row.TableName, &text); err != nil {
		t.Fatal(err)
	}
	if text.Valid {
		row.SQL = &text.String
	}
	return row
}

func readSQLiteChangeFixtureFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(filepath.Base(path))
}
