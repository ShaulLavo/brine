package host

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/result"
)

const editedSite = "respond later"

var errReloadRefused = errors.New("reload refused")

// drift is one operator edit. repair restores the approved bytes.
func (r *routeRig) drift(t *testing.T, file string) (edit, repair func()) {
	t.Helper()
	if file == "main" {
		approved := r.site
		return func() { r.site = editedSite }, func() { r.site = approved }
	}
	path := filepath.Join(r.root, file)
	var approved []byte
	return func() {
			raw, err := os.ReadFile(path) // #nosec G304 -- Fixture file in a test directory.
			if err != nil {
				t.Error(err)
			}
			if string(raw) == "changed" {
				return
			}
			approved = raw
			if err = os.WriteFile(path, []byte("changed"), 0600); err != nil {
				t.Error(err)
			}
		}, func() {
			if err := os.WriteFile(path, approved, 0600); err != nil {
				t.Fatal(err)
			}
		}
}

func TestResolveRestoresTheRouteOnceTheFilesAreRestored(t *testing.T) {
	const (
		publishReload = "while the new route reloads"
		failedReload  = "while the new route fails to reload"
		healthCheck   = "during the health check"
		restoreCheck  = "while the restore is validated"
		restoreReload = "while the restore reloads"
	)
	for _, tc := range []struct {
		moment, file string
		first        bool
		// healthy keeps the app running until resolve starts to roll back.
		healthy bool
	}{
		{moment: publishReload, file: "main", healthy: true},
		{moment: publishReload, file: "gen-2/hello.caddy", healthy: true},
		{moment: publishReload, file: "main", first: true, healthy: true},
		{moment: failedReload, file: "main", healthy: true},
		{moment: healthCheck, file: "main"},
		{moment: healthCheck, file: "gen-1/hello.caddy"},
		{moment: healthCheck, file: "gen-2/hello.caddy"},
		{moment: healthCheck, file: "candidate-gen-2.caddy"},
		{moment: restoreCheck, file: "main"},
		{moment: restoreReload, file: "main"},
		{moment: restoreReload, file: "gen-1/hello.caddy"},
	} {
		name := tc.file + " " + tc.moment
		if tc.first {
			name += ", first deployment"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRouteRig(t)
			want := "gen-0"
			if !tc.first {
				r.deploySecretRelease(t, "fixture-first")
				want = "gen-1"
			}
			good := r.spec
			edit, repair := r.drift(t, tc.file)
			switch tc.moment {
			case publishReload:
				r.caddy.reloading = edit
			case failedReload:
				r.caddy.reloading = edit
				r.caddy.failures = []error{errReloadRefused}
			default:
				r.engine.Health = failingRoute{during: func() {
					switch tc.moment {
					case healthCheck:
						edit()
					case restoreCheck:
						r.caddy.adapted = edit
					case restoreReload:
						r.caddy.reloading = edit
					}
				}}
				r.useEngine(r.engine)
			}
			r.spec += "[health]\npath = \"/bad\"\n"
			op := r.deploy(t, "fixture-second")
			r.spec = good
			r.caddy.adapted, r.caddy.reloading = nil, nil
			if op.State != ops.RecoveryRequired || r.active(t) != tc.healthy || r.review(t) != result.Conflict {
				t.Fatalf("edited deployment ended %s, app active %v, review %q", op.State, r.active(t), r.review(t))
			}

			reloads, starts := r.caddy.reloads, r.starts
			r.reopen(t)
			op = r.resolve(t, op)
			if op.State != ops.RecoveryRequired || r.active(t) != tc.healthy || r.caddy.reloads != reloads || r.starts != starts {
				t.Fatalf("resolve with edited files ended %s, app active %v, %d reloads, %d starts", op.State, r.active(t), r.caddy.reloads-reloads, r.starts-starts)
			}

			repair()
			r.reopen(t)
			op = r.resolve(t, op)
			if op.State != ops.RolledBack || r.current(t) != want || r.active(t) == tc.first || r.review(t) != "" {
				t.Fatalf("resolve ended %s on %s, app active %v, review %q", op.State, r.current(t), r.active(t), r.review(t))
			}
			restarted := 1
			if tc.first {
				restarted = 0
			}
			if r.caddy.reloads != reloads+1 || r.starts != starts+restarted {
				t.Fatalf("resolve ran %d reloads and %d starts", r.caddy.reloads-reloads, r.starts-starts)
			}
			r.reopen(t)
			r.spec += "[health]\npath = \"/next\"\n"
			if op = r.deploy(t, "fixture-next"); op.State != ops.Succeeded {
				t.Fatal("next deployment ended", op.State)
			}
		})
	}
}

// Nothing was reloaded, so the deployment rolls back by itself.
func TestPublicationRefusedBeforeTheReloadRollsBack(t *testing.T) {
	r := newRouteRig(t)
	r.deploySecretRelease(t, "fixture-first")
	reloads := r.caddy.reloads
	edit, _ := r.drift(t, "main")
	r.caddy.adapted = edit
	r.spec += "[health]\npath = \"/second\"\n"
	op := r.deploy(t, "fixture-second")
	if op.State != ops.RolledBack || r.current(t) != "gen-1" || !r.active(t) || r.caddy.reloads != reloads || r.review(t) != "" {
		t.Fatalf("refused publication ended %s on %s, app active %v, %d reloads, review %q", op.State, r.current(t), r.active(t), r.caddy.reloads-reloads, r.review(t))
	}
	if op = r.deploy(t, "fixture-again"); op.State != ops.Succeeded {
		t.Fatal("next deployment ended", op.State)
	}
}

// removable turns the deployed app into one whose removal reads and changes a
// host fixture, with routes from the real manager.
func (r *routeRig) removable(t *testing.T) *removalHost {
	t.Helper()
	snap, err := r.service.Inventory.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := &removalHost{deployRig: r.deployRig, path: filepath.Join(t.TempDir(), "remove-fixture.json")}
	if err = h.write(removalDisk{Snapshot: snap, Active: true, RouteReloaded: true}, ""); err != nil {
		t.Fatal(err)
	}
	attachRemovalHost(r.deployRig, h)
	r.engine = r.runner.Executor.(Executor).Engine
	r.observe(routeInventory{Inventory: h, root: r.root})
	r.reopen(t)
	return h
}

func (r *routeRig) remove(t *testing.T, key string) ops.Operation {
	t.Helper()
	planned := r.call(t, "lifecycle", dispatch.LifecycleArgs{App: "hello", Action: plan.RemoveApp}).Data.(apps.ConfigPlan)
	return r.finish(t, r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: key}).Data.(jobs.Accepted))
}

func TestRefusedWithdrawalLeavesTheAppInPlace(t *testing.T) {
	r := newRouteRig(t)
	r.deploySecretRelease(t, "fixture-first")
	h := r.removable(t)
	reloads := r.caddy.reloads
	edit, _ := r.drift(t, "main")
	r.caddy.adapted = edit
	op := r.remove(t, "fixture-remove")
	disk, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	if op.State != ops.Failed || r.current(t) != "gen-1" || !disk.Active || r.caddy.reloads != reloads || r.review(t) != "" {
		t.Fatalf("refused removal ended %s on %s, app active %v, %d reloads, review %q", op.State, r.current(t), disk.Active, r.caddy.reloads-reloads, r.review(t))
	}
	// The edit stays. The next removal validates it.
	r.caddy.adapted = nil
	if op = r.remove(t, "fixture-again"); op.State != ops.Succeeded || r.review(t) != "" {
		t.Fatalf("next removal ended %s, review %q", op.State, r.review(t))
	}
}

func TestResolveFinishesARemovalAfterEdits(t *testing.T) {
	for _, tc := range []struct {
		name string
		// failure is the result of the withdrawal's own reload.
		failure error
	}{
		{name: "failed reload", failure: errReloadRefused},
		{name: "unknown reload", failure: &localexec.Error{Kind: localexec.Timeout}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRouteRig(t)
			r.deploySecretRelease(t, "fixture-first")
			h := r.removable(t)
			edit, repair := r.drift(t, "main")
			r.caddy.reloading, r.caddy.failures = edit, []error{tc.failure}
			op := r.remove(t, "fixture-remove")
			if op.State != ops.RecoveryRequired || r.review(t) != result.Conflict {
				t.Fatalf("edited removal ended %s, review %q", op.State, r.review(t))
			}
			repair()

			// Another edit refuses the resolution too, and leaves the next one possible.
			r.caddy.reloading, r.caddy.adapted = nil, edit
			reloads := r.caddy.reloads
			r.reopen(t)
			op = r.resolve(t, op)
			disk, err := h.read()
			if err != nil || op.State != ops.RecoveryRequired || !disk.Active || r.caddy.reloads != reloads {
				t.Fatalf("resolve during an edit ended %s, app active %v, %d reloads: %v", op.State, disk.Active, r.caddy.reloads-reloads, err)
			}
			repair()
			r.caddy.adapted = nil
			r.reopen(t)
			op = r.resolve(t, op)
			disk, err = h.read()
			if err != nil || op.State != ops.Succeeded || disk.Active || r.caddy.reloads != reloads+1 || r.review(t) != "" {
				t.Fatalf("resolve ended %s, app active %v, %d reloads, review %q: %v", op.State, disk.Active, r.caddy.reloads-reloads, r.review(t), err)
			}
		})
	}
}
