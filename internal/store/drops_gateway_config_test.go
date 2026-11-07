//go:build linux

package store

import (
	"errors"
	"sync"
	"testing"

	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
)

func gatewayConfigFixture(t *testing.T) (dropFixture, ops.Operation, DropGatewayConfig) {
	t.Helper()
	f := newDropFixture(t)
	config, err := NewDropGatewayConfig(f.a.GatewayRevision, caddy.GatewayHead{Zone: "drops.example", ManagePort: 21990, ViewPort: 21991, TLS: caddy.DNS01Cloudflare})
	if err != nil {
		t.Fatal(err)
	}
	p := f.plan(t, drop.GatewayEnable, "", "", 0, drop.ActionPayload{Gateway: &drop.GatewayInput{Revision: config.Revision(), ConfigDigest: config.Digest()}})
	op := f.apply(t, p)
	if _, err = f.s.AdmitDropPlan(t.Context(), op.ID, f.a); err != nil {
		t.Fatal(err)
	}
	return f, op, config
}

func TestDropGatewayConfigExactIdentityAndRetention(t *testing.T) {
	f, op, config := gatewayConfigFixture(t)
	if _, err := f.s.ReadCommittedDropGatewayConfig(t.Context()); !errors.Is(err, ErrConflict) {
		t.Fatal("enabled head without complete config accepted", err)
	}
	if err := f.s.RecordDropGatewayConfig(t.Context(), op.ID, config); err != nil {
		t.Fatal(err)
	}
	read, err := f.s.ReadCommittedDropGatewayConfig(t.Context())
	if err != nil || read != config {
		t.Fatal("configuration roundtrip", read, err)
	}
	other, err := Open(f.s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	read, err = other.ReadDropGatewayConfig(t.Context(), config.Revision())
	if err != nil || read != config {
		t.Fatal("new connection lost config", err)
	}
	changed := config.Head()
	changed.ViewPort++
	replacement, err := NewDropGatewayConfig(config.Revision(), changed)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.RecordDropGatewayConfig(t.Context(), op.ID, replacement); !errors.Is(err, ErrConflict) {
		t.Fatal("changed config accepted", err)
	}
	for _, statement := range []string{"UPDATE drop_gateway_configs SET zone='other.example'", "DELETE FROM drop_gateway_configs", "INSERT OR REPLACE INTO drop_gateway_configs SELECT revision,config_digest,'other.example',manage_port,view_port,tls,file_hash,operation_id FROM drop_gateway_configs"} {
		if _, err = f.s.db.ExecContext(t.Context(), statement); err == nil {
			t.Fatal("immutable configuration changed", statement)
		}
	}
	if err = f.s.RecordDropGatewayConfig(t.Context(), op.ID, DropGatewayConfig{}); !errors.Is(err, ErrInvalid) {
		t.Fatal("zero config accepted", err)
	}
}

func TestDropGatewayConfigConcurrentReplayAndLifecycleFence(t *testing.T) {
	f, op, config := gatewayConfigFixture(t)
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range 8 {
		wg.Go(func() { results <- f.s.RecordDropGatewayConfig(t.Context(), op.ID, config) })
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal("idempotent replay", err)
		}
	}
	h, err := f.s.RecordDropGatewayHead(t.Context(), op.ID, dropHash("f"), "recovery_required")
	if err != nil || h.State != "recovery_required" {
		t.Fatal(err)
	}
	if _, err = f.s.ReadCommittedDropGatewayConfig(t.Context()); !errors.Is(err, ErrConflict) {
		t.Fatal("unknown lifecycle accepted", err)
	}
	if read, err := f.s.ReadDropGatewayConfig(t.Context(), config.Revision()); err != nil || read != config {
		t.Fatal("unknown state discarded recovery input", err)
	}
}

func TestDropGatewayConfigRejectsUnadmittedOrCrossedPlan(t *testing.T) {
	f, op, config := gatewayConfigFixture(t)
	if err := f.s.RecordDropGatewayConfig(t.Context(), "foreign-operation", config); err == nil {
		t.Fatal("unadmitted config accepted")
	}
	changed, _ := NewDropGatewayConfig(dropHash("a"), config.Head())
	if err := f.s.RecordDropGatewayConfig(t.Context(), op.ID, changed); !errors.Is(err, ErrConflict) {
		t.Fatal("crossed revision accepted", err)
	}
	p := f.plan(t, drop.GatewayEnable, "", "", 0, drop.ActionPayload{Gateway: &drop.GatewayInput{Revision: config.Revision(), ConfigDigest: dropHash("1")}})
	wrong := f.apply(t, p)
	if _, err := f.s.AdmitDropPlan(t.Context(), wrong.ID, f.a); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RecordDropGatewayConfig(t.Context(), wrong.ID, config); !errors.Is(err, ErrConflict) {
		t.Fatal("wrong reviewed digest accepted", err)
	}
}

func TestDropGatewayConfigRevisionCannotBeReboundByAnotherPlan(t *testing.T) {
	f, op, config := gatewayConfigFixture(t)
	if err := f.s.RecordDropGatewayConfig(t.Context(), op.ID, config); err != nil {
		t.Fatal(err)
	}
	head := config.Head()
	head.ViewPort++
	replacement, err := NewDropGatewayConfig(config.Revision(), head)
	if err != nil {
		t.Fatal(err)
	}
	p := f.plan(t, drop.GatewayEnable, "", "", 0, drop.ActionPayload{Gateway: &drop.GatewayInput{Revision: replacement.Revision(), ConfigDigest: replacement.Digest()}})
	other := f.apply(t, p)
	if _, err = f.s.AdmitDropPlan(t.Context(), other.ID, f.a); err != nil {
		t.Fatal(err)
	}
	if err = f.s.RecordDropGatewayConfig(t.Context(), other.ID, replacement); !errors.Is(err, ErrConflict) {
		t.Fatal("immutable revision rebound", err)
	}
	read, err := f.s.ReadDropGatewayConfig(t.Context(), config.Revision())
	if err != nil || read != config {
		t.Fatal("rebind attempt changed original", err)
	}
}

func TestDropGatewayConfigCorruptStoredIdentityRefuses(t *testing.T) {
	for _, field := range []string{"config_digest", "file_hash", "zone", "revision"} {
		t.Run(field, func(t *testing.T) { testCorruptGatewayIdentity(t, field) })
	}
}
func testCorruptGatewayIdentity(t *testing.T, field string) {
	t.Helper()
	f, op, config := gatewayConfigFixture(t)
	if err := f.s.RecordDropGatewayConfig(t.Context(), op.ID, config); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER drop_gateway_configs_identity"); err != nil {
		t.Fatal(err)
	}
	queries := map[string]string{"config_digest": "UPDATE drop_gateway_configs SET config_digest='sha256:bad'", "file_hash": "UPDATE drop_gateway_configs SET file_hash='sha256:bad'", "zone": "UPDATE drop_gateway_configs SET zone='other.example'", "revision": "UPDATE drop_gateway_configs SET revision='sha256:bad'"}
	if _, err := f.s.db.ExecContext(t.Context(), queries[field]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReadCommittedDropGatewayConfig(t.Context()); err == nil {
		t.Fatal("corrupt committed identity accepted")
	}
}

func TestDropGatewayConfigWriteDoesNotPublishOrAcknowledge(t *testing.T) {
	f, op, config := gatewayConfigFixture(t)
	before, err := f.s.ReadDropGatewayHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.RecordDropGatewayConfig(t.Context(), op.ID, config); err != nil {
		t.Fatal(err)
	}
	after, err := f.s.ReadDropGatewayHead(t.Context())
	if err != nil || before != after {
		t.Fatal("configuration write changed lifecycle or acknowledgement", err)
	}
	borrowed := config.Head()
	borrowed.ViewPort++
	read, err := f.s.ReadDropGatewayConfig(t.Context(), config.Revision())
	if err != nil || read != config || borrowed == read.Head() {
		t.Fatal("configuration did not retain independent typed input", err)
	}
}

func TestDropGatewayConfigTransitionalStatesRemainFenced(t *testing.T) {
	f, op, config := gatewayConfigFixture(t)
	if err := f.s.RecordDropGatewayConfig(t.Context(), op.ID, config); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"recovery_required", "enabling"} {
		if _, err := f.s.RecordDropGatewayHead(t.Context(), op.ID, dropHash("f"), state); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.ReadCommittedDropGatewayConfig(t.Context()); !errors.Is(err, ErrConflict) {
			t.Fatal("transitional head admitted", state, err)
		}
	}
	if _, err := f.s.RecordDropGatewayHead(t.Context(), op.ID, dropHash("f"), "enabled"); err != nil {
		t.Fatal(err)
	}
	head, err := f.s.ReadDropGatewayHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// This acknowledgement is metadata for disable-plan admission, not process I/O.
	if err = f.s.AcknowledgeDropGatewayHead(t.Context(), head.Generation, head.Digest, "fixture-boot"); err != nil {
		t.Fatal(err)
	}
	p := f.plan(t, drop.GatewayDisable, "", "", 0, drop.ActionPayload{Gateway: &drop.GatewayInput{Revision: config.Revision(), ConfigDigest: config.Digest()}})
	disable := f.apply(t, p)
	if _, err = f.s.AdmitDropPlan(t.Context(), disable.ID, f.a); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.RecordDropGatewayHead(t.Context(), disable.ID, dropHash("f"), "disabling"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.ReadCommittedDropGatewayConfig(t.Context()); !errors.Is(err, ErrConflict) {
		t.Fatal("disabling head admitted", err)
	}
	if _, err = f.s.RecordDropGatewayHead(t.Context(), disable.ID, dropHash("f"), "disabled"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.ReadCommittedDropGatewayConfig(t.Context()); !errors.Is(err, ErrNotFound) {
		t.Fatal("disabled routing returned", err)
	}
	if read, err := f.s.ReadDropGatewayConfig(t.Context(), config.Revision()); err != nil || read != config {
		t.Fatal("disabled config lost recovery identity", err)
	}
}
