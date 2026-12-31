package host

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

var candidateGeneration = regexp.MustCompile(`gen-[0-9]+`)

// adaptingCaddy accepts every candidate and adapts the app file that the
// candidate's generation holds, as Caddy would.
type adaptingCaddy struct {
	// adapted and reloading run at the end of a validation and during a reload.
	adapted, reloading func()
	// failures are the results of the next reloads. Later ones succeed.
	failures []error
	reloads  int
}

func (*adaptingCaddy) Validate(context.Context, string) error { return nil }
func (c *adaptingCaddy) Reload(context.Context) error {
	c.reloads++
	if c.reloading != nil {
		c.reloading()
	}
	if len(c.failures) == 0 {
		return nil
	}
	err := c.failures[0]
	c.failures = c.failures[1:]
	return err
}
func (c *adaptingCaddy) Adapt(_ context.Context, path string) ([]byte, error) {
	if c.adapted != nil {
		defer c.adapted()
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), candidateGeneration.FindString(filepath.Base(path)), "hello.caddy")) // #nosec G304 -- Fixture generation in a test directory.
	if errors.Is(err, os.ErrNotExist) {
		return []byte(`{"apps":{"http":{"servers":{"srv0":{"routes":[]}}}}}`), nil
	}
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(raw), "\n")
	header := func(name, value string) any {
		return map[string]any{"handler": "headers", "response": map[string]any{"set": map[string]any{name: []string{value}}}}
	}
	proxy := map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]any{"dial": strings.TrimPrefix(lines[1], "\treverse_proxy ")}}}
	handlers := []any{header("X-Content-Type-Options", "nosniff"), header("Referrer-Policy", "no-referrer"), proxy}
	route := map[string]any{
		"match":    []any{map[string]any{"host": strings.Split(strings.TrimSuffix(lines[0], " {"), ", ")}},
		"terminal": true,
		"handle":   []any{map[string]any{"handler": "subroute", "routes": []any{map[string]any{"handle": handlers}}}},
	}
	servers := map[string]any{"srv0": map[string]any{"routes": []any{route}}}
	return json.Marshal(map[string]any{"apps": map[string]any{"http": map[string]any{"servers": servers}}})
}

// failingRoute runs during, then fails, the routed check of a /bad release.
type failingRoute struct{ during func() }

func (h failingRoute) Check(_ context.Context, d policy.Desired, _ target.Port, routed bool) error {
	if !routed || d.Health.Path != "/bad" {
		return nil
	}
	h.during()
	return errors.New("routed health failed")
}

// routeRig publishes with the real Caddy manager into a test directory. Its
// inventory reports the routes that are on disk and the installed unit.
type routeRig struct {
	*deployRig
	root string
	// site is the main Caddyfile's own site, which operators edit.
	site    string
	caddy   *adaptingCaddy
	manager *caddy.Manager
	engine  apply.Executor
	starts  int
}

type routeInventory struct {
	dispatch.Inventory
	root string
	// units is nil when the inner inventory already reports the installed unit.
	units *fakeUnits
}

func (i routeInventory) Collect(ctx context.Context) (target.Snapshot, error) {
	snap, err := i.Inventory.Collect(ctx)
	if err != nil {
		return snap, err
	}
	current, err := os.Readlink(filepath.Join(i.root, "current"))
	if err != nil {
		return snap, err
	}
	generation, err := strconv.ParseUint(strings.TrimPrefix(current, "gen-"), 10, 64)
	if err != nil {
		return snap, err
	}
	files, live := []target.CaddyFile{}, []target.LiveCaddyFile{}
	raw, err := os.ReadFile(filepath.Join(i.root, current, "hello.caddy")) // #nosec G304 -- Fixture generation in a test directory.
	if err == nil {
		files = append(files, target.CaddyFile{Name: "hello.caddy", Hash: fmt.Sprintf("sha256:%x", sha256.Sum256(raw))})
		live = append(live, target.LiveCaddyFile{Name: "hello.caddy", App: "hello", Domains: target.Known([]string{"hello.example.com"})})
	}
	snap.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: generation, Files: files})
	snap.LiveCaddyFiles = target.Known(live)
	if i.units != nil && i.units.hash != "" {
		app := target.App{Name: "hello"}
		if snap.Apps.Value != nil && len(*snap.Apps.Value) != 0 {
			app = (*snap.Apps.Value)[0]
		}
		app.QuadletUnits = target.Known([]target.Unit{{Name: "hello.container", Hash: i.units.hash}})
		snap.Apps = target.Known([]target.App{app})
	}
	return snap, nil
}

func newRouteRig(t *testing.T) *routeRig {
	t.Helper()
	r := &routeRig{deployRig: newDeployRig(t), root: t.TempDir(), site: "respond ok", caddy: &adaptingCaddy{}}
	if err := errors.Join(os.Mkdir(filepath.Join(r.root, "gen-0"), 0750), os.Symlink("gen-0", filepath.Join(r.root, "current"))); err != nil {
		t.Fatal(err)
	}
	r.engine = r.runner.Executor.(Executor).Engine
	manager := r.engine.Systemd.(*systemd.Fake)
	start := manager.StartFunc
	manager.StartFunc = func(ctx context.Context, unit systemd.Unit) error { r.starts++; return start(ctx, unit) }
	r.engine.Health = failingRoute{during: func() {}}
	r.observe(routeInventory{Inventory: r.inventory, root: r.root, units: r.units})
	r.reopen(t)
	return r
}

func (r *routeRig) observe(inventory dispatch.Inventory) {
	r.service.Inventory = inventory
	r.server.Planner = r.service
	r.server.Config = apps.Service{Store: r.store, Inventory: r.service.Inventory, LoadPolicy: r.policy.Load}
}

// reopen gives the next operation its own manager, as every worker process has.
func (r *routeRig) reopen(t *testing.T) {
	t.Helper()
	if r.manager != nil {
		_ = r.manager.Close()
	}
	var err error
	r.manager, err = caddy.NewManager(r.root, r.caddy, r.caddy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.manager.Close() })
	r.engine.Routes = apply.GenerationRoutes{
		Manager: r.manager,
		Main: func(context.Context) ([]byte, error) {
			return []byte(":8080 {\n " + r.site + "\n}\nimport " + r.root + "/current/*.caddy\n"), nil
		},
		Site: func(d policy.Desired, port target.Port) (caddy.Site, error) {
			return caddy.NewSite(App(d), r.policy.p, spec.Port(port)) // #nosec G115 -- The planner allocated this port from the policy's 16-bit range.
		},
	}
	r.useEngine(r.engine)
}

func (r *routeRig) current(t *testing.T) string {
	t.Helper()
	current, err := os.Readlink(filepath.Join(r.root, "current"))
	if err != nil {
		t.Fatal(err)
	}
	return current
}

func (r *routeRig) active(t *testing.T) bool {
	t.Helper()
	unit, err := systemd.ParseUnit("hello.service")
	if err != nil {
		t.Fatal(err)
	}
	active, err := r.engine.Systemd.IsActive(t.Context(), unit)
	if err != nil {
		t.Fatal(err)
	}
	return active
}

// deploy plans and applies the current spec and returns the final receipt.
func (r *routeRig) deploy(t *testing.T, key string) ops.Operation {
	t.Helper()
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	return r.finish(t, r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: key}).Data.(jobs.Accepted))
}

func TestFailedDeployRestoresRouteAgainstCurrentCaddyfile(t *testing.T) {
	const restored, refused = "gen-1", "gen-2"
	for _, tc := range []struct {
		name         string
		before, main string
		validating   string
		reloading    string
		drift        string
		state        ops.State
		current      string
	}{
		{name: "unchanged", state: ops.RolledBack, current: restored},
		{name: "edited before the deploy", before: "respond hello", state: ops.RolledBack, current: restored},
		{name: "edited during the deploy", before: "respond hello", main: "respond later", state: ops.RecoveryRequired, current: refused},
		{name: "edited while the restore is validated", before: "respond hello", validating: "respond later", state: ops.RecoveryRequired, current: refused},
		{name: "edited while the restore reloads", before: "respond hello", reloading: "respond later", state: ops.RecoveryRequired, current: restored},
		{name: "restored generation drift", before: "respond hello", drift: "gen-1", state: ops.RecoveryRequired, current: refused},
		{name: "installed generation drift", before: "respond hello", drift: "gen-2", state: ops.RecoveryRequired, current: refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRouteRig(t)
			root, server := r.root, r.caddy
			r.engine.Health = failingRoute{during: func() {
				if tc.main != "" {
					r.site = tc.main
				}
				if tc.validating != "" {
					server.adapted = func() { r.site = tc.validating }
				}
				if tc.reloading != "" {
					server.reloading = func() { r.site = tc.reloading }
				}
				if tc.drift == "" {
					return
				}
				if err := os.WriteFile(filepath.Join(root, tc.drift, "hello.caddy"), []byte("changed"), 0600); err != nil {
					t.Error(err)
				}
			}}
			r.useEngine(r.engine)
			r.deploySecretRelease(t, "fixture-first")

			if tc.before != "" {
				r.site = tc.before
			}
			r.spec += "[health]\npath = \"/bad\"\n"
			op, current, active := r.deploy(t, "fixture-second"), r.current(t), r.active(t)
			if op.State != tc.state || current != tc.current || active != (tc.state == ops.RolledBack) {
				t.Fatalf("state %s, current %s, app active %v; want %s on %s", op.State, current, active, tc.state, tc.current)
			}
		})
	}
}
