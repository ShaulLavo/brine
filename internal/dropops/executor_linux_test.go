//go:build linux

package dropops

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

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/dropartifact"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
	"golang.org/x/sys/unix"
)

type launcher struct{}

func (launcher) Launch(context.Context, systemd.OperationID) error { return nil }

// Only the gateway prerequisite is synthetic. Upload, jobs, store, leases,
// archive bytes, extraction, sealing, receipt and status are actual local code.
type fixtureGateway struct{}

func (fixtureGateway) Confirm(context.Context, string) error { return nil }
func (fixtureGateway) Drain(context.Context, ops.Operation, drop.Plan) (DrainReceipt, error) {
	return DrainReceipt{}, errors.New("no qualified drain")
}
func (fixtureGateway) Publish(context.Context, ops.Operation, drop.Plan) (store.DropGatewayHead, error) {
	return store.DropGatewayHead{}, errors.New("unqualified gateway fixture")
}
func newExecutor(t *testing.T) *Executor {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "payload")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	id, err := PinRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := OpenFilesystem(root, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testUnseal(t, fs, root); _ = fs.Close() })
	if err := os.Mkdir(filepath.Join(dir, "control"), 0700); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(filepath.Join(dir, "control"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	requester := "deploy:" + strings.Repeat("a", 64)
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	a := store.DropAdmission{Requester: requester, TargetHash: hash([]byte("target")), PolicyHash: hash([]byte("policy")), GatewayRevision: hash([]byte("gateway")), Now: now, Limits: store.DropLimits{Names: 1000, Plans: 1000, Uploads: 200, Live: 200, Grants: 100, Bytes: 1 << 30, Inodes: 100000}}
	ns, _ := drop.NewNamespace("drop.example", nil)
	config := Configuration{Admission: a, Namespace: ns, Limits: dropartifact.Limits{InputBytes: 64 << 20, ExpandedBytes: 64 << 20, FileBytes: 64 << 20, Files: 10000, Depth: 32, PathBytes: 1024}, TTL: 24 * time.Hour, ShareTTLMax: 7 * 24 * time.Hour}
	e := &Executor{Store: state, Files: fs, StateDir: filepath.Join(dir, "control"), Jobs: jobs.Service{Store: state, Launcher: launcher{}, Requester: requester}, Config: func(context.Context) (Configuration, error) { return config, nil }, Clock: func() time.Time { return now }, Gateway: fixtureGateway{}}
	e.ObserveCapacity = func(context.Context, Configuration) (store.DropCapacity, error) {
		c, err := fs.Capacity(0, 0)
		c.AvailableInodes = 1000000
		return c, err
	} // Controlled inode observation; btrfs tmp has no fixed inode census.
	seedGatewayMetadata(t, e, a)
	return e
}
func seedGatewayMetadata(t *testing.T, e *Executor, a store.DropAdmission) {
	t.Helper()
	p, err := drop.NewPlan(drop.Plan{Action: drop.GatewayEnable, Payload: drop.ActionPayload{Gateway: &drop.GatewayInput{Revision: a.GatewayRevision, ConfigDigest: hash([]byte("config"))}}, ResourceClass: drop.GlobalGateway, GatewayRevision: a.GatewayRevision, PolicyHash: a.PolicyHash, Requester: a.Requester, TargetHash: a.TargetHash, Origin: drop.CLI, CreatedAt: a.Now, ExpiresAt: a.Now.Add(drop.PlanTTL)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Store.SaveDropPlan(t.Context(), p, a.Limits); err != nil {
		t.Fatal(err)
	}
	op, _, err := e.Store.CreateOperation(t.Context(), ops.Intent{Kind: ops.DropApply, SecretRef: p.ID}, a.Requester, "gateway-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Store.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Store.AdmitDropPlan(t.Context(), op.ID, a); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"enabling", "enabled"} {
		h, err := e.Store.RecordDropGatewayHead(t.Context(), op.ID, hash([]byte("manifest")), state)
		if err != nil {
			t.Fatal(err)
		}
		if err = e.Store.AcknowledgeDropGatewayHead(t.Context(), h.Generation, h.Digest, "fixture-process"); err != nil {
			t.Fatal(err)
		}
	}
}
func startUpload(t *testing.T, e *Executor, data []byte) (string, <-chan error) {
	t.Helper()
	id, err := e.UploadPlan(t.Context(), store.DropUploadInput{Format: "file", Name: "actual", InputBytes: int64(len(data)), InputSHA256: hash(data), TokenSHA256: hash([]byte("synthetic-client-capability"))})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := e.UploadApply(t.Context(), id, "upload-key")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := e.UploadApply(t.Context(), id, "upload-key")
	if err != nil || replay != accepted {
		t.Fatal(replay, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	t.Cleanup(cancel)
	go func() {
		defer close(done)
		done <- (jobs.Runner{Store: e.Store, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.DropUploadPrepare: e.Prepare}}).Run(ctx, accepted.OperationID)
	}()
	deadline := time.After(5 * time.Second)
	for {
		_, err = e.Store.ReadDropUploadEvidence(t.Context(), accepted.OperationID, false)
		if err == nil {
			break
		}
		select {
		case err = <-done:
			t.Fatal("early worker exit", err)
		case <-deadline:
			t.Fatal("worker did not admit")
		case <-time.After(time.Millisecond):
		}
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("worker not stopped")
		}
	})
	return accepted.OperationID, done
}
func TestRealPreparationSubmitRunReceiptStatus(t *testing.T) {
	e := newExecutor(t)
	data := bytes.Repeat([]byte("x"), ChunkLimit+3)
	id, done := startUpload(t, e, data)
	if _, err := e.Chunk(t.Context(), id, e.Jobs.Requester, ChunkLimit, data[ChunkLimit:], hash(data[ChunkLimit:])); err == nil {
		t.Fatal("gap admitted")
	}
	first := data[:ChunkLimit]
	if _, err := e.Chunk(t.Context(), id, e.Jobs.Requester, 0, first, hash(first)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Chunk(t.Context(), id, e.Jobs.Requester, 0, first, hash(first)); err != nil {
		t.Fatal("lost ack replay", err)
	}
	if _, err := e.Chunk(t.Context(), id, e.Jobs.Requester, ChunkLimit, data[ChunkLimit:], hash(data[ChunkLimit:])); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	status, err := e.Jobs.Operation(t.Context(), id, 0)
	if err != nil || status.Operation.State != ops.Succeeded || status.Outcome == nil {
		t.Fatal(status, err)
	}
	receipt, err := ops.DecodeDropPreparationReceipt(status.Outcome.Receipt)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := e.Store.ReadDropUploadEvidence(t.Context(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	var seal Seal
	if err = json.Unmarshal(raw, &seal); err != nil {
		t.Fatal(err)
	}
	if receipt.SealDigest != hash(raw) || seal.Tree.InputBytes != int64(len(data)) {
		t.Fatal("unjoined seal")
	}
	if err = e.Files.verifySeal(t.Context(), id, seal); err != nil {
		t.Fatal(err)
	}
	f, err := e.Files.open("uploads/"+id+"/tree/index.html", unix.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err = e.Chunk(t.Context(), id, e.Jobs.Requester, 0, first, hash(first)); err == nil {
		t.Fatal("settled upload writable")
	}
}

type publicationFixture struct {
	state *store.Store
	fail  bool
}

func (p *publicationFixture) Confirm(context.Context, string) error { return nil }
func (p *publicationFixture) Drain(ctx context.Context, op ops.Operation, plan drop.Plan) (DrainReceipt, error) {
	a, err := p.state.ReadDropAttempt(ctx, op.ID)
	if err != nil {
		return DrainReceipt{}, err
	}
	return DrainReceipt{OperationID: op.ID, AttemptOperationID: a.AttemptOperationID, Incarnation: plan.Incarnation, Generation: 1, Digest: hash([]byte("fixture-drain")), BootID: "synthetic-process"}, nil
}
func (p *publicationFixture) Publish(ctx context.Context, op ops.Operation, plan drop.Plan) (store.DropGatewayHead, error) {
	if p.fail {
		p.fail = false
		return store.DropGatewayHead{}, context.DeadlineExceeded
	}
	h, err := p.state.RecordDropGatewayHead(ctx, op.ID, hash([]byte(op.ID)), "enabled")
	if err != nil {
		return h, err
	}
	if err = p.state.AcknowledgeDropGatewayHead(ctx, h.Generation, h.Digest, "synthetic-process"); err != nil {
		return h, err
	}
	h.BootID = "synthetic-process"
	return h, nil
}
func runDropTask(t *testing.T, e *Executor, id string) error {
	t.Helper()
	return (jobs.Runner{Store: e.Store, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.DropApply: e.Run, ops.DropResolve: e.Run}}).Run(t.Context(), id)
}
func prepareFixtureContent(t *testing.T, e *Executor) string {
	t.Helper()
	data := []byte("hello real content")
	id, done := startUpload(t, e, data)
	if _, err := e.Chunk(t.Context(), id, e.Jobs.Requester, 0, data, hash(data)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return id
}
func createFixtureDrop(t *testing.T, e *Executor, upload string) (drop.Plan, jobs.Accepted) {
	t.Helper()
	inUpload, err := e.Store.ReadDropUpload(t.Context(), upload)
	if err != nil {
		t.Fatal(err)
	}
	in, err := e.Store.LoadDropUploadInput(t.Context(), inUpload.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.Create, UploadID: drop.UploadID(upload), TokenSHA256: in.TokenSHA256})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.Apply(t.Context(), p.ID, "create")
	if err != nil {
		t.Fatal(err)
	}
	return p, a
}
func TestRealCreateLostPublicationAckResolverDoesNotReplay(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store, fail: true}
	p, a := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, a.OperationID); err == nil {
		t.Fatal("lost publication ack succeeded")
	}
	status, err := e.Jobs.Operation(t.Context(), a.OperationID, 0)
	if err != nil || status.Operation.State != ops.RecoveryRequired {
		t.Fatal(status, err)
	}
	u, err := e.Store.ReadDropUpload(t.Context(), upload)
	if err != nil || u.ConsumerOperationID != a.OperationID {
		t.Fatal(u, err)
	}
	e.Clock = func() time.Time { return p.ExpiresAt.Add(time.Minute) }
	resolver, err := e.Resolve(t.Context(), a.OperationID, "resolver")
	if err != nil {
		t.Fatal(err)
	}
	crossed, err := e.Resolve(t.Context(), a.OperationID, "concurrent-resolver")
	if err == nil {
		t.Fatal("concurrent resolver admitted", crossed)
	}
	if err = runDropTask(t, e, resolver.OperationID); err != nil {
		t.Fatal(err)
	}
	completed, err := e.Jobs.Operation(t.Context(), resolver.OperationID, 0)
	if err != nil || completed.Outcome == nil || completed.Operation.State != ops.Succeeded {
		t.Fatal(completed, err)
	}
	r, err := drop.DecodeReceipt(completed.Outcome.Receipt)
	if err != nil || r.AttemptOperationID != drop.OperationID(a.OperationID) || r.RecoveryOf != drop.OperationID(a.OperationID) {
		t.Fatal(r, err)
	}
	d, err := e.Store.ReadDropIncarnation(t.Context(), p.Incarnation)
	if err != nil || d.StateVersion != 2 {
		t.Fatal(d, err)
	}
	replay, err := e.Resolve(t.Context(), a.OperationID, "resolver")
	if err != nil || replay != resolver {
		t.Fatal(replay, err)
	}
	file, err := e.Files.open("content/"+string(p.Incarnation)+"/index.html", unix.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
}
func TestRealPreparationInterruptionRequiresExactResolver(t *testing.T) {
	e := newExecutor(t)
	e.IdleTimeout = time.Second
	data := bytes.Repeat([]byte("a"), ChunkLimit+1)
	upload, done := startUpload(t, e, data)
	if _, err := e.Chunk(t.Context(), upload, e.Jobs.Requester, 0, data[:ChunkLimit], hash(data[:ChunkLimit])); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("idle worker succeeded")
	}
	if _, err := e.Chunk(t.Context(), upload, e.Jobs.Requester, ChunkLimit, data[ChunkLimit:], hash(data[ChunkLimit:])); err == nil {
		t.Fatal("dead worker accepted continuation")
	}
	e.IdleTimeout = time.Second
	resolver, err := e.Resolve(t.Context(), upload, "resume-upload")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settled := make(chan error, 1)
	go func() {
		settled <- (jobs.Runner{Store: e.Store, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.DropResolve: e.Prepare}}).Run(ctx, resolver.OperationID)
	}()
	// Poll liveness before the bounded continuation, never retry the append itself.
	deadline := time.After(time.Second)
	for workerAlive(t.Context(), e.StateDir, upload) != nil {
		select {
		case <-deadline:
			t.Fatal("resolver not running")
		case <-time.After(time.Millisecond):
		}
	}
	if _, err = e.Chunk(t.Context(), resolver.OperationID, e.Jobs.Requester, ChunkLimit, data[ChunkLimit:], hash(data[ChunkLimit:])); err != nil {
		t.Fatal(err)
	}
	if err = <-settled; err != nil {
		t.Fatal(err)
	}
	status, err := e.Jobs.Operation(t.Context(), resolver.OperationID, 0)
	if err != nil || status.Outcome == nil || status.Operation.State != ops.Succeeded {
		t.Fatal(status, err)
	}
	r, err := ops.DecodeDropPreparationReceipt(status.Outcome.Receipt)
	if err != nil || r.UploadID != upload || r.RecoveryOf != upload {
		t.Fatal(r, err)
	}
}
func TestRealStorePreparationMetadataDoesNotGrantCreate(t *testing.T) {
	e := newExecutor(t)
	e.Gateway = nil
	if _, err := e.UploadPlan(t.Context(), store.DropUploadInput{Format: "file", InputBytes: 1, InputSHA256: hash([]byte("x")), TokenSHA256: hash([]byte("secret"))}); err == nil {
		t.Fatal("metadata manufactured gateway readiness")
	}
}

func TestAppendTailReconciliation(t *testing.T) {
	for _, tail := range []string{"", "par", "payload", "garbage"} {
		t.Run(tail, func(t *testing.T) { testAppendTail(t, tail) })
	}
}
func testAppendTail(t *testing.T, tail string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "input"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Write([]byte(tail)); err != nil {
		t.Fatal(err)
	}
	c := store.DropChunk{Offset: 0, Length: 7, Digest: hash([]byte("payload"))}
	if err = reconcileAppend(t.Context(), f, 0, c, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if err = verifyRange(t.Context(), f, c); err != nil {
		t.Fatal(err)
	}
	c.Committed = true
	if err = reconcileAppend(t.Context(), f, 7, c, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("pending-tail"), 7); err != nil {
		t.Fatal(err)
	}
	if err = reconcileAppend(t.Context(), f, 7, c, []byte("payload")); err != nil {
		t.Fatal("committed replay depended on unrelated pending tail", err)
	}
	if _, err = f.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if err = reconcileAppend(t.Context(), f, 7, c, []byte("payload")); err == nil {
		t.Fatal("committed bytes overwritten")
	}
}
func TestPinnedRootRejectsAliasReplacementAndWrongMount(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	id, err := PinRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	wrong := id
	wrong.Mount++
	if fs, err := OpenFilesystem(root, wrong); err == nil {
		_ = fs.Close()
		t.Fatal("wrong mount admitted")
	}
	alias := root + "-alias"
	if err = os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	if fs, err := OpenFilesystem(alias, id); err == nil {
		_ = fs.Close()
		t.Fatal("alias admitted")
	}
	if err = os.Rename(root, root+"-old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if fs, err := OpenFilesystem(root, id); err == nil {
		_ = fs.Close()
		t.Fatal("replacement root admitted")
	}
}

func TestRealDisposalRevokesBeforeDrainAndRemovesOwnedFiles(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	gateway := &publicationFixture{state: e.Store}
	e.Gateway = gateway
	created, accepted := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, accepted.OperationID); err != nil {
		t.Fatal(err)
	}
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.Delete, Name: created.Name, Incarnation: created.Incarnation})
	if err != nil {
		t.Fatal(err)
	}
	deleting, err := e.Apply(t.Context(), p.ID, "delete")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, deleting.OperationID); err != nil {
		t.Fatal(err)
	}
	d, err := e.Store.ReadDropIncarnation(t.Context(), p.Incarnation)
	if err != nil || d.Lifetime.State != drop.Disposed {
		t.Fatal(d, err)
	}
	status, err := e.Jobs.Operation(t.Context(), deleting.OperationID, 0)
	if err != nil || status.Outcome == nil || status.Operation.State != ops.Succeeded {
		t.Fatal(status, err)
	}
	for _, path := range []string{"content/" + string(p.Incarnation), "trash/" + string(p.Incarnation), "uploads/" + upload} {
		f, err := e.Files.open(path, unix.O_RDONLY, 0)
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal("payload left", path, err)
		}
	}
}
func TestRealDisposalSymlinkReplacementRefusesWithoutTouchingTarget(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store}
	created, accepted := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, accepted.OperationID); err != nil {
		t.Fatal(err)
	}
	foreign := t.TempDir()
	if err := os.WriteFile(filepath.Join(foreign, "owner-data"), []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	source := "content/" + string(created.Incarnation)
	if err := e.Files.root.Rename(source, source+"-retained"); err != nil {
		t.Fatal(err)
	}
	if err := e.Files.root.Symlink(foreign, source); err != nil {
		t.Fatal(err)
	}
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.Delete, Name: created.Name, Incarnation: created.Incarnation})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.Apply(t.Context(), p.ID, "delete")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, a.OperationID); err == nil {
		t.Fatal("symlink was disposed")
	}
	foreignRoot, err := os.OpenRoot(foreign)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreignRoot.Close() }()
	raw, err := foreignRoot.ReadFile("owner-data")
	if err != nil || string(raw) != "untouched" {
		t.Fatal(string(raw), err)
	}
	d, err := e.Store.ReadDropIncarnation(t.Context(), p.Incarnation)
	if err != nil || d.Lifetime.State != drop.Disposing {
		t.Fatal("denial lost", d, err)
	}
}

func testUnseal(t *testing.T, fs *Filesystem, path string) {
	t.Helper()
	_ = filepath.WalkDir(path, func(name string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(path, name)
		if err != nil {
			return err
		}
		return testUnsealDirectory(fs, rel)
	})
}
func testUnsealDirectory(fs *Filesystem, path string) error {
	file, err := fs.open(path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	return errors.Join(file.Chmod(0700), file.Close())
}

func TestPreparationDoesNotHoldGlobalGuardThroughExtraction(t *testing.T) {
	e := newExecutor(t)
	data := bytes.Repeat([]byte("x"), ChunkLimit)
	upload, done := startUpload(t, e, data)
	guard, err := e.Store.AcquireHostLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = guard.Release() })
	if _, err = e.Chunk(t.Context(), upload, e.Jobs.Requester, 0, data, hash(data)); err != nil {
		t.Fatal(err)
	}
	// The seal must be durable before the worker can reacquire the held global
	// guard for name/preparation commit. Extraction itself must not need it.
	deadline := time.After(5 * time.Second)
	for {
		_, err = e.Store.ReadDropUploadEvidence(t.Context(), upload, true)
		if err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("extraction waited under global guard", err)
		case <-time.After(time.Millisecond):
		}
	}
	if err = guard.Release(); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}
func TestPreparedReapReleasesReservationAndBurnsName(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	u, err := e.Store.ReadDropUpload(t.Context(), upload)
	if err != nil || u.Preparation == nil {
		t.Fatal(err)
	}
	e.Clock = func() time.Time { return u.ExpiresAt.Add(time.Minute) }
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.ReapUpload, UploadID: drop.UploadID(upload)})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.Apply(t.Context(), p.ID, "reap")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, a.OperationID); err != nil {
		t.Fatal(err)
	}
	status, err := e.Jobs.Operation(t.Context(), a.OperationID, 0)
	if err != nil || status.Operation.State != ops.Succeeded {
		t.Fatal(status, err)
	}
	d, err := e.Store.ReadDropIncarnation(t.Context(), u.Preparation.Incarnation)
	if err != nil || d.Lifetime.State != drop.Abandoned {
		t.Fatal(d, err)
	}
	capacity, err := e.Files.Capacity(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	bytes, inodes, err := e.Store.DropReservedUsage(t.Context(), capacity.Filesystem)
	if err != nil || bytes != 0 || inodes != 0 {
		t.Fatal(bytes, inodes, err)
	}
	if err = e.Files.checkAbsent("uploads/"+upload, "trash/"+upload); err != nil {
		t.Fatal(err)
	}
}

func TestRealLifetimeReceiptSurvivesVisitAndResolverSuccessor(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	pub := &publicationFixture{state: e.Store}
	e.Gateway = pub
	created, a := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, a.OperationID); err != nil {
		t.Fatal(err)
	}
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.Expire, Name: created.Name, Incarnation: created.Incarnation})
	if err != nil {
		t.Fatal(err)
	}
	applying, err := e.Apply(t.Context(), p.ID, "expire")
	if err != nil {
		t.Fatal(err)
	}
	pub.fail = true
	if err = runDropTask(t, e, applying.OperationID); err == nil {
		t.Fatal("lost ack succeeded")
	}
	recorded, err := e.Store.ReadDropMutationResult(t.Context(), applying.OperationID)
	if err != nil || recorded.ExpiresAt == nil {
		t.Fatal(recorded, err)
	}
	visit := drop.Visit{Method: "GET", Path: "/", FetchMode: "navigate", FetchDest: "document", FetchSite: "none", Status: 200, Content: true, Authorized: true}
	now := e.now().Add(time.Hour)
	if err = e.Store.RenewDropVisit(t.Context(), created.Incarnation, 3, visit, now); err != nil {
		t.Fatal(err)
	}
	e.Clock = func() time.Time { return now }
	resolver, err := e.Resolve(t.Context(), applying.OperationID, "failed-resolver")
	if err != nil {
		t.Fatal(err)
	}
	pub.fail = true
	if err = runDropTask(t, e, resolver.OperationID); err == nil {
		t.Fatal("failed resolver succeeded")
	}
	successor, err := e.Resolve(t.Context(), resolver.OperationID, "successor")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, successor.OperationID); err != nil {
		t.Fatal(err)
	}
	status, err := e.Jobs.Operation(t.Context(), successor.OperationID, 0)
	if err != nil || status.Outcome == nil {
		t.Fatal(err)
	}
	r, err := drop.DecodeReceipt(status.Outcome.Receipt)
	if err != nil || r.ExpiresAt == nil || !r.ExpiresAt.Equal(*recorded.ExpiresAt) || r.RecoveryOf != drop.OperationID(resolver.OperationID) || r.AttemptOperationID != drop.OperationID(applying.OperationID) {
		t.Fatal(r, recorded, err)
	}
}

func TestTwoCreateConsumersHaveOneClaim(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store}
	p, one := createFixtureDrop(t, e, upload)
	two, err := e.Apply(t.Context(), p.ID, "other-consumer")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, one.OperationID); err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, two.OperationID); err == nil {
		t.Fatal("two consumers succeeded")
	}
	u, err := e.Store.ReadDropUpload(t.Context(), upload)
	if err != nil || u.ConsumerOperationID != one.OperationID {
		t.Fatal(u, err)
	}
	e.Clock = func() time.Time { return u.PinUntil.Add(time.Minute) }
	reap, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.ReapUpload, UploadID: drop.UploadID(upload)})
	if err != nil {
		t.Fatal(err)
	}
	reaping, err := e.Apply(t.Context(), reap.ID, "reap-claimed")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, reaping.OperationID); err == nil {
		t.Fatal("claimed upload reaped")
	}
}

func TestUploadAdmittedBeforeExpiryFinishesWithoutFreshTTL(t *testing.T) {
	e := newExecutor(t)
	data := []byte("delayed but admitted")
	upload, done := startUpload(t, e, data)
	old := e.now()
	e.Clock = func() time.Time { return old.Add(drop.PlanTTL + time.Minute) }
	if _, err := e.Chunk(t.Context(), upload, e.Jobs.Requester, 0, data, hash(data)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	u, err := e.Store.ReadDropUpload(t.Context(), upload)
	if err != nil || u.Preparation == nil || !u.PinUntil.After(e.now()) {
		t.Fatal(u, err)
	}
}

func TestRealResourceActionsSubmitRunReceiptStatus(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store}
	created, a := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, a.OperationID); err != nil {
		t.Fatal(err)
	}
	var grant drop.GrantID
	for _, action := range []drop.Action{drop.Keep, drop.Expire, drop.Share, drop.RevokeShare} {
		r := drop.PlanRequest{Action: action, Name: created.Name, Incarnation: created.Incarnation}
		if action == drop.Share {
			r.TokenSHA256 = hash([]byte("another-local-capability"))
			r.GrantTTL = time.Hour
		}
		if action == drop.RevokeShare {
			r.GrantID = grant
		}
		p, err := e.Plan(t.Context(), r)
		if err != nil {
			t.Fatal(action, err)
		}
		accepted, err := e.Apply(t.Context(), p.ID, string(action))
		if err != nil {
			t.Fatal(action, err)
		}
		if err = runDropTask(t, e, accepted.OperationID); err != nil {
			t.Fatal(action, err)
		}
		status, err := e.Jobs.Operation(t.Context(), accepted.OperationID, 0)
		if err != nil || status.Outcome == nil || status.Operation.State != ops.Succeeded {
			t.Fatal(action, status, err)
		}
		receipt, err := drop.DecodeReceipt(status.Outcome.Receipt)
		if err != nil || receipt.Action != action || receipt.PlanID != p.ID {
			t.Fatal(receipt, err)
		}
		if action == drop.Share {
			grant = receipt.GrantID
		}
		if action == drop.Share && grant == "" {
			t.Fatal("share result cannot be revoked")
		}
	}
	d, err := e.Store.ReadDropIncarnation(t.Context(), created.Incarnation)
	if err != nil {
		t.Fatal(err)
	}
	deadline, ok := d.Lifetime.Deadline()
	if !ok {
		t.Fatal("expected unpinned deadline")
	}
	e.Clock = func() time.Time { return deadline }
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.TTLDispose, Name: created.Name, Incarnation: created.Incarnation})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := e.Apply(t.Context(), p.ID, "ttl-dispose")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, accepted.OperationID); err != nil {
		t.Fatal(err)
	}
	status, err := e.Jobs.Operation(t.Context(), accepted.OperationID, 0)
	if err != nil || status.Operation.State != ops.Succeeded {
		t.Fatal(status, err)
	}
}

func TestRealDisposalDeniesEvenWhenGatewayQualificationIsUnavailable(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store}
	created, a := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, a.OperationID); err != nil {
		t.Fatal(err)
	}
	e.Gateway = nil
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.Delete, Name: created.Name, Incarnation: created.Incarnation})
	if err != nil {
		t.Fatal(err)
	}
	deleting, err := e.Apply(t.Context(), p.ID, "delete-offline")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, deleting.OperationID); err == nil {
		t.Fatal("missing drain proof succeeded")
	}
	d, err := e.Store.ReadDropIncarnation(t.Context(), created.Incarnation)
	if err != nil || d.Lifetime.State != drop.Disposing {
		t.Fatal("gateway failure prevented authoritative denial", d, err)
	}
	file, err := e.Files.open("content/"+string(created.Incarnation)+"/index.html", unix.O_RDONLY, 0)
	if err != nil {
		t.Fatal("content removed without drain proof", err)
	}
	_ = file.Close()
	status, err := e.Jobs.Operation(t.Context(), deleting.OperationID, 0)
	if err != nil || status.Operation.State != ops.RecoveryRequired {
		t.Fatal(status, err)
	}
}

// This staged crash window uses real submitted intent, store admission, journal,
// filesystem rename and resolver execution. It does not claim a live gateway.
func TestContentRenameAdoptionUsesExactSealAndSoleConsumer(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store}
	p, accepted := createFixtureDrop(t, e, upload)
	if err := e.Store.TransitionOperation(t.Context(), accepted.OperationID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	c, err := e.configuration(t.Context(), e.Jobs.Requester)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := e.Store.AdmitDropPlan(t.Context(), accepted.OperationID, c.Admission)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := e.Store.GetOperation(t.Context(), accepted.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.step(t.Context(), operation, p, attempt, "content", "intent"); err != nil {
		t.Fatal(err)
	}
	raw, err := e.Store.ReadDropUploadEvidence(t.Context(), upload, true)
	if err != nil {
		t.Fatal(err)
	}
	var seal Seal
	if err = json.Unmarshal(raw, &seal); err != nil {
		t.Fatal(err)
	}
	if err = e.Files.materialize(t.Context(), upload, string(p.Incarnation), seal); err != nil {
		t.Fatal(err)
	}
	if err = e.Store.CompleteTask(t.Context(), operation.ID, ops.RecoveryRequired, ops.TaskOutcome{Error: result.RecoveryRequired}); err != nil {
		t.Fatal(err)
	}
	resumed, err := e.Resolve(t.Context(), operation.ID, "rename-reply-lost")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, resumed.OperationID); err != nil {
		t.Fatal(err)
	}
	d, err := e.Store.ReadDropIncarnation(t.Context(), p.Incarnation)
	if err != nil || d.StateVersion != 2 || d.Lifetime.State != drop.Live {
		t.Fatal(d, err)
	}
	if err = e.Files.verifyContent(t.Context(), upload, "content/"+string(p.Incarnation), seal); err != nil {
		t.Fatal(err)
	}
}
