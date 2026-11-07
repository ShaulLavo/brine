//go:build linux

package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

type gatewayHostInventory struct {
	base    dispatch.Inventory
	manager *caddy.Manager
}

func (i gatewayHostInventory) Collect(ctx context.Context) (target.Snapshot, error) {
	snapshot, err := i.base.Collect(ctx)
	if err != nil {
		return snapshot, err
	}
	observed, err := i.manager.Observe()
	if err != nil {
		return snapshot, err
	}
	files := make([]target.CaddyFile, 0, len(observed.Files))
	for name, hash := range observed.Files {
		files = append(files, target.CaddyFile{Name: name, Hash: hash})
	}
	snapshot.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: observed.Generation, Files: files})
	return snapshot, nil
}

// Captured pinned adapter output checks the real host composition. Reload and
// process observation here are fakes, not evidence of a live service or drain.
type gatewayHostCaddy struct {
	t                     *testing.T
	root, appDomain, port string
	validations, reloads  int
}

func (v *gatewayHostCaddy) Validate(context.Context, string) error {
	return fmt.Errorf("gateway candidate used general validator")
}
func (v *gatewayHostCaddy) ValidateGateway(_ context.Context, request caddy.GatewayValidation) error {
	if !filepath.IsAbs(request.Candidate()) || len(request.Environment()) != 1 {
		return fmt.Errorf("invalid gateway validation capability")
	}
	v.validations++
	return nil
}
func (v *gatewayHostCaddy) Adapt(_ context.Context, path string) ([]byte, error) {
	// #nosec G304 -- Test-only candidate supplied by the real Manager in this owned fixture root.
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	_, imported, ok := strings.Cut(string(raw), "import ")
	if !ok {
		return nil, fmt.Errorf("candidate import missing")
	}
	dir := strings.TrimSuffix(strings.TrimSpace(imported), "/*.caddy")
	return v.configuration(dir)
}
func (v *gatewayHostCaddy) ReadLoaded(context.Context) ([]byte, error) {
	return v.configuration(filepath.Join(v.root, "current"))
}
func (v *gatewayHostCaddy) Reload(context.Context) error { v.reloads++; return nil }
func (v *gatewayHostCaddy) configuration(dir string) ([]byte, error) {
	file := "gateway-first.json"
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Stat("hello.caddy"); err == nil {
		file = "gateway-later-app.json"
	}
	raw, err := os.ReadFile(filepath.Join("../caddy/testdata", file))
	raw = bytes.ReplaceAll(raw, []byte("app.example.org"), []byte(v.appDomain))
	raw = bytes.ReplaceAll(raw, []byte("127.0.0.1:20001"), []byte("127.0.0.1:"+v.port))
	return raw, err
}

func hostGatewayManager(t *testing.T, config store.DropGatewayConfig, generation uint64) (*caddy.Manager, *gatewayHostCaddy, []byte) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, fmt.Sprintf("gen-%d", generation))
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	site, err := caddy.CommittedGatewaySite(config.Head())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := caddy.Render(site)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, caddy.GatewayFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Base(dir), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	adapter := &gatewayHostCaddy{t: t, root: root, appDomain: "hello.example.com", port: "20000"}
	manager, err := caddy.NewManager(root, adapter, adapter)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager, adapter, []byte("www.example.com {\n respond \"operator fixture\"\n}\nimport " + root + "/current/*.caddy\n")
}

type gatewayArchiveUnits struct{ archiveRemovalUnits }

func (gatewayArchiveUnits) InspectArchiveRemove(context.Context, string, string) (bool, error) {
	return true, nil
}

func TestCommittedGatewayActualDeployRemovalAndArchive(t *testing.T) {
	r := newDeployRig(t)
	config := seedHostGatewayConfig(t, r.store)
	manager, adapter, main := hostGatewayManager(t, config, 1)
	r.service.Inventory = gatewayHostInventory{base: r.inventory, manager: manager}
	executor := r.runner.Executor.(Executor)
	executor.Service = r.service
	routes := apply.GenerationRoutes{Manager: manager, Main: func(context.Context) ([]byte, error) { return main, nil }, Site: func(d policy.Desired, p target.Port) (caddy.Site, error) {
		if p > 65535 {
			return caddy.Site{}, store.ErrInvalid
		}
		return caddy.CommittedSite(d, spec.Port(p))
	}}
	executor.Engine.Routes = routes
	r.runner.Executor = executor
	r.server.Planner = r.service
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	if planned.Kind != plan.Create {
		t.Fatal(planned)
	}
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "app-with-gateway"}).Data.(jobs.Accepted)
	if err := r.runner.Run(t.Context(), accepted.OperationID); err != nil {
		t.Fatal(err)
	}
	release, err := r.store.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	_, desired, err := r.store.LoadPlan(t.Context(), release.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := r.service.removalFacts(t.Context(), desired)
	if err != nil {
		t.Fatal(err)
	}
	requireHostGatewaySite(t, facts.Routing, config)
	generation, err := r.store.Generation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	archival := archive.Plan{Generation: generation, Candidate: archive.Candidate{App: "hello", ReleaseID: release.ID}}
	archived, err := (archiveHost{service: r.service}).archiveRouteState(t.Context(), archival)
	if err != nil {
		t.Fatal(err)
	}
	requireHostGatewaySite(t, archived, config)
	outcome, err := routes.Withdraw(t.Context(), facts.Routing, "hello")
	if err != nil || outcome.Outcome != caddy.Applied {
		t.Fatal(outcome, err)
	}
	requireHostGatewaySite(t, outcome.Next, config)
	if len(outcome.Next.Files) != 1 {
		t.Fatal("withdrawal retained app route")
	}
	recoveryHost := archiveHost{service: r.service, routes: routes, units: gatewayArchiveUnits{}}
	recovered, err := recoveryHost.recoveryRuntime(t.Context(), archival)
	if err != nil {
		t.Fatal(err)
	}
	requireHostGatewaySite(t, recovered.observed, config)
	requireHostGatewaySite(t, recovered.before, config)
	if recovered.routePresent || len(recovered.observed.Sites) != 1 || len(recovered.before.Sites) != 2 {
		t.Fatal("archive recovery changed route withdrawal")
	}
	if err = routes.SettleWithdrawal(t.Context(), recovered.before, recovered.observed, "hello"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(adapter.root, "current", caddy.GatewayFile))
	if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != config.FileHash() {
		t.Fatal("gateway file lost after app withdrawal", err)
	}
	if adapter.validations != 3 || adapter.reloads != 3 {
		t.Fatal("whole-candidate path not used", adapter.validations, adapter.reloads)
	}
}

func TestCommittedGatewayNativeWithdrawalAndRecovery(t *testing.T) {
	r := newNativeWithdrawalRig(t)
	config := seedHostGatewayConfig(t, r.state)
	manager, adapter, _ := hostGatewayManager(t, config, 2)
	release, err := r.state.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	site, err := caddy.CommittedManagedSite(r.desired, *r.original.Managed)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := caddy.Render(site)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(adapter.root, "current", "hello.caddy"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	r.snapshot.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: 2, Files: []target.CaddyFile{{Name: caddy.GatewayFile, Hash: config.FileHash()}, release.CaddyFile}})
	r.service.Inventory = withdrawalInventory{snapshot: r.snapshot, state: r.state}
	current, err := nativeCommittedRouteStates(t.Context(), r.service, manager)
	if err != nil {
		t.Fatal(err)
	}
	requireHostGatewaySite(t, current, config)
	if len(current.Files) != 2 {
		t.Fatal("committed managed route missing")
	}
	// The readback input projects an app-only withdrawal, not gateway lifecycle.
	if err = os.Remove(filepath.Join(adapter.root, "current", "hello.caddy")); err != nil {
		t.Fatal(err)
	}
	delete(current.Files, "hello.caddy")
	delete(current.Sites, "hello.caddy")
	previous := maps.Clone(current.Files)
	previous[release.CaddyFile.Name] = release.CaddyFile.Hash
	record := store.NativePreparedRoutes{App: "hello", PreviousGeneration: 1, CurrentGeneration: 2, PreviousFiles: previous, CurrentFiles: current.Files}
	runtime := nativeBackupRuntime{state: r.state, routes: manager}
	_, observed, prior, err := runtime.preparedObservedRouteStates(t.Context(), r.service, record)
	if err != nil {
		t.Fatal(err)
	}
	requireHostGatewaySite(t, observed, config)
	requireHostGatewaySite(t, prior, config)
	if len(observed.Sites) != 1 || len(prior.Sites) != 2 {
		t.Fatal("withdrawal projection changed")
	}
	r.snapshot.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: 2, Files: []target.CaddyFile{{Name: caddy.GatewayFile, Hash: config.FileHash()}}})
	r.service.Inventory = withdrawalInventory{snapshot: r.snapshot, state: r.state}
	if _, err = nativeCommittedRouteStates(t.Context(), r.service, manager); err == nil {
		t.Fatal("withdrawal receipt that omits gateway accepted")
	}
	if adapter.validations != 0 || adapter.reloads != 0 {
		t.Fatal("read-only reconstruction changed Caddy")
	}
	record.CurrentFiles = maps.Clone(current.Files)
	record.CurrentFiles[caddy.GatewayFile] = "sha256:" + strings.Repeat("f", 64)
	if _, _, _, err = runtime.preparedObservedRouteStates(t.Context(), r.service, record); err == nil {
		t.Fatal("changed gateway recovery hash accepted")
	}
}
