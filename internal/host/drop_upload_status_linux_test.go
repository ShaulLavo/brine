//go:build linux

package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
)

func TestDropUploadStatusAfterEarlyFailure(t *testing.T) {
	for _, state := range []string{string(ops.Failed), string(ops.RecoveryRequired), "launch-failed"} {
		t.Run(state, func(t *testing.T) { checkDropUploadStatusEarlyFailure(t, state) })
	}
}

func checkDropUploadStatusEarlyFailure(t *testing.T, terminal string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "control")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = state.Close() }()
	h := "sha256:" + strings.Repeat("a", 64)
	requester := "deploy:" + strings.Repeat("b", 64)
	now := time.Now().UTC()
	limits := store.DropLimits{Names: 100, Plans: 100, Uploads: 10, Live: 10, Grants: 10, Bytes: 1 << 30, Inodes: 100000}
	input := store.DropUploadInput{Format: "file", Zone: "drop.example", Requester: requester, TargetHash: h, PolicyHash: h, GatewayRevision: h, InputBytes: 1, InputSHA256: h, TokenSHA256: h, CreatedAt: now, ExpiresAt: now.Add(15 * time.Minute)}
	plan, err := state.SaveDropUploadInput(t.Context(), input, limits)
	if err != nil {
		t.Fatal(err)
	}
	op := failedDropUploadOperation(t, state, plan, requester, terminal)
	controller := dropOperations{service: Service{Store: state}, jobs: jobs.Service{Store: state, Requester: requester}}
	factory := newServerFactory("review", "deploy", func(context.Context, string) (*Runtime, error) {
		return &Runtime{Drops: controller, Authorize: (Service{Store: state, Requester: requester}).Authorize, close: func() error { return nil }}, nil
	}, nil)
	defer func() { _ = factory.Close() }()
	server, err := factory.Build(t.Context(), "drop_upload_status")
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(dispatch.DropUploadStatusArgs{OperationID: op.ID})
	if err != nil {
		t.Fatal(err)
	}
	request, err := dispatch.EncodeRequest(dispatch.Request{SchemaVersion: 1, Op: "drop_upload_status", RequestID: "review", Args: args})
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Handle(t.Context(), bytes.NewReader(request))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := dispatch.DecodeResponse(raw, "drop_upload_status")
	if err != nil {
		t.Fatal(err)
	}
	progress := decoded.Data.(dispatch.DropUploadProgress)
	if progress.State != "recovery_required" {
		t.Fatalf("terminal %s operation is reported as %q before upload admission", terminal, progress.State)
	}
}

type dropStatusFailedLauncher struct{}

func (dropStatusFailedLauncher) Launch(context.Context, systemd.OperationID) error {
	return errors.New("fixture launch failed")
}

func failedDropUploadOperation(t *testing.T, state *store.Store, plan, requester, terminal string) ops.Operation {
	t.Helper()
	intent := ops.Intent{Kind: ops.DropUploadPrepare, SecretRef: plan}
	if terminal == "launch-failed" {
		service := jobs.Service{Store: state, Requester: requester, Launcher: dropStatusFailedLauncher{}}
		if _, err := service.Submit(t.Context(), intent, "early-failure"); err == nil {
			t.Fatal("expected launch failure")
		}
	}
	op, _, err := state.CreateOperation(t.Context(), intent, requester, "early-failure")
	if err != nil {
		t.Fatal(err)
	}
	if terminal == "launch-failed" {
		if op.State != ops.Failed {
			t.Fatal("launch failure did not settle", op.State)
		}
		return op
	}
	if err = state.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err = state.CompleteTask(t.Context(), op.ID, ops.State(terminal), ops.TaskOutcome{Error: result.DependencyMissing}); err != nil {
		t.Fatal(err)
	}
	return op
}
