//go:build linux

package dropops

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/transport"
)

// Test-only adapter exercises the actual public transport/dispatcher and the real
// executor/store. Only SSH delivery, launch and gateway qualification are fixtures.
type dropRPCFixture struct{ e *Executor }

func (f dropRPCFixture) UploadPlan(ctx context.Context, a dispatch.DropUploadPlanArgs) (dispatch.DropPlanResult, error) {
	id, err := f.e.UploadPlan(ctx, store.DropUploadInput{FileName: a.FileName, Format: a.Format, InputBytes: a.InputBytes, InputSHA256: a.InputSHA256, TokenSHA256: a.TokenSHA256, Name: a.Name, Keep: a.Keep, SPA: a.SPA})
	return dispatch.DropPlanResult{PlanID: id, Zone: "drop.example"}, err
}
func (f dropRPCFixture) UploadApply(ctx context.Context, a dispatch.DropUploadApplyArgs) (jobs.Accepted, error) {
	return f.e.UploadApply(ctx, a.PlanID, a.IdempotencyKey)
}
func (f dropRPCFixture) Chunk(ctx context.Context, a dispatch.DropChunkArgs) (dispatch.DropChunkResult, error) {
	raw, err := dispatch.DecodeDropChunkBytes(a.Data)
	if err != nil {
		return dispatch.DropChunkResult{}, err
	}
	n, err := f.e.Chunk(ctx, a.OperationID, f.e.Jobs.Requester, a.Offset, raw, a.Digest)
	return dispatch.DropChunkResult{OperationID: a.OperationID, Offset: a.Offset, CommittedLength: n, Digest: a.Digest}, err
}
func (f dropRPCFixture) Plan(ctx context.Context, a drop.PlanRequest) (dispatch.DropPlanResult, error) {
	p, err := f.e.Plan(ctx, a)
	return dispatch.DropPlanResult{PlanID: p.ID, Zone: "drop.example"}, err
}
func (f dropRPCFixture) Apply(ctx context.Context, a dispatch.DropApplyArgs) (jobs.Accepted, error) {
	return f.e.Apply(ctx, a.PlanID, a.IdempotencyKey)
}
func (f dropRPCFixture) Resolve(ctx context.Context, a dispatch.DropResolveArgs) (jobs.Accepted, error) {
	return f.e.Resolve(ctx, a.OperationID, a.IdempotencyKey)
}
func (f dropRPCFixture) UploadStatus(ctx context.Context, a dispatch.DropUploadStatusArgs) (dispatch.DropUploadProgress, error) {
	u, err := f.e.Store.ReadDropUpload(ctx, a.OperationID)
	return dispatch.DropUploadProgress{OperationID: a.OperationID, PlanID: u.PlanID, State: u.State, CommittedLength: u.CommittedLength}, err
}

type wireFixture struct {
	server   *dispatch.Server
	observed [][]byte
}

func (w *wireFixture) RunInput(ctx context.Context, c localexec.Command) (localexec.Output, error) {
	w.observed = append(w.observed, bytes.Clone(c.Stdin))
	response, err := w.server.Handle(ctx, bytes.NewReader(c.Stdin))
	if err != nil {
		return localexec.Output{}, err
	}
	raw, err := json.Marshal(response)
	return localexec.Output{Stdout: raw}, err
}
func TestRealStoreJobsFilesystemThroughClientTransport(t *testing.T) {
	e := newExecutor(t)
	server := dispatch.NewServer("local-fixture", nil).WithJobs(e.Jobs, func(context.Context, dispatch.Class) error { return nil })
	server.Drops = dropRPCFixture{e}
	wire := &wireFixture{server: server}
	client := transport.Client{Runner: wire, KnownHostsDir: filepath.Join(t.TempDir(), "pins"), LookPath: func(string) (string, error) { return "/fixture/ssh", nil }}
	// A synthetic public key, not a real token or credential and no SSH process.
	var err error
	encoded := append([]byte{0, 0, 0, 11}, []byte("ssh-ed25519")...)
	encoded = append(encoded, 0, 0, 0, 32)
	encoded = append(encoded, make([]byte, 32)...)
	target := transport.Target{Name: "fixture", Destination: "runner@fixture.invalid", IdentityPath: "/fixture/identity", PinnedHostKey: "ssh-ed25519 " + base64.StdEncoding.EncodeToString(encoded)}
	call := func(op string, input any) any {
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Call(t.Context(), target, dispatch.Request{SchemaVersion: 1, Op: op, RequestID: "fixture", Args: raw})
		if err != nil {
			t.Fatal(op, err)
		}
		return response.Data
	}
	data := bytes.Repeat([]byte("x"), ChunkLimit+1)
	capBytes := []byte("local-synthetic-owner-capability-not-sent")
	planned := call("drop_upload_plan", dispatch.DropUploadPlanArgs{FileName: "index.html", Format: "file", InputBytes: int64(len(data)), InputSHA256: hash(data), TokenSHA256: hash(capBytes)}).(dispatch.DropPlanResult)
	accepted := call("drop_upload_apply", dispatch.DropUploadApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "transport-upload"}).(jobs.Accepted)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	defer cancel()
	go func() {
		defer close(done)
		done <- (jobs.Runner{Store: e.Store, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.DropUploadPrepare: e.Prepare}}).Run(ctx, accepted.OperationID)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("transport worker left running")
		}
	})
	awaitFixtureInput(t, e, accepted.OperationID)
	args := dispatch.DropChunkArgs{OperationID: accepted.OperationID, Data: base64.StdEncoding.EncodeToString(data[:ChunkLimit]), Digest: hash(data[:ChunkLimit])}
	call("drop_upload_chunk", args)
	call("drop_upload_chunk", args)
	args.Offset, args.Data, args.Digest = ChunkLimit, base64.StdEncoding.EncodeToString(data[ChunkLimit:]), hash(data[ChunkLimit:])
	call("drop_upload_chunk", args)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	status := call("operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).(jobs.Status)
	if status.Operation.State != ops.Succeeded || status.Outcome == nil {
		t.Fatal(status)
	}
	preparation, err := ops.DecodeDropPreparationReceipt(status.Outcome.Receipt)
	if err != nil || preparation.PlanID != planned.PlanID {
		t.Fatal(preparation, err)
	}
	e.Gateway = &publicationFixture{state: e.Store}
	p := call("drop_plan", drop.PlanRequest{Action: drop.Create, UploadID: drop.UploadID(accepted.OperationID), TokenSHA256: hash(capBytes)}).(dispatch.DropPlanResult)
	applying := call("drop_apply", dispatch.DropApplyArgs{PlanID: p.PlanID, IdempotencyKey: "transport-create"}).(jobs.Accepted)
	if err = runDropTask(t, e, applying.OperationID); err != nil {
		t.Fatal(err)
	}
	completed := call("operation", dispatch.OperationArgs{OperationID: applying.OperationID}).(jobs.Status)
	if completed.Outcome == nil || completed.Operation.State != ops.Succeeded {
		t.Fatal(completed)
	}
	for _, request := range wire.observed {
		if bytes.Contains(request, capBytes) || len(request) > dispatch.RequestLimit {
			t.Fatal("capability leakage or oversized request")
		}
	}
}
func awaitFixtureInput(t *testing.T, e *Executor, id string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := e.Store.ReadDropUploadEvidence(t.Context(), id, false); err == nil {
			return
		}
		select {
		case <-deadline:
			t.Fatal("input admission timed out")
		case <-time.After(time.Millisecond):
		}
	}
}
