//go:build linux

package host

import (
	"context"
	"database/sql"
	"path/filepath"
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
	err := restoreFailure(ctx, &restore.Error{Code: "ltx_restore_failed"})
	details, ok := result.Classify(err).Details().(*result.RestoreTestDiagnostics)
	if !ok || *details != (result.RestoreTestDiagnostics{Check: result.RestoreCheckTimeout, Reason: "ltx_restore_failed"}) {
		t.Fatalf("expired restore: %+v", details)
	}
	err = restoreFailure(context.Background(), &restore.Error{Code: "ltx_plan_failed"})
	if details, _ := result.Classify(err).Details().(*result.RestoreTestDiagnostics); details == nil || details.Check != result.RestoreCheckRestorePoint {
		t.Fatalf("missing restore point: %+v", details)
	}
}
