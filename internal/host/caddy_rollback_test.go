package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/apply"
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
}

func (*adaptingCaddy) Validate(context.Context, string) error { return nil }
func (c *adaptingCaddy) Reload(context.Context) error {
	if c.reloading != nil {
		c.reloading()
	}
	return nil
}
func (c *adaptingCaddy) Adapt(_ context.Context, path string) ([]byte, error) {
	if c.adapted != nil {
		defer c.adapted()
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), candidateGeneration.FindString(filepath.Base(path)), "hello.caddy")) // #nosec G304 -- Fixture generation in a test directory.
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
			r := newDeployRig(t)
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "gen-0"), 0750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("gen-0", filepath.Join(root, "current")); err != nil {
				t.Fatal(err)
			}
			server := &adaptingCaddy{}
			manager, err := caddy.NewManager(root, server, server)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = manager.Close() })
			site := "respond ok"
			executor := r.runner.Executor.(Executor)
			executor.Engine.Routes = apply.GenerationRoutes{
				Manager: manager,
				Main: func(context.Context) ([]byte, error) {
					return []byte(":8080 {\n " + site + "\n}\nimport " + root + "/current/*.caddy\n"), nil
				},
				Site: func(d policy.Desired, port target.Port) (caddy.Site, error) {
					return caddy.NewSite(App(d), r.policy.p, spec.Port(port)) // #nosec G115 -- The planner allocated this port from the policy's 16-bit range.
				},
			}
			executor.Engine.Health = failingRoute{during: func() {
				if tc.main != "" {
					site = tc.main
				}
				if tc.validating != "" {
					server.adapted = func() { site = tc.validating }
				}
				if tc.reloading != "" {
					server.reloading = func() { site = tc.reloading }
				}
				if tc.drift == "" {
					return
				}
				if err := os.WriteFile(filepath.Join(root, tc.drift, "hello.caddy"), []byte("changed"), 0600); err != nil {
					t.Error(err)
				}
			}}
			r.runner.Executor = executor
			r.deploySecretRelease(t, "fixture-first")

			if tc.before != "" {
				site = tc.before
			}
			r.spec += "[health]\npath = \"/bad\"\n"
			planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
			accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-second"}).Data.(jobs.Accepted)
			if err := r.runner.Run(t.Context(), accepted.OperationID); err == nil {
				t.Fatal("unhealthy release committed")
			}
			status := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status)
			unit, err := systemd.ParseUnit("hello.service")
			if err != nil {
				t.Fatal(err)
			}
			active, err := executor.Engine.Systemd.IsActive(t.Context(), unit)
			if err != nil {
				t.Fatal(err)
			}
			current, err := os.Readlink(filepath.Join(root, "current"))
			if err != nil {
				t.Fatal(err)
			}
			if status.Operation.State != tc.state || current != tc.current || active != (tc.state == ops.RolledBack) {
				t.Fatalf("state %s, current %s, app active %v; want %s on %s", status.Operation.State, current, active, tc.state, tc.current)
			}
		})
	}
}
