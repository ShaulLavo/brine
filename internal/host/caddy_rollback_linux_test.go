//go:build linux

package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

var candidateGeneration = regexp.MustCompile(`gen-[0-9]+`)

// adaptingCaddy accepts every candidate and adapts the app file of the
// candidate's generation, as Caddy would.
type adaptingCaddy struct{}

func (adaptingCaddy) Validate(context.Context, string) error { return nil }
func (adaptingCaddy) Reload(context.Context) error           { return nil }
func (adaptingCaddy) Adapt(_ context.Context, path string) ([]byte, error) {
	generation := candidateGeneration.FindString(filepath.Base(path))
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), generation, "hello.caddy")) // #nosec G304 -- Fixture generation in a test directory.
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

// failingRoute runs failed as the /bad release fails its routed check.
type failingRoute struct{ failed func() }

func (h failingRoute) Check(_ context.Context, d policy.Desired, _ target.Port, routed bool) error {
	if !routed || d.Health.Path != "/bad" {
		return nil
	}
	h.failed()
	return errors.New("routed health failed")
}

// udpFixtureRoutes copies what the Caddy manager published into the files that
// the UDP fixture's inventory reads.
type udpFixtureRoutes struct {
	apply.GenerationRoutes
	h    *udpRuntime
	root string
}

func (r udpFixtureRoutes) Publish(ctx context.Context, before caddy.State, p plan.Plan, d policy.Desired) (caddy.Result, error) {
	published, err := r.GenerationRoutes.Publish(ctx, before, p, d)
	return published, errors.Join(err, r.sync())
}

func (r udpFixtureRoutes) Restore(ctx context.Context, installed, previous caddy.State) error {
	return errors.Join(r.GenerationRoutes.Restore(ctx, installed, previous), r.sync())
}

func (r udpFixtureRoutes) sync() error {
	route, err := os.ReadFile(filepath.Join(r.root, "current", "hello.caddy"))
	if err != nil {
		return err
	}
	current, err := os.Readlink(filepath.Join(r.root, "current"))
	if err != nil {
		return err
	}
	if _, err = fmt.Sscanf(current, "gen-%d", &r.h.routeGen); err != nil {
		return err
	}
	r.h.route = route
	r.h.sync()
	return nil
}

// A failed deployment stops the new release before it restores the route, so a
// refused restore leaves the app down.
func TestFailedDeployRestoresTheRouteAfterCaddyfileEdits(t *testing.T) {
	const never, before, during = "unedited", "edited before the deployment", "edited during the deployment"
	for _, moment := range []string{never, before, during} {
		for _, udp := range []bool{false, true} {
			name := moment
			if udp {
				name += " with UDP"
			}
			t.Run(name, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "routes")
				if err := errors.Join(os.MkdirAll(filepath.Join(root, "gen-0"), 0750), os.Symlink("gen-0", filepath.Join(root, "current"))); err != nil {
					t.Fatal(err)
				}
				manager, err := caddy.NewManager(root, adaptingCaddy{}, adaptingCaddy{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = manager.Close() })
				site := "respond ok"
				edit := func() { site = "respond hello" }
				var r *deployRig
				routes := apply.GenerationRoutes{
					Manager: manager,
					Main: func(context.Context) ([]byte, error) {
						return []byte(":8080 {\n " + site + "\n}\nimport " + root + "/current/*.caddy\n"), nil
					},
					Site: func(d policy.Desired, port target.Port) (caddy.Site, error) {
						return caddy.NewSite(App(d), r.policy.p, spec.Port(port)) // #nosec G115 -- The planner allocated this port from the policy's 16-bit range.
					},
				}
				var engineRoutes apply.Routes = routes
				if udp {
					h := newUDPRuntime(t)
					r, engineRoutes = h.deployRig, udpFixtureRoutes{routes, h, root}
				} else {
					r = newDeployRig(t)
				}
				executor := r.runner.Executor.(Executor)
				executor.Engine.Routes = engineRoutes
				executor.Engine.Health = failingRoute{failed: func() {
					if moment == during {
						edit()
					}
				}}
				r.runner.Executor = executor
				healthy := r.spec
				first := r.deploySecretRelease(t, "fixture-first")
				if moment == before {
					edit()
				}

				planned := r.call(t, "plan", dispatch.PlanArgs{Spec: healthy + "\n[health]\npath = \"/bad\"\n"}).Data.(dispatch.Planned)
				accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "fixture-second"}).Data.(jobs.Accepted)
				runErr := r.runner.Run(t.Context(), accepted.OperationID)
				state := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status).Operation.State
				unit, err := systemd.ParseUnit("hello.service")
				if err != nil {
					t.Fatal(err)
				}
				active, err := executor.Engine.Systemd.IsActive(t.Context(), unit)
				if err != nil {
					t.Fatal(err)
				}
				current, err := os.Readlink(filepath.Join(root, "current"))
				if err != nil || state != ops.RolledBack || !active || current != "gen-1" {
					t.Fatalf("deployment ended %s on %s, app active %v: %v", state, current, active, errors.Join(runErr, err))
				}
				if head, err := r.store.CurrentRelease(t.Context(), "hello"); err != nil || head.ID != first.ID {
					t.Fatal("release head moved", head.ID, err)
				}
				r.spec = healthy + "\n[health]\npath = \"/next\"\n"
				r.deploySecretRelease(t, "fixture-next")
			})
		}
	}
}
