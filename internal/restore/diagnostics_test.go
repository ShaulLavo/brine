package restore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/result"
)

// Every reason the engine can return must name its check, and the table may
// not keep reasons the engine no longer returns.
func TestEveryReasonHasACheck(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	reason := regexp.MustCompile(`(?:refuse\(|Error\{Code: )"([a-z_]+)"`)
	used := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "diagnostics.go" {
			continue
		}
		// #nosec G304 -- Reads this package's own sources.
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range reason.FindAllStringSubmatch(string(source), -1) {
			used[match[1]] = true
		}
	}
	for code := range used {
		if _, ok := reasonChecks[code]; !ok {
			t.Errorf("reason %q has no check", code)
		}
	}
	for code := range reasonChecks {
		if !used[code] {
			t.Errorf("reason %q is never returned", code)
		}
	}
}

func TestRestoreTestNamesTheFailedCheck(t *testing.T) {
	cases := []struct {
		name   string
		data   string
		change func(*testing.T, *SQLiteEngine, *SQLiteRequest)
		want   result.RestoreTestDiagnostics
	}{
		{"backups missing", fixtureSQL, func(t *testing.T, e *SQLiteEngine, _ *SQLiteRequest) { serveNoBackups(t, e) },
			result.RestoreTestDiagnostics{Check: result.RestoreCheckRestorePoint, Reason: "snapshot_http_status"}},
		{"foreign keys", fixtureSQL + `CREATE TABLE parent(id INTEGER PRIMARY KEY); CREATE TABLE child(parent INTEGER REFERENCES parent(id)); INSERT INTO child VALUES(9);`, nil,
			result.RestoreTestDiagnostics{Check: result.RestoreCheckForeignKeys, Reason: "foreign_key_check"}},
		{"schema marker", fixtureSQL, func(_ *testing.T, _ *SQLiteEngine, r *SQLiteRequest) { r.ExpectedSchema.Marker = "fixture-v2" },
			result.RestoreTestDiagnostics{Check: result.RestoreCheckSchema, Reason: "schema_mismatch", Schema: &result.SchemaMismatch{Accepted: []string{"fixture-v2"}, Observed: "fixture-v1"}}},
		{"accepted schemas", fixtureSQL, func(_ *testing.T, _ *SQLiteEngine, r *SQLiteRequest) {
			other := r.ExpectedSchema
			other.Marker, other.CatalogSHA256 = "fixture-v2", strings.Repeat("b", 64)
			r.AcceptedSchemas, r.ExpectedSchema = []SQLiteSchemaObservation{other, emptySchema()}, SQLiteSchemaObservation{}
		},
			result.RestoreTestDiagnostics{Check: result.RestoreCheckSchema, Reason: "schema_mismatch", Schema: &result.SchemaMismatch{Accepted: []string{"fixture-v2", "brine-empty-v1"}, Observed: "fixture-v1"}}},
		{"schema catalog", fixtureSQL, func(_ *testing.T, _ *SQLiteEngine, r *SQLiteRequest) {
			r.ExpectedSchema.CatalogSHA256 = strings.Repeat("b", 64)
		},
			result.RestoreTestDiagnostics{Check: result.RestoreCheckSchema, Reason: "schema_mismatch"}},
		{"row count", fixtureSQL, func(_ *testing.T, _ *SQLiteEngine, r *SQLiteRequest) {
			r.Invariants = []Invariant{{Kind: RowCount, Table: "fixture_commits", Count: 3}}
		}, result.RestoreTestDiagnostics{Check: result.RestoreCheckInvariant, Reason: "invariant_failed", Invariant: &result.InvariantMismatch{Kind: "row_count", Table: "fixture_commits", Expected: 3, Actual: 1}}},
		{"integer range", fixtureSQL, func(_ *testing.T, _ *SQLiteEngine, r *SQLiteRequest) {
			r.Invariants = []Invariant{{Kind: IntegerRange, Table: "fixture_commits", Column: "sequence", Minimum: 0, Maximum: 5}}
		}, result.RestoreTestDiagnostics{Check: result.RestoreCheckInvariant, Reason: "invariant_failed", Invariant: &result.InvariantMismatch{Kind: "integer_range", Table: "fixture_commits", Column: "sequence", Expected: 0, Actual: 1}}},
		{"missing table", fixtureSQL, func(_ *testing.T, _ *SQLiteEngine, r *SQLiteRequest) {
			r.Invariants = []Invariant{{Kind: RowCount, Table: "notes", Count: 1}}
		}, result.RestoreTestDiagnostics{Check: result.RestoreCheckInvariant, Reason: "invariant_table_missing"}},
		{"credentials", fixtureSQL, func(_ *testing.T, e *SQLiteEngine, _ *SQLiteRequest) {
			e.Credentials = CredentialReaderFunc(func(context.Context, string) (Credentials, error) { return Credentials{}, errors.New("gone") })
		}, result.RestoreTestDiagnostics{Check: result.RestoreCheckCredentials, Reason: "credentials_unavailable"}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			e, request, _ := setup(t, fixture(t, tt.data))
			request.Sentinel = nil
			if tt.change != nil {
				tt.change(t, e, &request)
			}
			_, err := e.Test(context.Background(), request)
			if err == nil {
				t.Fatal("restore test passed")
			}
			assertDiagnostics(t, Diagnose(err), tt.want)
		})
	}
}

func TestDiagnoseWithoutAnEngineReason(t *testing.T) {
	assertDiagnostics(t, Diagnose(refuse("deadline")), result.RestoreTestDiagnostics{Check: result.RestoreCheckTimeout, Reason: "deadline"})
	assertDiagnostics(t, Diagnose(context.DeadlineExceeded), result.RestoreTestDiagnostics{Check: result.RestoreCheckTimeout, Reason: "deadline"})
	assertDiagnostics(t, Diagnose(errors.New("unexpected")), result.RestoreTestDiagnostics{Check: result.RestoreCheckInternal, Reason: "unclassified"})
	assertDiagnostics(t, Diagnose(refuse("integrity_check")), result.RestoreTestDiagnostics{Check: result.RestoreCheckIntegrity, Reason: "integrity_check"})
}

// serveNoBackups points the binding at an empty bucket.
func serveNoBackups(t *testing.T, e *SQLiteEngine) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "NoSuchKey", http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	bindings := e.Bindings
	e.Bindings = BindingReaderFunc(func(ctx context.Context, id, epoch string) (Binding, error) {
		b, err := bindings.ReadBinding(ctx, id, epoch)
		b.Destination.Endpoint = server.URL
		return b, err
	})
}

func assertDiagnostics(t *testing.T, got, want result.RestoreTestDiagnostics) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("diagnostics = %+v %+v %+v, want %+v %+v %+v", got, got.Invariant, got.Schema, want, want.Invariant, want.Schema)
	}
	if !got.Valid() {
		t.Fatalf("diagnostics %+v are not valid", got)
	}
}

func emptySchema() SQLiteSchemaObservation {
	return SQLiteSchemaObservation{State: VerifiedEmpty, Marker: "brine-empty-v1", CatalogSHA256: "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"}
}

// A step that fails because the test's own budget ran out is a timeout, and
// the step stays the reason.
func TestBudgetExpiryKeepsTheFailedStep(t *testing.T) {
	e, request, _ := setup(t, fixture(t, fixtureSQL))
	request.Sentinel = nil
	request.Budget = 50 * time.Millisecond
	e.Bindings = BindingReaderFunc(func(ctx context.Context, _, _ string) (Binding, error) {
		<-ctx.Done()
		return Binding{}, ctx.Err()
	})
	_, err := e.Test(context.Background(), request)
	assertDiagnostics(t, Diagnose(err), result.RestoreTestDiagnostics{Check: result.RestoreCheckTimeout, Reason: "binding_unavailable"})
}

func TestCorruptCopyFailsIntegrity(t *testing.T) {
	data := fixture(t, fixtureSQL+`CREATE INDEX commits_marker ON fixture_commits(marker);`)
	if len(data) != 3*4096 {
		t.Fatalf("fixture has %d bytes, want three 4096-byte pages", len(data))
	}
	// The last page holds the index. Damaged cells make it disagree with the table.
	for i := len(data) - 40; i < len(data)-8; i++ {
		data[i] ^= 0x55
	}
	e, request, _ := setup(t, data)
	request.Sentinel = nil
	_, err := e.Test(context.Background(), request)
	assertDiagnostics(t, Diagnose(err), result.RestoreTestDiagnostics{Check: result.RestoreCheckIntegrity, Reason: "integrity_check"})
}
