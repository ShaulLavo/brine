//go:build linux

package host

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

func TestRestoreFactoryDoesNotOpenMutationRuntime(t *testing.T) {
	submitOpens := 0
	factory := newServerFactory(func(context.Context, string) (*Runtime, error) {
		t.Fatal("restore opened full deploy runtime")
		return nil, nil
	}, func(context.Context) (dispatch.Inventory, error) {
		t.Fatal("restore inspected live host inventory")
		return nil, nil
	})
	factory.openMetadataSubmit = func(_ context.Context, op, authenticated string) (*Runtime, error) {
		submitOpens++
		if op != "restore_test" || authenticated != "deploy" {
			t.Fatalf("unexpected restore metadata open: op=%q auth=%q", op, authenticated)
		}
		return &Runtime{
			RestoreTests: restoreSubmitter{},
			Authorize:    func(context.Context, dispatch.Class) error { return nil },
			close:        func() error { return nil },
		}, nil
	}
	server, err := factory.Build(context.Background(), "restore_test")
	if err != nil || server.RestoreTests == nil || submitOpens != 1 {
		t.Fatalf("restore submitter not wired: err=%v opens=%d", err, submitOpens)
	}
	if err := factory.Close(); err != nil {
		t.Fatal(err)
	}
}
func TestRestoreDeclarationsUseOnlySelectedCommittedDatabase(t *testing.T) {
	scope := store.CredentialScope{Database: data.SQLiteDatabaseBinding{Name: "main", Root: "/never-open-live"}, Replica: data.ReplicaBinding{BindingID: data.ReplicaBindingID(strings.Repeat("a", 32)), EpochID: data.ReplicaEpochID(strings.Repeat("b", 32)), Committed: true}}
	declarations := store.WriterSchema{Desired: policy.Desired{SchemaCompatibility: []data.SQLiteSchemaCompatibility{{Database: "main", Accepts: []string{"v1", data.EmptyMarker}}}, RestoreInvariants: []data.RestoreInvariant{{Database: "main", Kind: "row_count", Table: "orders", Count: 7}, {Database: "audit", Kind: "non_null", Table: "events", Column: "message"}}}, Definitions: []data.SQLiteSchemaDefinition{{Database: "main", Marker: "v1", CatalogSHA256: strings.Repeat("c", 64)}}}
	request, err := restoreRequest(scope, declarations, dispatch.RestoreTestArgs{App: "hello", Database: "main"})
	if err != nil || !request.Latest || !request.Source.LTX.Recoverability || len(request.AcceptedSchemas) != 2 || len(request.Invariants) != 1 || request.Invariants[0].Table != "orders" {
		t.Fatal("committed selected declarations lost", err)
	}
	if request.Source.LTX.Barrier != nil {
		t.Fatal("read-only test invented upload evidence")
	}
}
func TestFixedRestoreObserverUsesCallerIsolatedTransaction(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	observer := restoreSchemaObserver{database: "main"}
	schema, err := observer.Observe(context.Background(), tx)
	if err != nil || schema.State != restore.VerifiedEmpty || schema.CatalogSHA256 != data.EmptyCatalogSHA256 {
		t.Fatal("fixed isolated observer failed", err)
	}
}

func TestRestoreTestNamesItsMissingSource(t *testing.T) {
	_, err := (restoreTests{stateDir: filepath.Join(t.TempDir(), "absent")}).Check(context.Background(), dispatch.RestoreTestArgs{App: "notes", Database: "main"}, "op1")
	details, ok := result.Classify(err).Details().(*result.RestoreTestDiagnostics)
	if !ok || *details != (result.RestoreTestDiagnostics{Check: result.RestoreCheckSource, Reason: "control_store_unavailable"}) {
		t.Fatalf("missing control store: %v %+v", err, details)
	}
}

func TestRestoreFailurePastItsDeadlineIsATimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), -time.Second)
	defer cancel()
	err := timedOutAfter(ctx, sourceFailure("control_store_unavailable", context.DeadlineExceeded))
	assertRestoreDiagnostics(t, err, result.RestoreTestDiagnostics{Check: result.RestoreCheckTimeout, Reason: "control_store_unavailable"})
	err = timedOutAfter(context.Background(), restoreFailure(&restore.Error{Code: "ltx_plan_failed"}))
	assertRestoreDiagnostics(t, err, result.RestoreTestDiagnostics{Check: result.RestoreCheckRestorePoint, Reason: "ltx_plan_failed"})
	if err := timedOutAfter(ctx, result.New(result.PolicyRefused, nil)); result.Classify(err).Code() != result.PolicyRefused {
		t.Fatalf("a policy denial became %v", err)
	}
}

func TestRestoreSourceFailuresAreHonest(t *testing.T) {
	two := []store.CredentialScope{{Database: data.SQLiteDatabaseBinding{Name: "main"}}, {Database: data.SQLiteDatabaseBinding{Name: "audit"}}}
	_, ambiguous := selectRestoreScope(two, "")
	_, missing := selectRestoreScope(two, "cache")
	if scope, err := selectRestoreScope(two, "audit"); err != nil || scope.Database.Name != "audit" {
		t.Fatalf("named database: %+v %v", scope, err)
	}
	cases := []struct {
		err  error
		want string
	}{
		{ambiguous, "database_ambiguous"},
		{missing, "database_not_found"},
		{lookupFailure("point_not_found", "point_not_ready", store.ErrNotFound), "point_not_found"},
		{lookupFailure("point_not_found", "point_not_ready", store.ErrConflict), "point_not_ready"},
		{lookupFailure("app_not_found", "app_not_found", errors.New("database is locked")), "control_store_unavailable"},
		{lookupFailure("app_not_found", "app_not_found", &store.IntegrityError{}), "control_record_invalid"},
		{restoreInputFailure(&store.IntegrityError{}), "task_input_invalid"},
		{restoreInputFailure(errors.New("disk I/O error")), "control_store_unavailable"},
	}
	for _, c := range cases {
		assertRestoreDiagnostics(t, c.err, result.RestoreTestDiagnostics{Check: result.RestoreCheckSource, Reason: c.want})
	}
	for _, err := range []error{store.ErrNotFound, store.ErrConflict} {
		if got := result.Classify(restoreInputFailure(err)).Code(); got != result.PolicyRefused {
			t.Fatalf("%v became %s, want a policy denial", err, got)
		}
	}
}

// A restore directory the test cannot make private is a workspace failure,
// not an unclassified one.
func TestUnusableRestoreRootIsAWorkspaceFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "restores"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := ensurePrivateChild(dir, "restores")
	if err == nil {
		t.Fatal("a file accepted as the restore directory")
	}
	assertRestoreDiagnostics(t, workspaceFailure(err), result.RestoreTestDiagnostics{Check: result.RestoreCheckWorkspace, Reason: "restore_root_unavailable"})
}

func assertRestoreDiagnostics(t *testing.T, err error, want result.RestoreTestDiagnostics) {
	t.Helper()
	got, ok := result.Classify(err).Details().(*result.RestoreTestDiagnostics)
	if !ok || !reflect.DeepEqual(*got, want) {
		t.Fatalf("diagnostics of %v = %+v, want %+v", err, got, want)
	}
}
