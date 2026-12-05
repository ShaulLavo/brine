package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/reconcile"
	"github.com/ShaulLavo/brine/internal/result"
)

func TestRetainedOperationCapabilityTable(t *testing.T) {
	expected := map[string]Capability{
		"ping":                     CapabilityPure,
		"inventory":                CapabilityReadOnly,
		"readiness":                CapabilityReadOnly,
		"status":                   CapabilityReadOnly,
		"logs":                     CapabilityReadOnly,
		"diagnose":                 CapabilityReadOnly,
		"operation":                CapabilityReadOnly,
		"deploy_operation":         CapabilityReadOnly,
		"deploy_state":             CapabilityReadOnly,
		"deploy_checkpoint":        CapabilityReadOnly,
		"sqlite_backup_status":     CapabilityReadOnly,
		"archive_status":           CapabilityReadOnly,
		"sqlite_retire_inspect":    CapabilityReadOnly,
		"plan":                     CapabilityMetadataPlan,
		"config_set":               CapabilityMetadataPlan,
		"lifecycle":                CapabilityMetadataPlan,
		"rollback":                 CapabilityMetadataPlan,
		"data_prepare_plan":        CapabilityMetadataPlan,
		"data_init_plan":           CapabilityMetadataPlan,
		"backup_credentials_plan":  CapabilityMetadataPlan,
		"archive_credentials_plan": CapabilityMetadataPlan,
		"apply":                    CapabilityMetadataSubmit,
		"reconcile":                CapabilityMetadataSubmit,
		"resolve":                  CapabilityMetadataSubmit,
		"restore_test":             CapabilityMetadataSubmit,
		"data_init_apply":          CapabilityMetadataSubmit,
		"sqlite_prepare":           CapabilityMetadataSubmit,
		"sqlite_prepare_abandon":   CapabilityMetadataSubmit,
		"sqlite_retire_resolve":    CapabilityMetadataSubmit,
		"secret_set":               CapabilityHostMutating,
		"backup_credentials_set":   CapabilityHostMutating,
		"archive_credentials_set":  CapabilityHostMutating,
	}
	if len(operations) != len(expected) {
		t.Fatalf("operations table has %d entries, expected %d", len(operations), len(expected))
	}
	for op, entry := range operations {
		want, ok := expected[op]
		if !ok {
			t.Fatalf("unexpected operation %q in table", op)
		}
		if entry.capability != want {
			t.Fatalf("op=%s capability=%q want=%q", op, entry.capability, want)
		}
		got, resolved := ResolveCapability(context.Background(), op)
		if !resolved || got != want {
			t.Fatalf("ResolveCapability(%q)=%q,%t want %q,true", op, got, resolved, want)
		}
		class, classOK := ClassOf(op)
		if !classOK || class != want.Class() {
			t.Fatalf("ClassOf(%q)=%q,%t want %q,true", op, class, classOK, want.Class())
		}
	}
	if _, ok := ResolveCapability(context.Background(), "shell"); ok {
		t.Fatal("unknown operation resolved")
	}
}

func TestReconcileDryRunSwitchesFactoryCapabilityAndAuthorization(t *testing.T) {
	for _, dry := range []bool{true, false} {
		name := "live"
		if dry {
			name = "dry_run"
		}
		t.Run(name, func(t *testing.T) {
			assertReconcileDryRunCapability(t, dry)
		})
	}
}

type recordingMutatingDenyAuthorizer struct {
	calls int
	class Class
}

func (a *recordingMutatingDenyAuthorizer) authorize(_ context.Context, class Class) error {
	a.calls++
	a.class = class
	if class == Mutating {
		return result.New(result.PolicyRefused, nil)
	}
	return nil
}

func assertReconcileDryRunCapability(t *testing.T, dry bool) {
	t.Helper()
	var seenCap Capability
	auth := &recordingMutatingDenyAuthorizer{}
	server := NewServer("fixture", nil)
	server.Factory = func(ctx context.Context, op string) (*Server, error) {
		var ok bool
		seenCap, ok = ResolveCapability(ctx, op)
		if !ok {
			t.Fatalf("unrecognized op %s", op)
		}
		configured := NewServer("fixture", nil).WithJobs(nil, auth.authorize)
		configured.Reconciler = reconcileDryOnlyFake{}
		return configured, nil
	}
	raw, _ := json.Marshal(ReconcileArgs{DryRun: dry})
	request, err := EncodeRequest(Request{Source: "fixture+test", SchemaVersion: SchemaVersion, Op: "reconcile", RequestID: "reconcile-cap", Args: raw})
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Handle(context.Background(), bytes.NewReader(request))
	if dry {
		if err != nil || !response.OK {
			t.Fatalf("dry-run reconcile failed: %+v %v", response, err)
		}
		if seenCap != CapabilityReadOnly || auth.class != ReadOnly || auth.calls != 1 {
			t.Fatalf("dry-run cap=%q class=%q authCalls=%d", seenCap, auth.class, auth.calls)
		}
		return
	}
	if err == nil || response.OK || result.Classify(err).Code() != result.PolicyRefused {
		t.Fatalf("live reconcile did not run mutating authorization: %+v %v", response, err)
	}
	if seenCap != CapabilityMetadataSubmit || auth.class != Mutating || auth.calls != 1 {
		t.Fatalf("live cap=%q class=%q authCalls=%d", seenCap, auth.class, auth.calls)
	}
}

type reconcileDryOnlyFake struct{}

func (reconcileDryOnlyFake) Reconcile(context.Context) (reconcile.Report, error) {
	return reconcile.Report{}, result.New(result.DispatchOperationRefused, nil)
}

func (reconcileDryOnlyFake) DryRun(context.Context) (reconcile.Report, error) {
	return reconcile.Report{DryRun: true, Outcomes: []reconcile.Outcome{}}, nil
}

func TestWriterCapabilitiesRefuseMissingAuthorizer(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	id := strings.Repeat("b", 32)
	planPayload := PlanArgs{Spec: "schema_version = 1\nname = \"hello\"\nimage = \"ghcr.io/team/hello@" + digest + "\"\ncontainer_port = 8080\ndomains = [\"hello.example.com\"]\n"}
	var initPlan DataInitPlanArgs
	if err := json.Unmarshal([]byte(reviewedInitRequest(t, "hello")), &initPlan); err != nil {
		t.Fatal(err)
	}
	credSet, err := EncodeBackupCredentialSet("hello", "main", digest, []byte(`{"access_key_id":"AKIAFIXTURE","secret_access_key":"SECRETFIXTURE"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(credSet)
	archiveCredSet, err := EncodeArchiveCredentialSet(id, id, id, digest, []byte(`{"access_key_id":"AKIAFIXTURE","secret_access_key":"SECRETFIXTURE"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(archiveCredSet)

	writerArgs := map[string]any{
		"plan":                     planPayload,
		"config_set":               ConfigArgs{App: "hello", Edits: []apps.Edit{{Key: "environment.FOO", Value: "bar", Action: "set"}}},
		"lifecycle":                LifecycleArgs{App: "hello", Action: plan.StopApp},
		"rollback":                 RollbackArgs{App: "hello"},
		"data_prepare_plan":        planPayload,
		"data_init_plan":           initPlan,
		"backup_credentials_plan":  BackupCredentialPlanArgs{App: "hello", Database: "main"},
		"archive_credentials_plan": ArchiveCredentialPlanArgs{ArchiveID: id, Binding: id, Epoch: id},
		"apply":                    ApplyArgs{PlanID: digest, IdempotencyKey: "fixture-key"},
		"reconcile":                ReconcileArgs{DryRun: false},
		"resolve":                  ResolveArgs{OperationID: id, IdempotencyKey: "fixture-key"},
		"restore_test":             RestoreTestArgs{App: "hello", Database: "main"},
		"data_init_apply":          DataInitApplyArgs{App: "hello", PlanID: digest},
		"sqlite_prepare":           SQLitePrepareArgs{App: "hello", Database: "main", IdempotencyKey: id},
		"sqlite_prepare_abandon":   SQLiteAbandonArgs{PreparationID: id, IdempotencyKey: id},
		"sqlite_retire_resolve":    SQLiteRetireResolveArgs{OperationID: id, Disposition: "continue", IdempotencyKey: "fixture-key"},
		"secret_set":               SecretArgs{App: "hello", Reference: "token", Value: []byte("fixture")},
		"backup_credentials_set":   credSet,
		"archive_credentials_set":  archiveCredSet,
	}
	for op, entry := range operations {
		if !entry.capability.RequiresAuthorization() {
			continue
		}
		arg, ok := writerArgs[op]
		if !ok {
			t.Fatalf("missing writer request fixture for %s", op)
		}
		t.Run(op, func(t *testing.T) {
			assertMissingAuthorizerRefused(t, op, arg)
		})
	}
}

func assertMissingAuthorizerRefused(t *testing.T, op string, arg any) {
	t.Helper()
	raw, err := json.Marshal(arg)
	if err != nil {
		t.Fatal(err)
	}
	request, err := EncodeRequest(Request{Source: "fixture+test", SchemaVersion: SchemaVersion, Op: op, RequestID: "no-auth", Args: raw})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer("fixture", nil)
	response, err := server.Handle(context.Background(), bytes.NewReader(request))
	if err == nil || response.OK || result.Classify(err).Code() != result.DispatchOperationRefused {
		t.Fatalf("op=%s succeeded or wrong code without authorizer: %+v %v", op, response, err)
	}
}
