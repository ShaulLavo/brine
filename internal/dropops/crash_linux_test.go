//go:build linux

package dropops

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/reconcile"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
)

type crashInput struct {
	Root, State, Operation string
	Identity               Identity
	Configuration          Configuration
}
type crashPublication struct{}

func (crashPublication) Confirm(context.Context, string) error { return nil }
func (crashPublication) Drain(context.Context, ops.Operation, drop.Plan) (DrainReceipt, error) {
	return DrainReceipt{}, refuse()
}
func (crashPublication) Publish(context.Context, ops.Operation, drop.Plan) (store.DropGatewayHead, error) {
	os.Exit(77)
	return store.DropGatewayHead{}, refuse()
}
func TestRealDeadApplyUsesExistingReconciler(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	p, a := createFixtureDrop(t, e, upload)
	configuration, err := e.Config(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(crashInput{Root: e.Files.root.Name(), State: e.StateDir, Operation: a.OperationID, Identity: e.Files.expected, Configuration: configuration})
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestDropCrashProcess$")
	child.Env = append(os.Environ(), "BRINE_DROP_CRASH="+base64.StdEncoding.EncodeToString(raw))
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 77 {
		t.Fatal(string(output), err)
	}
	current, err := e.Store.GetOperation(t.Context(), a.OperationID)
	if err != nil || current.State != ops.Preflight {
		t.Fatal(current, err)
	}
	if _, err = e.Resolve(t.Context(), a.OperationID, "premature"); err == nil {
		t.Fatal("dead apply resumed without reconciliation")
	}
	manager := &systemd.Fake{ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
		return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
	}, JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil }}
	if _, err = (reconcile.Reconciler{Store: e.Store, Systemd: manager}).Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.Gateway = &publicationFixture{state: e.Store}
	resumed, err := e.Resolve(t.Context(), a.OperationID, "after-death")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, resumed.OperationID); err != nil {
		t.Fatal(err)
	}
	status, err := e.Jobs.Operation(t.Context(), resumed.OperationID, 0)
	if err != nil || status.Operation.State != ops.Succeeded || status.Outcome == nil {
		t.Fatal(status, err)
	}
	d, err := e.Store.ReadDropIncarnation(t.Context(), p.Incarnation)
	if err != nil || d.StateVersion != 2 {
		t.Fatal("dead effect replayed", d, err)
	}
}
func TestDropCrashProcess(t *testing.T) {
	encoded := os.Getenv("BRINE_DROP_CRASH")
	if encoded == "" {
		return
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var input crashInput
	if err = json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(input.State)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = state.Close() }()
	files, err := OpenFilesystem(input.Root, input.Identity)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = files.Close() }()
	input.Configuration.Namespace, err = drop.NewNamespace("drop.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &Executor{Store: state, Files: files, StateDir: input.State, Gateway: crashPublication{}, Config: func(context.Context) (Configuration, error) { return input.Configuration, nil }, Clock: func() time.Time { return input.Configuration.Admission.Now }}
	err = (jobs.Runner{Store: state, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.DropApply: e.Run}}).Run(t.Context(), input.Operation)
	t.Fatal("expected abrupt publication boundary", err)
}
