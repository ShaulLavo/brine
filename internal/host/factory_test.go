package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/secrets"
)

func newServerFactory(version, marker string, open func(context.Context, string) (*Runtime, error), inventory func(context.Context) (dispatch.Inventory, error)) *ServerFactory {
	wrap := func(ctx context.Context, _ string, authenticated string) (*Runtime, error) {
		return open(ctx, authenticated)
	}
	return &ServerFactory{
		version:            version,
		authenticated:      marker,
		openReadOnly:       wrap,
		previewOpen:        OpenPreview,
		openMetadataPlan:   wrap,
		openMetadataSubmit: wrap,
		openHostMutating:   open,
		inventory:          inventory,
		readinessInventory: inventory,
		diagnosticStateDir: "/home/brine/.local/state/brine",
	}
}

func retainedDispatchOperations(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../dispatch/protocol.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || spec.Names[0].Name != "operations" || len(spec.Values) != 1 {
			return true
		}
		lit, ok := spec.Values[0].(*ast.CompositeLit)
		if !ok {
			return true
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.BasicLit)
			if !ok || key.Kind != token.STRING {
				continue
			}
			unquoted, err := strconv.Unquote(key.Value)
			if err != nil {
				t.Fatal(err)
			}
			ops = append(ops, unquoted)
		}
		return false
	})
	if len(ops) == 0 {
		t.Fatal("failed to read retained operations from internal/dispatch/protocol.go")
	}
	slices.Sort(ops)
	return ops
}

func TestTrustedMarkerGateAndCapabilityRoutingForEveryOperation(t *testing.T) {
	ops := retainedDispatchOperations(t)
	for _, marker := range []string{"", "wrong", "deploy"} {
		for _, op := range ops {
			t.Run(marker+"/"+op, func(t *testing.T) {
				assertOperationRouting(t, marker, op, false)
			})
		}
		t.Run(marker+"/reconcile_dry_run", func(t *testing.T) {
			assertOperationRouting(t, marker, "reconcile", true)
		})
	}
}

func assertOperationRouting(t *testing.T, marker, op string, dryRunReconcile bool) {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	counts := map[string]int{}
	makeOpener := func(name string) func(context.Context, string, string) (*Runtime, error) {
		return func(_ context.Context, gotOp, captured string) (*Runtime, error) {
			counts[name]++
			if captured != "deploy" {
				t.Fatalf("untrusted marker %q reached %s for %s", captured, name, gotOp)
			}
			if name != "read_only" && name != "preview" {
				if err := os.MkdirAll(state, 0700); err != nil {
					t.Fatal(err)
				}
			}
			return &Runtime{close: func() error { return nil }}, nil
		}
	}
	f := &ServerFactory{
		version:       "fixture",
		authenticated: marker,
		openReadOnly:  makeOpener("read_only"),
		previewOpen: func(ctx context.Context, captured string) (*Runtime, error) {
			return makeOpener("preview")(ctx, op, captured)
		},
		openMetadataPlan:   makeOpener("metadata_plan"),
		openMetadataSubmit: makeOpener("metadata_submit"),
		openHostMutating: func(ctx context.Context, captured string) (*Runtime, error) {
			return makeOpener("host_mutating")(ctx, op, captured)
		},
		inventory:          func(context.Context) (dispatch.Inventory, error) { counts["inventory"]++; return nil, nil },
		readinessInventory: func(context.Context) (dispatch.Inventory, error) { counts["readiness_inventory"]++; return nil, nil },
		diagnosticStateDir: state,
	}
	ctx := context.Background()
	if dryRunReconcile {
		verifyDryRunReconcile(t, f, op)
		return
	}
	_, err := f.Build(ctx, op)
	allowed := op == "ping" || marker == "deploy"
	if allowed && err != nil || !allowed && (err == nil || result.Classify(err).Code() != result.DispatchOperationRefused) {
		t.Fatalf("op=%s marker=%q allowed=%v error=%v", op, marker, allowed, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if !allowed {
		assertOnlyCounts(t, op, counts, nil)
		return
	}
	cap, ok := dispatch.ResolveCapability(ctx, op)
	if !ok {
		t.Fatalf("unresolved capability for %s", op)
	}
	want := expectedOpenerFor(op, cap)
	assertOnlyCounts(t, op, counts, want)
	if cap == dispatch.CapabilityPure || cap == dispatch.CapabilityReadOnly {
		if _, err := os.Stat(state); !os.IsNotExist(err) {
			t.Fatalf("read-only or pure op %s created state directory", op)
		}
	}
}

func verifyDryRunReconcile(t *testing.T, f *ServerFactory, op string) {
	t.Helper()
	raw, _ := json.Marshal(dispatch.ReconcileArgs{DryRun: true})
	request, err := dispatch.EncodeRequest(dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: op, RequestID: "dry-check", Args: raw})
	if err != nil {
		t.Fatal(err)
	}
	var seenCap dispatch.Capability
	var previewOpened, writerOpened int
	origPreview := f.previewOpen
	f.previewOpen = func(ctx context.Context, auth string) (*Runtime, error) {
		previewOpened++
		var ok bool
		seenCap, ok = dispatch.ResolveCapability(ctx, op)
		if !ok {
			t.Fatal("missing capability in dry-run preview")
		}
		return origPreview(ctx, auth)
	}
	f.openMetadataSubmit = func(context.Context, string, string) (*Runtime, error) {
		writerOpened++
		return nil, nil
	}
	server := dispatch.NewServer("fixture", nil)
	server.Factory = f.Build
	_, err = server.Handle(context.Background(), bytes.NewReader(request))
	if f.authenticated != "deploy" {
		if err == nil || result.Classify(err).Code() != result.DispatchOperationRefused || previewOpened != 0 || writerOpened != 0 {
			t.Fatalf("unauthenticated dry-run reconcile: err=%v preview=%d writer=%d", err, previewOpened, writerOpened)
		}
		return
	}
	if previewOpened != 1 || writerOpened != 0 || seenCap != dispatch.CapabilityReadOnly {
		t.Fatalf("dry-run reconcile routing wrong: preview=%d writer=%d cap=%q err=%v", previewOpened, writerOpened, seenCap, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func expectedOpenerFor(op string, cap dispatch.Capability) map[string]int {
	switch cap {
	case dispatch.CapabilityPure:
		return nil
	case dispatch.CapabilityReadOnly:
		switch op {
		case "operation", "sqlite_backup_status", "readiness":
			return nil
		case "inventory", "diagnose", "logs":
			return map[string]int{"inventory": 1}
		case "reconcile":
			return map[string]int{"preview": 1}
		default:
			return map[string]int{"read_only": 1}
		}
	case dispatch.CapabilityMetadataPlan:
		return map[string]int{"metadata_plan": 1}
	case dispatch.CapabilityMetadataSubmit:
		return map[string]int{"metadata_submit": 1}
	case dispatch.CapabilityHostMutating:
		return map[string]int{"host_mutating": 1}
	default:
		return nil
	}
}

func assertOnlyCounts(t *testing.T, op string, got, want map[string]int) {
	t.Helper()
	for name, count := range got {
		if want[name] != count {
			t.Fatalf("op=%s opener %s called %d times, want %d (all=%v)", op, name, count, want[name], got)
		}
	}
	for name, count := range want {
		if got[name] != count {
			t.Fatalf("op=%s opener %s called %d times, want %d (all=%v)", op, name, got[name], count, got)
		}
	}
}

func TestFactoryRequiresRuntimeAuthorizationForEveryWriterOperation(t *testing.T) {
	specBytes, err := os.ReadFile("../spec/testdata/valid-minimal.toml")
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	id := strings.Repeat("b", 32)
	initBytes := []byte(`{"definition":{"database":"main","marker":"v1","catalog_sha256":"688d95e9133c228079e32bcbdad7325064146b7b1be403a7bbe4a8b83a9c4134"},"statements":["CREATE TABLE t(x TEXT)"]}`)
	initSum := sha256.Sum256(initBytes)
	credSet, err := dispatch.EncodeBackupCredentialSet("hello", "main", digest, []byte(`{"access_key_id":"AKIAFIXTURE","secret_access_key":"SECRETFIXTURE"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(credSet)
	archiveCredSet, err := dispatch.EncodeArchiveCredentialSet(id, id, id, digest, []byte(`{"access_key_id":"AKIAFIXTURE","secret_access_key":"SECRETFIXTURE"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(archiveCredSet)

	args := map[string]any{
		"plan":                     dispatch.PlanArgs{Spec: string(specBytes)},
		"config_set":               dispatch.ConfigArgs{App: "hello", Edits: []apps.Edit{{Key: "environment.FOO", Value: "bar", Action: "set"}}},
		"lifecycle":                dispatch.LifecycleArgs{App: "hello", Action: plan.StopApp},
		"rollback":                 dispatch.RollbackArgs{App: "hello", ReleaseID: ""},
		"data_prepare_plan":        dispatch.PlanArgs{Spec: string(specBytes)},
		"data_init_plan":           dispatch.DataInitPlanArgs{App: "hello", FirstReleasePlan: digest, Artifact: "sha256:" + hex.EncodeToString(initSum[:]), ArtifactBytes: initBytes},
		"backup_credentials_plan":  dispatch.BackupCredentialPlanArgs{App: "hello", Database: "main"},
		"archive_credentials_plan": dispatch.ArchiveCredentialPlanArgs{ArchiveID: id, Binding: id, Epoch: id},
		"apply":                    dispatch.ApplyArgs{PlanID: digest, IdempotencyKey: "fixture-key"},
		"reconcile":                dispatch.ReconcileArgs{DryRun: false},
		"resolve":                  dispatch.ResolveArgs{OperationID: id, IdempotencyKey: "fixture-key"},
		"restore_test":             dispatch.RestoreTestArgs{App: "hello", Database: "main"},
		"data_init_apply":          dispatch.DataInitApplyArgs{App: "hello", PlanID: digest},
		"sqlite_prepare":           dispatch.SQLitePrepareArgs{App: "hello", Database: "main", IdempotencyKey: id},
		"sqlite_prepare_abandon":   dispatch.SQLiteAbandonArgs{PreparationID: id, IdempotencyKey: id},
		"sqlite_retire_resolve":    dispatch.SQLiteRetireResolveArgs{OperationID: id, Disposition: "continue", IdempotencyKey: "fixture-key"},
		"secret_set":               dispatch.SecretArgs{App: "hello", Reference: "token", Value: []byte("fixture")},
		"backup_credentials_set":   credSet,
		"archive_credentials_set":  archiveCredSet,
	}
	for _, op := range retainedDispatchOperations(t) {
		cap, _ := dispatch.ResolveCapability(context.Background(), op)
		if !cap.RequiresAuthorization() {
			continue
		}
		arg, ok := args[op]
		if !ok {
			t.Fatalf("missing writer auth test fixture for %s", op)
		}
		for _, deny := range []bool{false, true} {
			var authorize dispatch.Authorization
			if deny {
				authorize = func(context.Context, dispatch.Class) error { return result.New(result.PolicyRefused, nil) }
			}
			f := newServerFactory("fixture", "deploy", func(context.Context, string) (*Runtime, error) {
				return &Runtime{Authorize: authorize, close: func() error { return nil }}, nil
			}, nil)
			server, err := f.Build(context.Background(), op)
			if err != nil {
				t.Fatalf("op=%s build error=%v", op, err)
			}
			raw, err := json.Marshal(arg)
			if err != nil {
				t.Fatal(err)
			}
			request, err := dispatch.EncodeRequest(dispatch.Request{SchemaVersion: 1, Op: op, RequestID: "fixture", Args: raw})
			if err != nil {
				t.Fatal(err)
			}
			response, err := server.Handle(context.Background(), bytes.NewReader(request))
			code := result.DispatchOperationRefused
			if deny {
				code = result.PolicyRefused
			}
			if err == nil || response.OK || result.Classify(err).Code() != code {
				t.Fatalf("op=%s deny=%v got=%v want=%s", op, deny, err, code)
			}
		}
	}
}

func TestFactoryWiresRealReconciler(t *testing.T) {
	r := newDeployRig(t)
	factory := newServerFactory("fixture", "deploy", func(context.Context, string) (*Runtime, error) {
		return &Runtime{Reconciler: r.server.Reconciler, Authorize: r.service.Authorize, close: func() error { return nil }}, nil
	}, nil)
	defer factory.Close()
	server, err := factory.Build(context.Background(), "reconcile")
	if err != nil || server.Reconciler == nil {
		t.Fatalf("production recovery missing: %v", err)
	}
}

func TestFactoryWiresConfigAndSecrets(t *testing.T) {
	config := &apps.Service{}
	secret := &secrets.Service{}
	factory := newServerFactory("fixture", "deploy", func(context.Context, string) (*Runtime, error) {
		return &Runtime{Config: config, Secrets: secret, close: func() error { return nil }}, nil
	}, nil)
	defer factory.Close()
	server, err := factory.Build(context.Background(), "config_set")
	if err != nil || server.Config != config || server.Secrets != secret {
		t.Fatalf("config/secret wiring missing: %v", err)
	}
}
