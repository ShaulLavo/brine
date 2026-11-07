//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"fmt"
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
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

func seedUnrelatedMissingGatewayRelease(t *testing.T, r *deployRig) {
	t.Helper()
	app, err := spec.Parse([]byte(strings.ReplaceAll(r.spec, "hello", "other")))
	if err != nil {
		t.Fatal(err)
	}
	facts, err := r.service.facts(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Build(facts.Input)
	if err != nil || p.Kind != plan.Create {
		t.Fatal(p, err)
	}
	if _, err = r.store.SavePlan(t.Context(), p, facts.Input.Desired); err != nil {
		t.Fatal(err)
	}
	if p.HostPort > 65535 {
		t.Fatal("plan host port is outside the routing range", p.HostPort)
		return
	}
	site, err := caddy.CommittedSite(facts.Input.Desired, spec.Port(p.HostPort))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := caddy.Render(site)
	if err != nil {
		t.Fatal(err)
	}
	// A committed second release with a missing file is deliberate on-disk drift.
	release := store.Release{ID: "review-other-release", PlanID: p.Hash, Image: p.Image, HostPort: p.HostPort, Secrets: p.Secrets, Units: []target.Unit{{Name: "other.container", Hash: "sha256:" + strings.Repeat("a", 64)}}, CaddyFile: target.CaddyFile{Name: "other.caddy", Hash: fmt.Sprintf("sha256:%x", sha256.Sum256(raw))}, CaddyGeneration: 2}
	if err = r.store.CommitRelease(t.Context(), "other", release); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayArchiveWithdrawalRejectsUnrelatedMissingRoute(t *testing.T) {
	r := newDeployRig(t)
	planned := r.call(t, "plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	accepted := r.call(t, "apply", dispatch.ApplyArgs{PlanID: planned.PlanID, IdempotencyKey: "review-app"}).Data.(jobs.Accepted)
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
	config := seedHostGatewayConfig(t, r.store)
	manager, adapter, main := hostGatewayManager(t, config, 2)
	if release.HostPort > 65535 {
		t.Fatal("release host port is outside the routing range", release.HostPort)
		return
	}
	site, err := caddy.CommittedSite(desired, spec.Port(release.HostPort))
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
	r.service.Inventory = gatewayHostInventory{base: r.inventory, manager: manager}
	seedUnrelatedMissingGatewayRelease(t, r)
	generation, err := r.store.Generation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := archive.Plan{Generation: generation, Candidate: archive.Candidate{App: "hello", ReleaseID: release.ID}}
	before, err := (archiveHost{service: r.service}).archiveRouteState(t.Context(), p)
	if err != nil {
		assertMissingRouteDidNotReload(t, manager, adapter, release.CaddyFile.Hash)
		return
	}
	routes := apply.GenerationRoutes{Manager: manager, Main: func(context.Context) ([]byte, error) { return main, nil }}
	outcome, err := routes.Withdraw(t.Context(), before, "hello")
	if err == nil && outcome.Outcome == caddy.Applied {
		t.Fatal("archive withdrawal accepted missing unrelated committed other.caddy; candidate reloaded")
	}
	assertMissingRouteDidNotReload(t, manager, adapter, release.CaddyFile.Hash)
}

func assertMissingRouteDidNotReload(t *testing.T, manager *caddy.Manager, adapter *gatewayHostCaddy, hash string) {
	t.Helper()
	observed, err := manager.Observe()
	if err != nil || observed.Generation != 2 || observed.Files["hello.caddy"] != hash || observed.Files["other.caddy"] != "" || adapter.reloads != 0 || adapter.validations != 0 {
		t.Fatal("drift refusal changed routing", observed, err, adapter.reloads, adapter.validations)
	}
}
