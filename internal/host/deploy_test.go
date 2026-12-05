package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/podman"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

type fakePolicy struct {
	p   policy.Policy
	err error
}

func (p *fakePolicy) Load(context.Context) (policy.Policy, error) { return p.p, p.err }

type fakeImages struct{ image plan.Image }

func (i *fakeImages) Resolve(context.Context, spec.ImageReference, target.Platform) (plan.Image, error) {
	return i.image, nil
}

type fakeLaunch struct{ ids []string }

func (l *fakeLaunch) Launch(_ context.Context, id systemd.OperationID) error {
	l.ids = append(l.ids, id.String())
	return nil
}

type fakeHealth struct{ calls int }

func (h *fakeHealth) Check(context.Context, policy.Desired, target.Port, bool) error {
	h.calls++
	return nil
}

type fakeUnits struct {
	installs int
	hash     string
}

func (u *fakeUnits) VerifyCurrent(_ context.Context, _ string, hashes ...string) error {
	for _, hash := range hashes {
		if hash == u.hash {
			return nil
		}
	}
	return errors.New("foreign live unit")
}
func (*fakeUnits) Stage(context.Context, quadlet.Unit) error { return nil }
func (u *fakeUnits) Install(_ context.Context, unit quadlet.Unit, _ string) error {
	u.installs++
	u.hash = unit.Hash()
	return nil
}
func (u *fakeUnits) Rollback(_ context.Context, _, _, previous string) error {
	u.hash = previous
	return nil
}

type fakeRoutes struct{ pol policy.Policy }

func (r fakeRoutes) Publish(_ context.Context, before caddy.State, p plan.Plan, d policy.Desired) (caddy.Result, error) {
	site, err := caddy.NewSite(App(d), r.pol, spec.Port(p.HostPort))
	if err != nil {
		return caddy.Result{}, err
	}
	raw, err := caddy.Render(site)
	if err != nil {
		return caddy.Result{}, err
	}
	next := caddy.State{Generation: before.Generation + 1, Files: map[string]string{p.App + ".caddy": fmt.Sprintf("sha256:%x", sha256.Sum256(raw))}, Sites: map[string]caddy.Site{p.App + ".caddy": site}}
	return caddy.Result{Outcome: caddy.Applied, Previous: before.Generation, Current: next.Generation, Next: next}, nil
}
func (fakeRoutes) Restore(context.Context, caddy.State, caddy.State) error { return nil }

type fakeInventory struct {
	snapshot         target.Snapshot
	store            *store.Store
	generationOffset uint64
	secrets          []target.Secret
}

func (i *fakeInventory) Collect(ctx context.Context) (target.Snapshot, error) {
	snap := i.snapshot
	gen, err := i.store.Generation(ctx)
	if err != nil {
		return snap, err
	}
	snap.Generation = target.Known(gen + i.generationOffset)
	release, err := i.store.CurrentRelease(ctx, "hello")
	if err == store.ErrNotFound {
		return snap, nil
	}
	if err != nil {
		return snap, err
	}
	_, d, err := i.store.LoadPlan(ctx, release.PlanID)
	if err != nil {
		return snap, err
	}
	snap.Apps = target.Known([]target.App{{UDPPublication: target.Observation[target.UDPPublication]{Status: target.Absent}, Name: "hello", Image: target.Known(target.Image{Digest: release.Image.Digest, Platform: release.Image.Platform}), AllocatedHostPort: target.Known(release.HostPort), QuadletUnits: target.Known(release.Units), Secrets: target.Known(append([]target.Secret{}, i.secrets...))}})
	snap.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: release.CaddyGeneration, Files: []target.CaddyFile{release.CaddyFile}})
	domains := []string{}
	for _, d := range d.Domains {
		domains = append(domains, string(d))
	}
	snap.LiveCaddyFiles = target.Known([]target.LiveCaddyFile{{Name: "hello.caddy", App: "hello", Domains: target.Known(domains)}})
	snap.UsedPorts = target.Known([]target.Port{release.HostPort})
	snap.PortOwners = target.Known([]target.PortOwner{{Port: release.HostPort, App: "hello", Process: "rootlessport", Unit: "hello.service"}})
	return snap, nil
}

type deployRig struct {
	stateRoot string
	store     *store.Store
	service   Service
	inventory *fakeInventory
	policy    *fakePolicy
	images    *fakeImages
	launcher  *fakeLaunch
	runner    jobs.Runner
	server    *dispatch.Server
	pulls     int
	units     *fakeUnits
	health    *fakeHealth
	spec      string
}

func newDeployRig(t *testing.T) *deployRig { return newDeployRigAt(t, t.TempDir()) }

func newDeployRigAt(t *testing.T, dir string) *deployRig {
	t.Helper()
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	state, err := openInitializedStore(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	snap, err := target.Decode(read("../target/testdata/ready-arm64.json"))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Parse(bytes.ReplaceAll(read("../policy/testdata/operator.toml"), []byte("Registry.Example.com:5000"), []byte("ghcr.io")))
	if err != nil {
		t.Fatal(err)
	}
	text := string(bytes.ReplaceAll(read("../spec/testdata/valid-minimal.toml"), []byte("example/hello"), []byte("team/hello")))
	r := &deployRig{stateRoot: dir, store: state, inventory: &fakeInventory{snapshot: snap, store: state}, policy: &fakePolicy{p: pol}, images: &fakeImages{image: plan.Image{Digest: "sha256:" + strings.Repeat("a", 64), Platform: target.Platform{OS: "linux", Arch: "arm64"}, ManifestDigest: target.Known("sha256:" + strings.Repeat("c", 64))}}, launcher: &fakeLaunch{}, units: &fakeUnits{}, health: &fakeHealth{}, spec: text}
	r.service = Service{Store: state, Inventory: r.inventory, Policy: r.policy, Images: r.images, Requester: "fixture-deploy-key"}
	runtime := &podman.Fake{PullFunc: func(context.Context, podman.Image) error { r.pulls++; return nil }, InspectFunc: func(context.Context, podman.Image) (podman.ImageInfo, error) {
		return podman.ImageInfo{IndexDigest: r.images.image.Digest, ManifestDigest: *r.images.image.ManifestDigest.Value, Platform: podman.Platform{OS: "linux", Architecture: "arm64"}}, nil
	}}
	runtime.SecretExistsFunc = func(_ context.Context, name podman.Name) (bool, error) {
		return slices.ContainsFunc(r.inventory.secrets, func(s target.Secret) bool { return s.Name == name.String() }), nil
	}
	active := false
	runtime.ContainerStateFunc = func(context.Context, podman.Name) (podman.ContainerState, error) {
		if active {
			return podman.ContainerState{Running: true, Status: "running"}, nil
		}
		return podman.ContainerState{Status: "exited"}, nil
	}
	manager := &systemd.Fake{DaemonReloadFunc: func(context.Context) error { return nil }, StartFunc: func(context.Context, systemd.Unit) error { active = true; return nil }, StopFunc: func(context.Context, systemd.Unit) error { active = false; return nil }, IsActiveFunc: func(context.Context, systemd.Unit) (bool, error) { return active, nil }}
	manager.ShowFunc = func(_ context.Context, unit systemd.Unit) (systemd.Properties, error) {
		if unit.String() != "hello.service" {
			return systemd.Properties{}, &localexec.Error{Kind: localexec.NotFound}
		}
		if active {
			return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
		}
		return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
	}
	manager.JobPendingFunc = func(context.Context, systemd.Unit) (bool, error) { return false, nil }
	engine := apply.Executor{Journal: state, Releases: releases{state}, Plans: state, Podman: runtime, Systemd: manager, Units: r.units, Routes: fakeRoutes{pol}, Health: r.health}
	reconciler := newReconciler(r.service, engine, manager)
	r.runner = jobs.Runner{Recovery: recoveryJob(reconciler), Reconciler: runnerReconciler{reconciler}, Store: state, Executor: Executor{Service: r.service, Engine: engine}}
	r.server = dispatch.NewServer("fixture", r.inventory).WithJobs(jobs.Service{Store: state, Launcher: r.launcher, Requester: r.service.Requester}, r.service.Authorize)
	r.server.Reconciler = reconciler
	r.server.Planner = r.service
	r.server.Apps = apps.Service{Store: state, Inventory: r.inventory}
	return r
}
func (r *deployRig) call(t *testing.T, op string, args any) result.Envelope {
	t.Helper()
	decoded, err := r.tryCall(t, op, args)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

// tryCall returns a dispatcher refusal as an error instead of failing the test.
func (r *deployRig) tryCall(t *testing.T, op string, args any) (result.Envelope, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	request, err := dispatch.EncodeRequest(dispatch.Request{Source: "fixture+test", SchemaVersion: 1, Op: op, RequestID: "fixture", Args: raw})
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := r.server.Handle(context.Background(), bytes.NewReader(request))
	if err != nil {
		return envelope, err
	}
	wire, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return dispatch.DecodeResponse(wire, op)
}
func TestConnectedDeployAndIdempotency(t *testing.T) {
	r := newDeployRig(t)
	ctx := context.Background()
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	if planned.Kind != plan.Create {
		t.Fatalf("plan = %+v", planned)
	}
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-key"}).Data.(jobs.Accepted)
	again := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-key"}).Data.(jobs.Accepted)
	if again != accepted || len(r.launcher.ids) != 1 {
		t.Fatal("duplicate launch")
	}
	if err := r.runner.Run(ctx, accepted.OperationID); err != nil {
		t.Fatal(err)
	}
	status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
	if status.Operation.State != ops.Succeeded || len(status.Events) < 10 || r.pulls != 1 || r.units.installs != 1 || r.health.calls != 2 {
		t.Fatalf("incomplete execution %+v pulls=%d installs=%d health=%d", status, r.pulls, r.units.installs, r.health.calls)
	}
	report := r.call(t, "status", dispatch.AppStatusArgs{App: "hello"}).Data.(apps.Report)
	if len(report.Apps) != 1 || report.Apps[0].Current.PlanID != planned.PlanID || report.Apps[0].Drift.State != "in_sync" {
		t.Fatalf("status %+v", report)
	}
	noOp := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	if noOp.Kind != plan.NoOp {
		t.Fatalf("idempotent plan %+v", noOp)
	}
	acceptedNoOp := r.call(t, "apply", dispatch.ApplyArgs{PlanID: noOp.PlanID, IdempotencyKey: "fixture-noop"}).Data.(jobs.Accepted)
	if err := r.runner.Run(ctx, acceptedNoOp.OperationID); err != nil {
		t.Fatal(err)
	}
	if r.pulls != 1 || r.units.installs != 1 {
		t.Fatal("no-op mutated runtime")
	}
	gen, err := r.store.Generation(ctx)
	if err != nil || gen != 1 {
		t.Fatalf("generation %d %v", gen, err)
	}
}
func TestStalePlanRefusedUnderHostLock(t *testing.T) {
	changes := map[string]func(*deployRig){
		"identity":   func(r *deployRig) { r.inventory.snapshot.Identity.ID = "changed-fixture" },
		"generation": func(r *deployRig) { r.inventory.generationOffset = 1 },
		"versions":   func(r *deployRig) { r.inventory.snapshot.Versions.Systemd = target.Known("257.1") },
		"ports":      func(r *deployRig) { r.inventory.snapshot.UsedPorts = target.Known([]target.Port{20000}) },
		"policy_content": func(r *deployRig) {
			raw, err := os.ReadFile("../policy/testdata/operator.toml")
			if err != nil {
				t.Fatal(err)
			}
			raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
			raw = bytes.ReplaceAll(raw, []byte("memory_mb = 512"), []byte("memory_mb = 256"))
			pol, err := policy.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			r.policy.p = pol
		},
		"routing_generation": func(r *deployRig) {
			r.inventory.snapshot.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: 1, Files: []target.CaddyFile{}})
		},
		"policy_missing":   func(r *deployRig) { r.policy.err = fmt.Errorf("missing policy") },
		"image_digest":     func(r *deployRig) { r.images.image.Digest = "sha256:" + strings.Repeat("b", 64) },
		"unknown_manifest": func(r *deployRig) { r.images.image.ManifestDigest = target.Observation[string]{Status: target.Unknown} },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			r := newDeployRig(t)
			p := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
			op := r.call(t, "apply", dispatch.ApplyArgs{PlanID: p.PlanID, IdempotencyKey: "fixture-key"}).Data.(jobs.Accepted)
			change(r)
			err := r.runner.Run(context.Background(), op.OperationID)
			if err == nil || result.ExitCode(err) != 5 {
				t.Fatalf("stale refusal %v category %d", err, result.ExitCode(err))
			}
			status := r.call(t, "operation", dispatch.OperationArgs{OperationID: op.OperationID}).Data.(jobs.Status)
			if status.Operation.State != ops.Failed || r.pulls != 0 || r.units.installs != 0 || r.health.calls != 0 {
				t.Fatalf("stale plan mutated runtime %+v", status)
			}
			found := false
			for _, event := range status.Events {
				if bytes.Contains(event.Payload, []byte("stale_plan")) {
					found = true
				}
			}
			if !found {
				t.Fatal("missing stale-plan event")
			}
		})
	}
}
func TestPlanningDependenciesFailClosed(t *testing.T) {
	for _, name := range []string{"policy", "store", "requester"} {
		t.Run(name, func(t *testing.T) {
			r := newDeployRig(t)
			s := r.service
			switch name {
			case "policy":
				s.Policy = nil
			case "store":
				s.Store = nil
			case "requester":
				s.Requester = ""
			}
			r.server.Planner = s
			raw, _ := json.Marshal(dispatch.PlanArgs{Spec: r.spec})
			request, _ := dispatch.EncodeRequest(dispatch.Request{Source: "fixture+test", SchemaVersion: 1, Op: "plan", RequestID: "fixture", Args: raw})
			envelope, err := r.server.Handle(context.Background(), bytes.NewReader(request))
			if err == nil || envelope.OK {
				t.Fatal("missing dependency accepted")
			}
			if len(r.launcher.ids) != 0 || r.pulls != 0 {
				t.Fatal("unwired request mutated runtime")
			}
		})
	}
}

func TestApplyAuthorizationFailsClosed(t *testing.T) {
	for _, name := range []string{"policy", "store", "requester"} {
		t.Run(name, func(t *testing.T) {
			r := newDeployRig(t)
			p := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
			service := r.service
			switch name {
			case "policy":
				service.Policy = nil
			case "store":
				service.Store = nil
			case "requester":
				service.Requester = ""
			}
			r.server = r.server.WithJobs(jobs.Service{Store: service.Store, Launcher: r.launcher, Requester: service.Requester}, service.Authorize)
			raw, _ := json.Marshal(dispatch.ApplyArgs{PlanID: p.PlanID, IdempotencyKey: "fixture-key"})
			request, _ := dispatch.EncodeRequest(dispatch.Request{Source: "fixture+test", SchemaVersion: 1, Op: "apply", RequestID: "fixture", Args: raw})
			response, err := r.server.Handle(context.Background(), bytes.NewReader(request))
			if err == nil || response.OK || len(r.launcher.ids) != 0 {
				t.Fatal("unauthorized apply launched")
			}
		})
	}
}

type lockCheckingImages struct {
	delegate ImageResolver
	store    *store.Store
	checked  bool
	t        *testing.T
}

func (i *lockCheckingImages) Resolve(ctx context.Context, ref spec.ImageReference, p target.Platform) (plan.Image, error) {
	wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	lock, err := i.store.AcquireHostLock(wait)
	if err == nil {
		lock.Release()
		i.t.Fatal("freshness read ran without host lock")
	}
	i.checked = true
	return i.delegate.Resolve(ctx, ref, p)
}
func TestFreshnessReadsHoldLock(t *testing.T) {
	r := newDeployRig(t)
	p := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	op := r.call(t, "apply", dispatch.ApplyArgs{PlanID: p.PlanID, IdempotencyKey: "fixture-key"}).Data.(jobs.Accepted)
	images := &lockCheckingImages{delegate: r.images, store: r.store, t: t}
	executor := r.runner.Executor.(Executor)
	executor.Service.Images = images
	r.runner.Executor = executor
	if err := r.runner.Run(context.Background(), op.OperationID); err != nil {
		t.Fatal(err)
	}
	if !images.checked {
		t.Fatal("freshness not checked")
	}
}

type operationRead struct {
	id     string
	planID string
	app    string
	scoped bool
	state  ops.State
}

type countingOperationInventory struct {
	t        *testing.T
	base     dispatch.Inventory
	store    *store.Store
	reads    []operationRead
	maxReads int
}

func (c *countingOperationInventory) Collect(ctx context.Context) (target.Snapshot, error) {
	return c.base.Collect(ctx)
}

func (c *countingOperationInventory) CollectFor(ctx context.Context, id, planID string) (target.Snapshot, error) {
	return c.recordRead(ctx, id, planID, "", false)
}

func (c *countingOperationInventory) CollectPlanFor(ctx context.Context, id, planID, app string) (target.Snapshot, error) {
	return c.recordRead(ctx, id, planID, app, true)
}

func (c *countingOperationInventory) recordRead(ctx context.Context, id, planID, app string, scoped bool) (target.Snapshot, error) {
	wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	lock, err := c.store.AcquireHostLock(wait)
	cancel()
	if err == nil {
		_ = lock.Release()
		c.t.Fatal("operation-bound read ran without host lock")
	}
	if c.maxReads > 0 && len(c.reads) >= c.maxReads {
		return target.Snapshot{}, errors.New("refused unexpected second initial read")
	}
	op, err := c.store.GetOperation(ctx, id)
	if err != nil {
		return target.Snapshot{}, err
	}
	c.reads = append(c.reads, operationRead{id: id, planID: planID, app: app, scoped: scoped, state: op.State})
	return c.base.Collect(ctx)
}

type countingImages struct {
	t           *testing.T
	delegate    ImageResolver
	store       *store.Store
	requireLock bool
	calls       int
}

func (i *countingImages) Resolve(ctx context.Context, ref spec.ImageReference, p target.Platform) (plan.Image, error) {
	if i.requireLock {
		wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		lock, err := i.store.AcquireHostLock(wait)
		cancel()
		if err == nil {
			_ = lock.Release()
			i.t.Fatal("image resolution ran without host lock")
		}
	}
	i.calls++
	return i.delegate.Resolve(ctx, ref, p)
}

type fakeWriterStarts struct{}

func (fakeWriterStarts) BindWriterStart(context.Context, string, plan.Plan, policy.Desired) error {
	return nil
}

func (fakeWriterStarts) ClearWriterStart(context.Context, string) error { return nil }

type fakeReplicaPersistent struct {
	prepared int
}

func (p *fakeReplicaPersistent) PreparePersistent(context.Context, string, plan.Plan, policy.Desired) error {
	p.prepared++
	return nil
}

func (p *fakeReplicaPersistent) PersistentPrepared(context.Context, string, plan.Plan, policy.Desired) (bool, error) {
	return p.prepared > 0, nil
}

func TestSinglePassFreshnessReadsAndImageResolutions(t *testing.T) {
	r := newDeployRig(t)
	ctx := t.Context()
	r.server.Apps = apps.Service{Store: r.store, Inventory: r.inventory, LoadPolicy: r.policy.Load}

	runCounted := func(name, planID, key string, maxReads int) ([]operationRead, int) {
		t.Helper()
		accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planID, IdempotencyKey: key}).Data.(jobs.Accepted)
		inv := &countingOperationInventory{t: t, base: r.inventory, store: r.store, maxReads: maxReads}
		imgs := &countingImages{t: t, delegate: r.images, store: r.store, requireLock: true}
		exec := r.runner.Executor.(Executor)
		exec.Service.Inventory = inv
		exec.Service.Images = imgs
		r.runner.Executor = exec
		if err := r.runner.Run(ctx, accepted.OperationID); err != nil {
			t.Fatalf("%s failed: %v", name, err)
		}
		for _, read := range inv.reads {
			if read.id != accepted.OperationID || read.planID != planID {
				t.Fatalf("%s read wrong identity: got (%q,%q) want (%q,%q)", name, read.id, read.planID, accepted.OperationID, planID)
			}
		}
		return inv.reads, imgs.calls
	}

	// 1. Create (fake refuses any 2nd initial read).
	created := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	reads, imgs := runCounted("create", created.PlanID, "single-create", 1)
	if len(reads) != 1 || reads[0].state != ops.Queued || !reads[0].scoped || reads[0].app != "hello" || imgs != 1 {
		t.Fatalf("create reads=%+v imgs=%d", reads, imgs)
	}

	// 2. NoOp (fake refuses any 2nd initial read).
	noop := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	if noop.Kind != plan.NoOp {
		t.Fatalf("expected NoOp, got %+v", noop)
	}
	reads, imgs = runCounted("noop", noop.PlanID, "single-noop", 1)
	if len(reads) != 1 || reads[0].state != ops.Queued || !reads[0].scoped || reads[0].app != "hello" || imgs != 1 {
		t.Fatalf("noop reads=%+v imgs=%d", reads, imgs)
	}

	// 3. Update with secret binding (fake refuses any 2nd initial read).
	r.inventory.secrets = []target.Secret{{ID: "sec-1", Name: "brine.hello.hello-token.v1"}}
	withSecret := r.spec + "\n[secrets]\nAPI_TOKEN = \"hello-token\"\n"
	updated := r.call(t, "plan", dispatch.PlanArgs{Spec: withSecret}).Data.(dispatch.Planned)
	if updated.Kind != plan.Update {
		t.Fatalf("expected Update, got %+v", updated)
	}
	reads, imgs = runCounted("update", updated.PlanID, "single-update", 1)
	if len(reads) != 1 || reads[0].state != ops.Queued || !reads[0].scoped || reads[0].app != "hello" || imgs != 1 {
		t.Fatalf("update reads=%+v imgs=%d", reads, imgs)
	}

	// 4. Rollback (fake refuses any 2nd initial read).
	rolled := r.call(t, "rollback", dispatch.RollbackArgs{App: "hello"}).Data.(apps.RollbackPlan)
	reads, imgs = runCounted("rollback", rolled.PlanID, "single-rollback", 1)
	if len(reads) != 1 || reads[0].state != ops.Queued || !reads[0].scoped || reads[0].app != "hello" || imgs != 1 {
		t.Fatalf("rollback reads=%+v imgs=%d", reads, imgs)
	}
}

func TestReplicaRevisionCountsInitialFreshnessAndCommitReadbackSeparately(t *testing.T) {
	r := newDeployRig(t)
	ctx := t.Context()
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	raw = append(raw, []byte(fmt.Sprintf(`
[[backup_destinations]]
reference = "primary"
endpoint = "https://storage.example"
region = "region-1"
bucket = "backups"
base_prefix = "brine"
credential_ref = "primary"

[[backup_retention]]
destination = "primary"
endpoint = "https://storage.example"
bucket = "backups"
base_prefix = "brine"
verification_id = "44444444444444444444444444444444"
verified_at = %q
freshness_seconds = 3600
no_object_expiration = true
`, now.Add(-time.Minute).Format(time.RFC3339Nano)))...)
	r.policy.p, err = policy.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	persistSpec := r.spec + fmt.Sprintf(`
[runtime]
uid = 10001
gid = 10001
[[databases]]
name = "main"
persistent_root = "/srv/brine/data"
mount_path = "/data"
filename = "app.db"
backup_destination = "primary"
sync_interval = "60s"
[[schema_compatibility]]
database = "main"
accepts = [%q]
startup = "preserve"
`, data.EmptyMarker)
	app1, err := spec.Parse([]byte(persistSpec))
	if err != nil {
		t.Fatal(err)
	}
	d1, err := policy.Normalize(app1, r.policy.p)
	if err != nil {
		t.Fatal(err)
	}
	incID := data.AppIncarnationID(strings.Repeat("1", 32))
	dbID := data.DatabaseID(strings.Repeat("2", 32))
	bindID := data.ReplicaBindingID(strings.Repeat("3", 32))
	epochID := data.ReplicaEpochID(strings.Repeat("5", 32))
	relDir, err := data.RelativeDirectory(incID, dbID)
	if err != nil {
		t.Fatal(err)
	}
	binding := data.SQLiteDatabaseBinding{
		DatabaseID:        dbID,
		IncarnationID:     incID,
		Name:              "main",
		Root:              "/srv/brine/data",
		RelativeDirectory: relDir,
		MountPath:         "/data",
		Filename:          "app.db",
		ReplicaBindingID:  bindID,
	}
	dest := d1.BackupDestinations[0]
	retention := data.RetentionEvidence{
		Destination:        dest.Reference,
		Endpoint:           dest.Endpoint,
		Bucket:             dest.Bucket,
		BasePrefix:         dest.BasePrefix,
		VerificationID:     strings.Repeat("4", 32),
		VerifiedAt:         now.Add(-time.Minute).Format(time.RFC3339Nano),
		FreshnessSeconds:   3600,
		NoObjectExpiration: true,
	}
	root := data.RootEvidence{
		Root:          "/srv/brine/data",
		Device:        1,
		Inode:         2,
		Filesystem:    "ext4",
		POSIXLocks:    true,
		DurableRename: true,
		FreeBytes:     d1.MinimumFreeDiskBytes * 2,
		FreeInodes:    10,
		ObservedAt:    now,
	}
	mapping := data.MappingEvidence{
		Runtime:            *d1.Runtime,
		RunnerUID:          1000,
		RunnerGID:          1000,
		Root:               root.Root,
		Device:             root.Device,
		Image:              string(d1.Image),
		KeepID:             true,
		PrivateModes:       true,
		HostReadWrite:      true,
		ContainerReadWrite: true,
		ObservedAt:         now,
	}
	dbFact := target.PersistentDatabase{
		Database:    binding,
		Root:        root,
		Mapping:     target.Known(mapping),
		Retention:   target.Known(retention),
		Credentials: target.Known(data.CredentialEvidence{BindingID: bindID, EpochID: epochID, Destination: "primary", Reference: "primary", Version: 1, PolicyHash: d1.PolicyHash, ReceivedAt: now.Add(-time.Minute)}),
		Usage:       target.Known(data.StorageUsage{}),
		Definitions: []data.SQLiteSchemaDefinition{{Database: "main", Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256}},
		Schema:      data.SQLiteSchemaObservation{DatabaseID: dbID, State: data.AllocatedEmpty, Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256, ObservedAt: now},
	}
	r.service.Data = staticPersistentFacts{obs: target.Known([]target.PersistentDatabase{dbFact})}
	persistent := &fakeReplicaPersistent{}
	exec := r.runner.Executor.(Executor)
	exec.Service = r.service
	exec.Engine.PersistentData = persistent
	exec.Engine.WriterStarts = fakeWriterStarts{}
	exec.Engine.Compatibility = DataCompatibility{Store: r.store}
	exec.Engine.Routes = fakeRoutes{r.policy.p}
	r.runner.Executor = exec
	r.server.Planner = r.service

	initial := r.call(t, "plan", dispatch.PlanArgs{Spec: persistSpec}).Data.(dispatch.Planned)
	if initial.Kind != plan.Create {
		t.Fatalf("initial plan=%+v", initial)
	}
	op1 := r.call(t, "apply", dispatch.ApplyArgs{PlanID: initial.PlanID, IdempotencyKey: "replica-initial"}).Data.(jobs.Accepted)
	if err := r.runner.Run(ctx, op1.OperationID); err != nil {
		t.Fatal(err)
	}

	revisedSpec := strings.Replace(persistSpec, `sync_interval = "60s"`, `sync_interval = "120s"`, 1)
	revised := r.call(t, "plan", dispatch.PlanArgs{Spec: revisedSpec}).Data.(dispatch.Planned)
	if revised.Kind != plan.Update {
		t.Fatalf("revised plan=%+v", revised)
	}
	storedRevised, _, err := r.store.LoadPlan(ctx, revised.PlanID)
	if err != nil || storedRevised.Lifecycle != plan.ReviseReplica {
		t.Fatalf("expected ReviseReplica lifecycle, got %q err=%v", storedRevised.Lifecycle, err)
	}
	op2 := r.call(t, "apply", dispatch.ApplyArgs{PlanID: revised.PlanID, IdempotencyKey: "replica-revise"}).Data.(jobs.Accepted)
	inv := &countingOperationInventory{t: t, base: r.inventory, store: r.store, maxReads: 2}
	imgs := &countingImages{t: t, delegate: r.images, store: r.store, requireLock: true}
	exec = r.runner.Executor.(Executor)
	exec.Service.Inventory = inv
	exec.Service.Images = imgs
	r.runner.Executor = exec
	if err := r.runner.Run(ctx, op2.OperationID); err != nil {
		t.Fatal(err)
	}
	if len(inv.reads) != 2 || inv.reads[0].state != ops.Queued || !inv.reads[0].scoped || inv.reads[0].app != "hello" || inv.reads[1].state != ops.Committing || inv.reads[1].scoped || imgs.calls != 2 {
		t.Fatalf("replica revision reads=%+v imgs=%d", inv.reads, imgs.calls)
	}
	for _, read := range inv.reads {
		if read.id != op2.OperationID || read.planID != revised.PlanID {
			t.Fatalf("replica read wrong identity: %+v", read)
		}
	}
}

type staticPersistentFacts struct {
	obs target.Observation[[]target.PersistentDatabase]
}

func (f staticPersistentFacts) Collect(context.Context, policy.Desired) (target.Observation[[]target.PersistentDatabase], error) {
	return f.obs, nil
}
