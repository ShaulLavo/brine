//go:build linux

package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/caddy"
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

const (
	fleetFirstPort = target.Port(20000)
	fleetMovedPort = target.Port(21000)
)

// fleetCaddy adapts a complete candidate generation, one route per app file.
type fleetCaddy struct{}

func (fleetCaddy) Validate(context.Context, string) error { return nil }
func (fleetCaddy) Reload(context.Context) error           { return nil }
func (fleetCaddy) Adapt(_ context.Context, path string) ([]byte, error) {
	generation := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "candidate-"), ".caddy")
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), generation, "*.caddy"))
	if err != nil {
		return nil, err
	}
	routes := []any{}
	for _, file := range files {
		raw, err := os.ReadFile(file) // #nosec G304 -- Fixture generation directory.
		if err != nil {
			return nil, err
		}
		routes = append(routes, fleetRoute(string(raw)))
	}
	return json.Marshal(map[string]any{"apps": map[string]any{"http": map[string]any{"servers": map[string]any{"srv0": map[string]any{"routes": routes}}}}})
}

func fleetRoute(text string) any {
	lines := strings.Split(text, "\n")
	header := func(name, value string) any {
		return map[string]any{"handler": "headers", "response": map[string]any{"set": map[string]any{name: []string{value}}}}
	}
	handlers := []any{
		header("X-Content-Type-Options", "nosniff"),
		header("Referrer-Policy", "no-referrer"),
		map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]any{"dial": strings.TrimPrefix(lines[1], "\treverse_proxy ")}}},
	}
	return map[string]any{
		"match":    []any{map[string]any{"host": strings.Split(strings.TrimSuffix(lines[0], " {"), ", ")}},
		"handle":   []any{map[string]any{"handler": "subroute", "routes": []any{map[string]any{"handle": handlers}}}},
		"terminal": true,
	}
}

type fleetUnits map[string]string

func (u fleetUnits) VerifyCurrent(_ context.Context, name string, hashes ...string) error {
	if !slices.Contains(hashes, u[name]) {
		return errors.New("foreign live unit")
	}
	return nil
}
func (fleetUnits) Stage(context.Context, quadlet.Unit) error { return nil }
func (u fleetUnits) Install(_ context.Context, unit quadlet.Unit, _ string) error {
	u[unit.Name()] = unit.Hash()
	return nil
}
func (u fleetUnits) Rollback(_ context.Context, name, _, previous string) error {
	u[name] = previous
	return nil
}

// fleetInventory reports every committed app and the real route files on disk.
type fleetInventory struct {
	base   target.Snapshot
	store  *store.Store
	routes *caddy.Manager
	active map[string]bool
	drift  func(*target.App)
}

func (i *fleetInventory) Collect(ctx context.Context) (target.Snapshot, error) {
	snap := i.base
	generation, err := i.store.Generation(ctx)
	if err != nil {
		return snap, err
	}
	snap.Generation = target.Known(generation)
	observed, err := i.routes.Observe()
	if err != nil {
		return snap, err
	}
	files, live := []target.CaddyFile{}, []target.LiveCaddyFile{}
	running, ports, owners := []target.App{}, []target.Port{}, []target.PortOwner{}
	for _, name := range []string{"hello", "other"} {
		release, err := i.store.CurrentRelease(ctx, name)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return snap, err
		}
		_, desired, err := i.store.LoadPlan(ctx, release.PlanID)
		if err != nil {
			return snap, err
		}
		domains := []string{}
		for _, domain := range desired.Domains {
			domains = append(domains, string(domain))
		}
		app := target.App{UDPPublication: target.Observation[target.UDPPublication]{Status: target.Absent}, Name: name, Image: target.Known(target.Image{Digest: release.Image.Digest, Platform: release.Image.Platform}), AllocatedHostPort: target.Known(release.HostPort), QuadletUnits: target.Known(slices.Clone(release.Units)), Secrets: target.Known([]target.Secret{})}
		unitActive := target.Known(i.active[name+".service"])
		app.UnitActive = &unitActive
		if i.drift != nil {
			i.drift(&app)
		}
		running = append(running, app)
		file := name + ".caddy"
		files = append(files, target.CaddyFile{Name: file, Hash: observed.Files[file]})
		live = append(live, target.LiveCaddyFile{Name: file, App: name, Domains: target.Known(domains)})
		if !i.active[name+".service"] {
			continue
		}
		ports = append(ports, release.HostPort)
		owners = append(owners, target.PortOwner{Port: release.HostPort, App: name, Process: "rootlessport", Unit: name + ".service"})
	}
	snap.Apps = target.Known(running)
	snap.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: observed.Generation, Files: files})
	snap.LiveCaddyFiles = target.Known(live)
	snap.UsedPorts = target.Known(ports)
	snap.PortOwners = target.Known(owners)
	return snap, nil
}

type fleetRig struct {
	*deployRig
	fleet  *fleetInventory
	units  fleetUnits
	active map[string]bool
	root   string
}

// newFleetRig publishes through the production route gate and a real Caddy
// manager, so a deployment has to carry every other app's committed route.
func newFleetRig(t *testing.T) *fleetRig {
	t.Helper()
	r := newDeployRig(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "gen-0"), 0755); err != nil { // #nosec G301 -- Fixture matches the owned generation mode.
		t.Fatal(err)
	}
	if err := os.Symlink("gen-0", filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	manager, err := caddy.NewManager(root, fleetCaddy{}, fleetCaddy{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	active := map[string]bool{}
	fleet := &fleetInventory{base: r.inventory.snapshot, store: r.store, routes: manager, active: active}
	r.service.Inventory = fleet
	r.server.Planner = r.service
	operations := apps.Service{Store: r.store, Inventory: fleet, LoadPolicy: r.policy.Load}
	r.server.Config, r.server.Apps = operations, operations

	executor := r.runner.Executor.(Executor)
	executor.Service = r.service
	units := fleetUnits{}
	executor.Engine.Units = units
	executor.Engine.Routes = apply.GenerationRoutes{
		Manager: manager,
		Main: func(context.Context) ([]byte, error) {
			return []byte("import " + root + "/current/*.caddy\n"), nil
		},
		Site: deploymentSite(r.policy),
	}
	services := executor.Engine.Systemd.(*systemd.Fake)
	services.StartFunc = func(_ context.Context, unit systemd.Unit) error { active[unit.String()] = true; return nil }
	services.StopFunc = func(_ context.Context, unit systemd.Unit) error { active[unit.String()] = false; return nil }
	services.IsActiveFunc = func(_ context.Context, unit systemd.Unit) (bool, error) { return active[unit.String()], nil }
	services.ShowFunc = func(_ context.Context, unit systemd.Unit) (systemd.Properties, error) {
		if unit.String() != "hello.service" && unit.String() != "other.service" {
			return systemd.Properties{}, &localexec.Error{Kind: localexec.NotFound}
		}
		if active[unit.String()] {
			return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
		}
		return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
	}
	executor.Engine.Podman.(*podman.Fake).ContainerStateFunc = func(_ context.Context, name podman.Name) (podman.ContainerState, error) {
		if active[strings.TrimPrefix(name.String(), "systemd-")+".service"] {
			return podman.ContainerState{Running: true, Status: "running"}, nil
		}
		return podman.ContainerState{Status: "exited"}, nil
	}
	r.runner.Executor = executor
	return &fleetRig{deployRig: r, fleet: fleet, units: units, active: active, root: root}
}

func (r *fleetRig) otherSpec() string {
	other := strings.Replace(r.spec, `name = "hello"`, `name = "other"`, 1)
	return strings.Replace(other, "hello.example.com", "other.example.net", 1)
}

// editPolicy replaces one line of the operator policy the rig starts with.
func (r *fleetRig) editPolicy(t *testing.T, from, to string) {
	t.Helper()
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	raw = bytes.Replace(raw, []byte("schema_version = 1\n"), []byte("schema_version = 1\ncaddy_port = 443\n"), 1)
	if !bytes.Contains(raw, []byte(from)) {
		t.Fatalf("policy fixture has no %q", from)
	}
	r.policy.p, err = policy.Parse(bytes.Replace(raw, []byte(from), []byte(to), 1))
	if err != nil {
		t.Fatal(err)
	}
}

func (r *fleetRig) revokeHelloDomain(t *testing.T) {
	t.Helper()
	r.editPolicy(t, `"*.Example.com", `, "")
}

func (r *fleetRig) route(t *testing.T, app string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.root, "current", app+".caddy")) // #nosec G304 -- Fixture directory and fixed app names.
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (r *fleetRig) run(t *testing.T, planID, key string) error {
	t.Helper()
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planID, IdempotencyKey: key}).Data.(jobs.Accepted)
	return r.runner.Run(t.Context(), accepted.OperationID)
}

func (r *fleetRig) requireRelease(t *testing.T, app, planID string) ops.Release {
	t.Helper()
	release, err := r.store.CurrentRelease(t.Context(), app)
	if err != nil || release.PlanID != planID {
		t.Fatalf("%s release = %+v, %v; want plan %s", app, release, err, planID)
	}
	return release
}

func TestDeployBesideAnAppThePolicyNoLongerAllows(t *testing.T) {
	r := newFleetRig(t)
	hello := r.deploySecretRelease(t, "fixture-hello")
	helloRoute := r.route(t, "hello")
	r.revokeHelloDomain(t)

	other, err := spec.Parse([]byte(r.otherSpec()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.service.DeploymentState(t.Context(), other); err != nil {
		t.Errorf("deployment state for another app: %v", err)
	}
	envelope, err := r.tryCall(t, "plan", dispatch.PlanArgs{Spec: r.otherSpec()})
	if err != nil {
		t.Fatalf("plan for another app: %v", err)
	}
	planned := envelope.Data.(dispatch.Planned)
	if planned.Kind != plan.Create {
		t.Fatalf("plan for another app = %+v", planned)
	}
	if err := r.run(t, planned.PlanID, "fixture-other"); err != nil {
		t.Fatal(err)
	}
	r.requireRelease(t, "other", planned.PlanID)
	if kept := r.requireRelease(t, "hello", hello.PlanID); kept.ID != hello.ID {
		t.Errorf("hello release changed from %s to %s", hello.ID, kept.ID)
	}
	if r.route(t, "hello") != helloRoute || !strings.Contains(r.route(t, "other"), "other.example.net") {
		t.Errorf("published routes: hello %q, other %q", r.route(t, "hello"), r.route(t, "other"))
	}

	_, err = r.tryCall(t, "plan", dispatch.PlanArgs{Spec: r.spec})
	if !result.HasCode(err, result.PolicyRefused) {
		t.Errorf("redeploy of the revoked app = %v, want %s", err, result.PolicyRefused)
	}
}

func TestConfigRepairsAnAppThePolicyNoLongerAllows(t *testing.T) {
	cases := map[string]struct {
		spec, from, to string
		edits          []apps.Edit
		route          string
	}{
		"domain_revoked": {
			from: `"*.Example.com", `,
			edits: []apps.Edit{
				{Key: "domains", Value: "other.example.net", Action: "add"},
				{Key: "domains", Value: "hello.example.com", Action: "remove"},
			},
			route: "other.example.net {\n\treverse_proxy 127.0.0.1:20000\n",
		},
		"memory_ceiling_lowered": {
			spec: "[resources]\nmemory_mb = 512\npids_limit = 128\n",
			from: "memory_mb = 512", to: "memory_mb = 256",
			edits: []apps.Edit{{Key: "resources.memory_mb", Value: "256", Action: "set"}},
			route: "hello.example.com {\n\treverse_proxy 127.0.0.1:20000\n",
		},
		"port_range_moved": {
			from: "# ports", to: "[app_ports]\nmin = 21000\nmax = 22000",
			edits: []apps.Edit{{Key: "environment.MODE", Value: "repaired", Action: "set"}},
			route: "hello.example.com {\n\treverse_proxy 127.0.0.1:20000\n",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newFleetRig(t)
			r.spec += c.spec
			r.deploySecretRelease(t, "fixture-hello")
			r.editPolicy(t, c.from, c.to)
			planned := r.call(t, "config_set", dispatch.ConfigArgs{App: "hello", Edits: c.edits}).Data.(apps.ConfigPlan)
			if planned.Kind != plan.Update {
				t.Fatalf("config plan = %+v", planned)
			}
			if err := r.run(t, planned.PlanID, "fixture-repair"); err != nil {
				t.Fatal(err)
			}
			if release := r.requireRelease(t, "hello", planned.PlanID); release.HostPort != fleetFirstPort {
				t.Errorf("host port = %d, want the retained %d", release.HostPort, fleetFirstPort)
			}
			if got := r.route(t, "hello"); !strings.HasPrefix(got, c.route) {
				t.Errorf("published route %q, want prefix %q", got, c.route)
			}
		})
	}
}

// Only the app that already holds a port keeps it outside the moved range.
func TestMovedPortRangeAppliesToNewApps(t *testing.T) {
	r := newFleetRig(t)
	r.deploySecretRelease(t, "fixture-hello")
	r.editPolicy(t, "# ports", "[app_ports]\nmin = 21000\nmax = 22000")
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.otherSpec()}).Data.(dispatch.Planned)
	if err := r.run(t, planned.PlanID, "fixture-other"); err != nil {
		t.Fatal(err)
	}
	if release := r.requireRelease(t, "other", planned.PlanID); release.HostPort != fleetMovedPort {
		t.Errorf("new app host port = %d, want %d", release.HostPort, fleetMovedPort)
	}
}

// badRelease fails the direct or the routed probe of the /bad release.
type badRelease struct {
	gatedHealth
	routed bool
}

func (h *badRelease) Check(ctx context.Context, d policy.Desired, port target.Port, routed bool) error {
	if d.Health.Path == "/bad" && routed != h.routed {
		return nil
	}
	return h.gatedHealth.Check(ctx, d, port, routed)
}

// repairedSpec moves the app from its revoked domain to an allowed one.
func (r *fleetRig) repairedSpec(healthPath string) string {
	return strings.Replace(r.spec, "hello.example.com", "new.example.net", 1) + "[health]\npath = \"" + healthPath + "\"\n"
}

func (r *fleetRig) deploy(t *testing.T, spec, key string) ops.State {
	t.Helper()
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: spec}).Data.(dispatch.Planned)
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: key}).Data.(jobs.Accepted)
	runErr := r.runner.Run(t.Context(), accepted.OperationID)
	state := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status).Operation.State
	if (runErr == nil) != (state == ops.Succeeded) {
		t.Fatalf("deployment ended %s with %v", state, runErr)
	}
	return state
}

// A failed update puts the old files back for every policy. It starts a release
// that the policy no longer allows only if that release was running.
func TestFailedUpdateOfAnAppThePolicyNoLongerAllows(t *testing.T) {
	cases := map[string]struct {
		allowed, running bool
		started          bool
		state            ops.State
	}{
		"allowed_running":    {allowed: true, running: true, started: true, state: ops.RolledBack},
		"allowed_stopped":    {allowed: true, started: true, state: ops.RolledBack},
		"disallowed_running": {running: true, started: true, state: ops.RolledBack},
		"disallowed_stopped": {state: ops.RecoveryRequired},
	}
	for name, c := range cases {
		for moment, published := range map[string]bool{"before_publication": false, "after_publication": true} {
			t.Run(name+"_"+moment, func(t *testing.T) {
				r := newFleetRig(t)
				executor := r.runner.Executor.(Executor)
				executor.Engine.Health = &badRelease{gatedHealth{gate: policyHealth{r.policy}, failing: func() {}, probing: func() {}}, published}
				r.runner.Executor = executor
				r.editPolicy(t, "# ports", "# ports")
				hello := r.deploySecretRelease(t, "fixture-hello")
				helloRoute := r.route(t, "hello")
				domains := `"*.Example.com", "other.example.net", "new.example.net"`
				if !c.allowed {
					domains = `"other.example.net", "new.example.net"`
				}
				r.editPolicy(t, `"*.Example.com", "other.example.net"`, domains)
				r.active["hello.service"] = c.running

				if state := r.deploy(t, r.repairedSpec("/bad"), "fixture-bad"); state != c.state {
					t.Errorf("failed update ended %s, want %s", state, c.state)
				}
				if r.active["hello.service"] != c.started {
					t.Errorf("old release running = %v, want %v", r.active["hello.service"], c.started)
				}
				r.requireRelease(t, "hello", hello.PlanID)
				if got := r.route(t, "hello"); got != helloRoute {
					t.Errorf("restored route %q, want %q", got, helloRoute)
				}
				if got := r.units["hello.container"]; got != hello.Units[0].Hash {
					t.Errorf("restored unit %s, want %s", got, hello.Units[0].Hash)
				}

				if state := r.deploy(t, r.otherSpec(), "fixture-other"); state != ops.Succeeded {
					t.Errorf("another app's deployment ended %s", state)
				}
				if state := r.deploy(t, r.repairedSpec("/"), "fixture-next"); state != ops.Succeeded || !r.active["hello.service"] {
					t.Errorf("the app's next deployment ended %s", state)
				}
			})
		}
	}
}

// A rollback leaves the running release, so only its target needs permission.
func TestRollbackAwayFromWhatThePolicyNoLongerAllows(t *testing.T) {
	for name, edit := range map[string]struct{ from, to string }{
		"running_release_revoked": {`"*.Example.com", `, ""},
		"port_range_moved":        {"# ports", "[app_ports]\nmin = 21000\nmax = 22000"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newFleetRig(t)
			hello := r.spec
			r.spec = strings.Replace(hello, "hello.example.com", "other.example.net", 1)
			first := r.deploySecretRelease(t, "fixture-first")
			if state := r.deploy(t, hello, "fixture-second"); state != ops.Succeeded {
				t.Fatalf("second deployment ended %s", state)
			}
			r.editPolicy(t, edit.from, edit.to)
			planned := r.call(t, "rollback", dispatch.RollbackArgs{App: "hello", ReleaseID: first.ID}).Data.(apps.RollbackPlan)
			if err := r.run(t, planned.PlanID, "fixture-rollback"); err != nil {
				t.Fatal(err)
			}
			if release := r.requireRelease(t, "hello", planned.PlanID); release.HostPort != fleetFirstPort {
				t.Errorf("host port = %d, want the retained %d", release.HostPort, fleetFirstPort)
			}
			if got := r.route(t, "hello"); !strings.HasPrefix(got, "other.example.net {") {
				t.Errorf("published route %q", got)
			}
		})
	}
}

func TestCommittedDriftStillRefusesAfterPolicyEdit(t *testing.T) {
	tamper := func(t *testing.T, r *fleetRig) {
		t.Helper()
		// #nosec G306 -- Fixture matches the published route mode.
		if err := os.WriteFile(filepath.Join(r.root, "current", "hello.caddy"), []byte("hello.example.com {\n\treverse_proxy 127.0.0.1:9999\n}\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	requireConflict := func(t *testing.T, kind plan.Kind, conflicts []plan.Diagnostic, field string) {
		t.Helper()
		if kind != plan.Conflict || !slices.Contains(conflicts, plan.Diagnostic{Code: plan.ArtifactDrift, Field: field}) {
			t.Fatalf("plan %s with conflicts %+v, want drift in %s", kind, conflicts, field)
		}
	}

	t.Run("other_route_before_plan", func(t *testing.T) {
		r := newFleetRig(t)
		r.deploySecretRelease(t, "fixture-hello")
		r.revokeHelloDomain(t)
		tamper(t, r)
		planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.otherSpec()}).Data.(dispatch.Planned)
		requireConflict(t, planned.Kind, planned.Conflicts, "caddy")
	})

	t.Run("other_route_before_apply", func(t *testing.T) {
		r := newFleetRig(t)
		r.deploySecretRelease(t, "fixture-hello")
		r.revokeHelloDomain(t)
		planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.otherSpec()}).Data.(dispatch.Planned)
		tamper(t, r)
		if err := r.run(t, planned.PlanID, "fixture-other"); !result.HasCode(err, result.Conflict) {
			t.Fatalf("apply over a drifted route = %v, want %s", err, result.Conflict)
		}
		if _, err := os.Stat(filepath.Join(r.root, "current", "other.caddy")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("other route published over drift: %v", err)
		}
	})

	for field, drift := range map[string]func(*target.App){
		"units": func(app *target.App) {
			(*app.QuadletUnits.Value)[0].Hash = "sha256:" + strings.Repeat("f", 64)
		},
		"host_port": func(app *target.App) { app.AllocatedHostPort = target.Known(fleetFirstPort + 1) },
	} {
		t.Run("own_"+field, func(t *testing.T) {
			r := newFleetRig(t)
			r.deploySecretRelease(t, "fixture-hello")
			r.editPolicy(t, "# ports", "[app_ports]\nmin = 21000\nmax = 22000")
			r.fleet.drift = drift
			planned := r.call(t, "config_set", dispatch.ConfigArgs{App: "hello", Edits: []apps.Edit{{Key: "environment.MODE", Value: "repaired", Action: "set"}}}).Data.(apps.ConfigPlan)
			requireConflict(t, planned.Kind, planned.Conflicts, field)
		})
	}
}
