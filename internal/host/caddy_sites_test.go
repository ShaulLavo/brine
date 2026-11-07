package host

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

// The lifecycle rows below are metadata fixtures. They do not qualify a process.
func seedHostGatewayConfig(t *testing.T, state *store.Store) store.DropGatewayConfig {
	t.Helper()
	config, err := store.NewDropGatewayConfig("sha256:"+strings.Repeat("d", 64), caddy.GatewayHead{Zone: "drops.example.net", ManagePort: 21990, ViewPort: 21991, TLS: caddy.DNS01Cloudflare})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	admission := store.DropAdmission{Requester: "deploy:" + strings.Repeat("a", 64), TargetHash: "sha256:" + strings.Repeat("b", 64), PolicyHash: "sha256:" + strings.Repeat("c", 64), GatewayRevision: config.Revision(), Now: now, Limits: store.DropLimits{Names: 1000, Plans: 1000, Uploads: 100, Live: 100, Grants: 100, Bytes: 1 << 30, Inodes: 100000}}
	p, err := drop.NewPlan(drop.Plan{Action: drop.GatewayEnable, Payload: drop.ActionPayload{Gateway: &drop.GatewayInput{Revision: config.Revision(), ConfigDigest: config.Digest()}}, ResourceClass: drop.GlobalGateway, GatewayRevision: config.Revision(), Requester: admission.Requester, PolicyHash: admission.PolicyHash, TargetHash: admission.TargetHash, Origin: drop.CLI, CreatedAt: now, ExpiresAt: now.Add(drop.PlanTTL)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = state.SaveDropPlan(t.Context(), p, admission.Limits); err != nil {
		t.Fatal(err)
	}
	op, _, err := state.CreateOperation(t.Context(), ops.Intent{Kind: ops.DropApply, SecretRef: p.ID}, admission.Requester, "gateway-config-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err = state.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if _, err = state.AdmitDropPlan(t.Context(), op.ID, admission); err != nil {
		t.Fatal(err)
	}
	if err = state.RecordDropGatewayConfig(t.Context(), op.ID, config); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"enabling", "enabled"} {
		if _, err = state.RecordDropGatewayHead(t.Context(), op.ID, "sha256:"+strings.Repeat("e", 64), phase); err != nil {
			t.Fatal(err)
		}
	}
	if err = state.CompleteTask(t.Context(), op.ID, ops.Failed, ops.TaskOutcome{Error: result.Conflict}); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestCommittedGatewaySurvivesActualAppFactsAndRemoval(t *testing.T) {
	r := newDeployRig(t)
	config := seedHostGatewayConfig(t, r.store)
	r.inventory.snapshot.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: 1, Files: []target.CaddyFile{{Name: caddy.GatewayFile, Hash: config.FileHash()}}})
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	facts, err := r.service.facts(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	requireHostGatewaySite(t, facts.Routing, config)
	removal, err := r.service.removalFacts(t.Context(), facts.Input.Desired)
	if err != nil {
		t.Fatal(err)
	}
	requireHostGatewaySite(t, removal.Routing, config)
}

func requireHostGatewaySite(t *testing.T, state caddy.State, config store.DropGatewayConfig) {
	t.Helper()
	site, present := state.Sites[caddy.GatewayFile]
	if !present {
		t.Fatal("genuine host caller omitted committed gateway")
	}
	raw, err := caddy.Render(site)
	if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != config.FileHash() || state.Files[caddy.GatewayFile] != config.FileHash() {
		t.Fatal("committed gateway bytes or file hash changed", err)
	}
}

func TestCommittedGatewayRefusesMissingOrChangedObservedFile(t *testing.T) {
	for _, hash := range []string{"", "sha256:" + strings.Repeat("f", 64)} {
		t.Run(hash, func(t *testing.T) { testHostGatewayDrift(t, hash) })
	}
}
func testHostGatewayDrift(t *testing.T, hash string) {
	t.Helper()
	r := newDeployRig(t)
	seedHostGatewayConfig(t, r.store)
	files := []target.CaddyFile{}
	if hash != "" {
		files = append(files, target.CaddyFile{Name: caddy.GatewayFile, Hash: hash})
	}
	r.inventory.snapshot.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: 1, Files: files})
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.service.facts(t.Context(), app); err == nil {
		t.Fatal("gateway drift entered actual deploy facts")
	}
	desired, err := policy.Normalize(app, r.policy.p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.service.removalFacts(t.Context(), desired); err == nil {
		t.Fatal("gateway drift entered actual removal facts")
	}
}
