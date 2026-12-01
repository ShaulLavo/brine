//go:build linux

package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/cli"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/transport"
)

type taskLauncher func(context.Context, systemd.OperationID) error

func (f taskLauncher) Launch(ctx context.Context, id systemd.OperationID) error { return f(ctx, id) }

type taskStore struct{ *store.Store }

func (taskStore) AcquireHostLock(context.Context) (ops.Lock, error) {
	return nil, errors.New("read-only task attempted host locking")
}

func taskReceipt(id string) json.RawMessage {
	receipt := restore.SQLiteReceipt{OperationID: id, Source: restore.SQLiteSource{Kind: restore.LitestreamLTX, LTX: &restore.LTXSource{Recoverability: true, BindingID: "b1", Epoch: "e1", TXID: 7}}, ToolVersion: restore.LitestreamVersion, RequestedTXID: 7, RecoveredTXID: 7, ObservedAt: time.Now().UTC(), Schema: restore.SQLiteSchemaObservation{State: restore.VerifiedSchema, Marker: "v1", CatalogSHA256: strings.Repeat("a", 64)}, LossWindow: restore.LossWindow{State: restore.LossUnknown, Reason: "No independent last-commit coverage proof; asynchronous replication may lose recent writes."}, IntegrityCheck: "passed", ForeignKeyCheck: "passed", InvariantCheck: "passed", PositionEvidence: "remote_dry_run_and_restore"}
	raw, _ := json.Marshal(receipt)
	return raw
}

func TestDetachedTaskReceiptBeyondObserverDeadline(t *testing.T) {
	dir := t.TempDir()
	// #nosec G302 -- Private fixture state directory requires owner traversal.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	state, err := store.OpenReadWrite(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = state.Close() }()
	done := make(chan error, 1)
	entered := make(chan struct{})
	runner := jobs.Runner{Store: taskStore{state}, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.RestoreTest: func(ctx context.Context, op ops.Operation) (json.RawMessage, error) {
		close(entered)
		timer := time.NewTimer(16 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
		return taskReceipt(op.ID), nil
	}}}
	service := jobs.Service{Store: taskStore{state}, Requester: "operator", Launcher: taskLauncher(func(ctx context.Context, id systemd.OperationID) error {
		worker, stop := context.WithTimeout(context.WithoutCancel(ctx), systemd.JobRuntimeLimit)
		go func() { defer stop(); done <- runner.Run(worker, id.String()) }()
		return nil
	})}
	observer, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	accepted, err := service.Submit(observer, ops.Intent{Kind: ops.RestoreTest, App: "example", SecretRef: "immutable-reference"}, "request1")
	if err != nil || accepted.Status != "accepted" {
		cancel()
		t.Fatalf("acceptance: %v", err)
	}
	<-entered
	var out, stderr bytes.Buffer
	cliDone := make(chan error, 1)
	deps := cli.Dependencies{Context: context.Background(), Stdin: strings.NewReader(""), Stdout: &out, Stderr: &stderr, Version: "fixture", OperationClient: taskClient{service: service, accepted: accepted}, LoadOperationTarget: func(string, string) (transport.Target, error) { return transport.Target{Name: "fixture"}, nil }}
	go func() {
		cliDone <- cli.Execute(deps, []string{"restore", "test", "example", "--target", "fixture", "--json"})
	}()
	<-observer.Done()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-cliDone; err != nil {
		t.Fatal("blocking CLI lost detached receipt", err)
	}
	if !strings.Contains(out.String(), `"integrity_check":"passed"`) {
		t.Fatal("blocking CLI did not print terminal receipt")
	}

	status, err := service.Operation(context.Background(), accepted.OperationID, 0)
	if err != nil || status.Operation.State != ops.Succeeded || status.Outcome == nil {
		t.Fatalf("16-second receipt lost: %+v %v", status, err)
	}
	wire, err := json.Marshal(result.Success("brine host operation", status))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := dispatch.DecodeResponse(wire, "operation")
	if err != nil || decoded.Data.(jobs.Status).Outcome == nil {
		t.Fatal("typed receipt lost at transport boundary", err)
	}
	receipt, err := ops.DecodeTaskReceipt(status.Operation, status.Outcome.Receipt)
	if err != nil || receipt.(restore.SQLiteReceipt).OperationID != accepted.OperationID {
		t.Fatal("wrong terminal receipt", err)
	}
	if err := runner.Run(context.Background(), accepted.OperationID); err == nil {
		t.Fatal("completed task ran twice")
	}
	readonly, err := store.OpenReadOnly(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readonly.Close() }()
	durable, err := readonly.ReadTaskOutcome(context.Background(), accepted.OperationID)
	if err != nil || durable == nil || string(durable.Receipt) != string(status.Outcome.Receipt) {
		t.Fatal("terminal receipt not durable", err)
	}
}

type taskClient struct {
	service  jobs.Service
	accepted jobs.Accepted
}

func (c taskClient) Call(ctx context.Context, _ transport.Target, request dispatch.Request) (result.Envelope, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if request.Op == "restore_test" {
		return result.Success("brine host restore_test", c.accepted), nil
	}
	if request.Op != "operation" {
		return result.Envelope{}, result.New(result.DispatchOperationRefused, nil)
	}
	var args dispatch.OperationArgs
	if err := json.Unmarshal(request.Args, &args); err != nil {
		return result.Envelope{}, err
	}
	status, err := c.service.Operation(ctx, args.OperationID, args.AfterCursor)
	return result.Success("brine host operation", status), err
}
