//go:build linux

package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

type dropFixture struct {
	s  *Store
	a  DropAdmission
	c  DropCapacity
	ns drop.Namespace
}

func newDropFixture(t *testing.T) dropFixture {
	t.Helper()
	s := openTest(t)
	ns, err := drop.NewNamespace("drops.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := dropFixture{s: s, ns: ns, a: DropAdmission{Requester: "deploy:" + strings.Repeat("a", 64), TargetHash: dropHash("b"), PolicyHash: dropHash("c"), GatewayRevision: dropHash("d"), Now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC), Limits: DropLimits{Names: 1000, Plans: 1000, Uploads: 300, Live: 300, Grants: 100, Bytes: 1 << 40, Inodes: 10000000}}, c: DropCapacity{Filesystem: dropHash("f"), AvailableBytes: 1 << 42, AvailableInodes: 100000000, ReserveBytes: 1 << 30, ReserveInodes: 1000}}
	p := f.plan(t, drop.GatewayEnable, "", "", 0, drop.ActionPayload{Gateway: &drop.GatewayInput{Revision: f.a.GatewayRevision, ConfigDigest: dropHash("e")}})
	op := f.apply(t, p)
	if _, err = s.AdmitDropPlan(t.Context(), op.ID, f.a); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"enabling", "enabled"} {
		h, e := s.RecordDropGatewayHead(t.Context(), op.ID, dropHash("e"), state)
		if e != nil {
			t.Fatal(e)
		}
		if e = s.AcknowledgeDropGatewayHead(t.Context(), h.Generation, h.Digest, "synthetic-boot"); e != nil {
			t.Fatal(e)
		}
	}
	// These are pre-created local metadata records, not a gateway executor run.
	return f
}

func dropHash(ch string) string { return "sha256:" + strings.Repeat(ch, 64) }

func (f dropFixture) plan(t *testing.T, action drop.Action, name drop.Name, id drop.IncarnationID, version uint64, payload drop.ActionPayload) drop.Plan {
	t.Helper()
	class, err := action.ResourceClass()
	if err != nil {
		t.Fatal(err)
	}
	p := drop.Plan{Action: action, Name: name, Incarnation: id, StateVersion: version, Payload: payload, ResourceClass: class, Requester: f.a.Requester, PolicyHash: f.a.PolicyHash, TargetHash: f.a.TargetHash, GatewayRevision: f.a.GatewayRevision, Origin: drop.CLI, CreatedAt: f.a.Now, ExpiresAt: f.a.Now.Add(drop.PlanTTL)}
	if action == drop.Create {
		p.TreeDigest = dropHash("1")
	}
	p, err = drop.NewPlan(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.SaveDropPlan(t.Context(), p, f.a.Limits); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f dropFixture) apply(t *testing.T, p drop.Plan) ops.Operation {
	t.Helper()
	op, _, err := f.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.DropApply, SecretRef: p.ID}, f.a.Requester, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	return op
}

func (f dropFixture) input() DropUploadInput {
	return DropUploadInput{Requester: f.a.Requester, TargetHash: f.a.TargetHash, PolicyHash: f.a.PolicyHash, GatewayRevision: f.a.GatewayRevision, Zone: f.ns.Zone(), Format: "file", InputBytes: 1, InputSHA256: dropHash("1"), TokenSHA256: dropHash("2"), CreatedAt: f.a.Now, ExpiresAt: f.a.Now.Add(drop.PlanTTL)}
}

func (f dropFixture) uploadOperation(t *testing.T, name, key string) ops.Operation {
	t.Helper()
	in := f.input()
	in.Name = name
	id, err := f.s.SaveDropUploadInput(t.Context(), in, f.a.Limits)
	if err != nil {
		t.Fatal(err)
	}
	op, _, err := f.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.DropUploadPrepare, SecretRef: id}, f.a.Requester, key)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	return op
}

func (f dropFixture) preparation(t *testing.T, op ops.Operation) DropPreparation {
	t.Helper()
	u, err := f.s.AdmitDropUpload(t.Context(), op.ID, f.a, f.c)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.CommitDropUploadLength(t.Context(), op.ID, u.Version, 0, 1); err != nil {
		t.Fatal(err)
	}
	id, err := drop.NewIncarnation(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return DropPreparation{UploadID: drop.UploadID(op.ID), Incarnation: id, SealDigest: dropHash("3"), TreeDigest: dropHash("1"), ExpandedBytes: 1, Files: 1, CreatedAt: f.a.Now, TTL: 24 * time.Hour}
}

func (f dropFixture) prepared(t *testing.T, name, key string) DropPreparation {
	t.Helper()
	op := f.uploadOperation(t, name, key)
	p := f.preparation(t, op)
	p, err := f.s.RecordDropPreparation(t.Context(), op.ID, 2, p, f.a, f.ns)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// seedLiveDrop is explicitly a database-state fixture. U5 has no successful
// preparation transport receipt or host executor and cannot run create.
func seedLiveDrop(t *testing.T, f dropFixture, p DropPreparation) {
	t.Helper()
	_, err := f.s.db.ExecContext(t.Context(), "UPDATE drop_incarnations SET state='live',state_version=state_version+1 WHERE id=?", p.Incarnation)
	if err != nil {
		t.Fatal(err)
	}
}

func TestDropConcurrentCustomNameAllocation(t *testing.T) {
	f := newDropFixture(t)
	second, err := Open(f.s.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.Close() })
	other := f
	other.s = second
	firstOp, secondOp := f.uploadOperation(t, "chosen", "first"), other.uploadOperation(t, "chosen", "second")
	firstP, secondP := f.preparation(t, firstOp), other.preparation(t, secondOp)
	results := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	run := func(f dropFixture, op ops.Operation, p DropPreparation) {
		defer wg.Done()
		_, e := f.s.RecordDropPreparation(t.Context(), op.ID, 2, p, f.a, f.ns)
		results <- e
	}
	go run(f, firstOp, firstP)
	go run(other, secondOp, secondP)
	wg.Wait()
	close(results)
	wins := 0
	for e := range results {
		if e == nil {
			wins++
		} else if !errors.Is(e, drop.ErrNameUsed) {
			t.Fatal(e)
		}
	}
	if wins != 1 {
		t.Fatalf("%d allocations won", wins)
	}
	var count int
	if err = f.s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM drop_names WHERE name='chosen'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestDropNamesPermanentlyBurnedAndClosedTransitions(t *testing.T) {
	for _, terminal := range []string{"disposed", "abandoned"} {
		t.Run(terminal, func(t *testing.T) { testDropNameBurn(t, terminal) })
	}
}

func testDropNameBurn(t *testing.T, terminal string) {
	f := newDropFixture(t)
	p := f.prepared(t, "permanent", "original")
	if _, err := f.s.db.ExecContext(t.Context(), "UPDATE drop_incarnations SET visibility='public',state_version=state_version+1 WHERE id=?", p.Incarnation); err == nil {
		t.Fatal("planned incarnation became public")
	}
	states := []string{"abandoned"}
	if terminal == "disposed" {
		states = []string{"live", "disposing", "disposed"}
	}
	for _, state := range states {
		if _, err := f.s.db.ExecContext(t.Context(), "UPDATE drop_incarnations SET state=?,state_version=state_version+1 WHERE id=?", state, p.Incarnation); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{"DELETE FROM drop_names WHERE name='permanent'", "UPDATE drop_names SET incarnation_id='foreign' WHERE name='permanent'", "DELETE FROM drop_incarnations WHERE name='permanent'", "UPDATE drop_incarnations SET state='live',state_version=state_version+1 WHERE name='permanent'"} {
		if _, err := f.s.db.ExecContext(t.Context(), query); err == nil {
			t.Fatal("tombstone changed", query)
		}
	}
	op := f.uploadOperation(t, "permanent", "replacement")
	next := f.preparation(t, op)
	if _, err := f.s.RecordDropPreparation(t.Context(), op.ID, 2, next, f.a, f.ns); !errors.Is(err, drop.ErrNameUsed) {
		t.Fatalf("reassigned %s name: %v", terminal, err)
	}
}

func TestDropStaleVersionsAndExpiryCannotResurrect(t *testing.T) {
	f := newDropFixture(t)
	prepared := f.prepared(t, "live", "first")
	seedLiveDrop(t, f, prepared)
	p := f.plan(t, drop.Keep, prepared.Name, prepared.Incarnation, 2, drop.ActionPayload{})
	op := f.apply(t, p)
	if _, err := f.s.AdmitDropPlan(t.Context(), op.ID, f.a); err != nil {
		t.Fatal(err)
	}
	if err := f.s.CommitDropLifetime(t.Context(), op.ID, 2, f.a.Now); err != nil {
		t.Fatal(err)
	}
	if err := f.s.CommitDropLifetime(t.Context(), op.ID, 2, f.a.Now); !errors.Is(err, ErrConflict) {
		t.Fatal("stale version", err)
	}
	stale := f.plan(t, drop.Expire, prepared.Name, prepared.Incarnation, 2, drop.ActionPayload{})
	staleOp := f.apply(t, stale)
	if _, err := f.s.AdmitDropPlan(t.Context(), staleOp.ID, f.a); !errors.Is(err, ErrConflict) {
		t.Fatal("stale admission", err)
	}
	other := f.prepared(t, "expired", "other")
	seedLiveDrop(t, f, other)
	late := f
	late.a.Now = f.a.Now.Add(24 * time.Hour)
	latePlan := late.plan(t, drop.Keep, other.Name, other.Incarnation, 2, drop.ActionPayload{})
	lateOp := late.apply(t, latePlan)
	if _, err := f.s.AdmitDropPlan(t.Context(), lateOp.ID, late.a); err == nil {
		t.Fatal("keep resurrected expiry")
	}
}

func TestDropConcurrentReservationAccountingRetainsExpiredBytes(t *testing.T) {
	f := newDropFixture(t)
	const jobs = 200
	const admitted = 50
	f.a.Limits.Bytes = admitted * 2
	f.a.Limits.Inodes = admitted * 11
	var operations []ops.Operation
	for i := 0; i < jobs; i++ {
		operations = append(operations, f.uploadOperation(t, "", fmt.Sprintf("upload-%d", i)))
	}
	var wins atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, jobs)
	for _, op := range operations {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.s.AdmitDropUpload(t.Context(), op.ID, f.a, f.c)
			if err == nil {
				wins.Add(1)
			} else if !errors.Is(err, ErrConflict) {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if wins.Load() != admitted {
		t.Fatalf("%d admissions, want %d", wins.Load(), admitted)
	}
	var bytes, inodes int64
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT sum(bytes),sum(inodes) FROM drop_reservations WHERE released=0").Scan(&bytes, &inodes); err != nil || bytes != f.a.Limits.Bytes || inodes != f.a.Limits.Inodes {
		t.Fatal(bytes, inodes, err)
	}
	f.a.Now = f.a.Now.Add(time.Hour)
	fresh := f.uploadOperation(t, "", "new-after-expiry")
	if _, err := f.s.AdmitDropUpload(t.Context(), fresh.ID, f.a, f.c); !errors.Is(err, ErrConflict) {
		t.Fatal("expiry reused unreaped physical capacity", err)
	}
}

func TestDropGrantHashOnlyAndCrossRoleUniqueness(t *testing.T) {
	f := newDropFixture(t)
	prepared := f.prepared(t, "grant", "upload")
	seedLiveDrop(t, f, prepared)
	const rawToken = "0123456789abcdef0123456789abcdef"
	tokenHash := digest([]byte(rawToken))
	p := f.plan(t, drop.Share, prepared.Name, prepared.Incarnation, 2, drop.ActionPayload{Share: &drop.ShareInput{TokenSHA256: tokenHash, GrantTTL: time.Hour}})
	op := f.apply(t, p)
	if _, err := f.s.AdmitDropPlan(t.Context(), op.ID, f.a); err != nil {
		t.Fatal(err)
	}
	grant, err := f.s.CreateDropViewGrant(t.Context(), op.ID, 2, f.a.Now, f.a.Limits)
	if err != nil {
		t.Fatal(err)
	}
	scanDropTablesForToken(t, f.s, rawToken)
	if _, err = f.s.ConsumeDropGrant(t.Context(), prepared.Incarnation, "owner", tokenHash, f.a.Requester, f.a.Now); err == nil {
		t.Fatal("cross-role token consumed")
	}
	if _, err = f.s.ConsumeDropGrant(t.Context(), prepared.Incarnation, "view", tokenHash, f.a.Requester, f.a.Now); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.ConsumeDropGrant(t.Context(), prepared.Incarnation, "view", tokenHash, f.a.Requester, f.a.Now); err == nil {
		t.Fatal("consumed token replay")
	}
	next, err := drop.NewGrantID(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.db.ExecContext(t.Context(), "INSERT INTO drop_grants(id,incarnation_id,kind,token_sha256,requester,expires_ns,operation_id) VALUES(?,?,'owner',?,?,?,?)", next, grant.Incarnation, tokenHash, f.a.Requester, grant.ExpiresAt.UnixNano(), op.ID)
	if err == nil {
		t.Fatal("cross-role hash reuse stored")
	}
}

func scanDropTablesForToken(t *testing.T, s *Store, token string) {
	t.Helper()
	for _, query := range []string{"SELECT * FROM drop_names", "SELECT * FROM drop_incarnations", "SELECT * FROM drop_plans", "SELECT * FROM drop_uploads", "SELECT * FROM drop_reservations", "SELECT * FROM drop_grants", "SELECT * FROM drop_gateway_heads", "SELECT * FROM drop_attempts"} {
		rows, err := s.db.QueryContext(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		scanRowsForToken(t, rows, token)
	}
}

func scanRowsForToken(t *testing.T, rows *sql.Rows, token string) {
	t.Helper()
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]any, len(columns))
	refs := make([]any, len(columns))
	for i := range refs {
		refs[i] = &values[i]
	}
	for rows.Next() {
		if err = rows.Scan(refs...); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(values)
		if err != nil || strings.Contains(string(raw), token) {
			t.Fatal("raw token in table", err)
		}
		assertDropValuesNoToken(t, values, token)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestDropMetadataDoesNotProvePreparationOrAbandonment(t *testing.T) {
	f := newDropFixture(t)
	prepared := f.prepared(t, "protected", "upload")
	u, err := f.s.ReadDropUpload(t.Context(), string(prepared.UploadID))
	if err != nil {
		t.Fatal(err)
	}
	p := f.plan(t, drop.Create, prepared.Name, prepared.Incarnation, 1, drop.ActionPayload{Create: &drop.CreateInput{UploadID: prepared.UploadID, PreparationDigest: u.PreparationDigest, TokenSHA256: f.input().TokenSHA256}})
	op := f.apply(t, p)
	if _, err = f.s.AdmitDropPlan(t.Context(), op.ID, f.a); !errors.Is(err, ErrConflict) {
		t.Fatal("metadata impersonated preparation receipt", err)
	}
	if err = f.s.SetOperationState(t.Context(), string(prepared.UploadID), ops.Succeeded); !errors.Is(err, ErrConflict) {
		t.Fatal("generic state impersonated upload success", err)
	}
	late := f
	late.a.Now = f.a.Now.Add(time.Hour)
	reap := late.plan(t, drop.ReapUpload, "", "", 0, drop.ActionPayload{ReapUpload: &drop.ReapUploadInput{UploadID: prepared.UploadID}})
	reapOp := late.apply(t, reap)
	if _, err = f.s.AdmitDropPlan(t.Context(), reapOp.ID, late.a); !errors.Is(err, ErrConflict) {
		t.Fatal("upload-only reap abandoned a name", err)
	}
}

func TestDropResolverFamilyAndExactEventJoins(t *testing.T) {
	f := newDropFixture(t)
	prepared := f.prepared(t, "recovery", "upload")
	seedLiveDrop(t, f, prepared)
	p := f.plan(t, drop.Keep, prepared.Name, prepared.Incarnation, 2, drop.ActionPayload{})
	root := f.apply(t, p)
	if _, err := f.s.AdmitDropPlan(t.Context(), root.ID, f.a); err != nil {
		t.Fatal(err)
	}
	if err := f.s.CompleteTask(t.Context(), root.ID, ops.RecoveryRequired, ops.TaskOutcome{Error: "conflict"}); err != nil {
		t.Fatal(err)
	}
	intent := ops.Intent{Kind: ops.DropResolve, SecretRef: p.ID, RecoveryOf: root.ID}
	one, _, err := f.s.CreateOperation(t.Context(), intent, f.a.Requester, "resolver-one")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.s.CreateOperation(t.Context(), intent, f.a.Requester, "resolver-two"); !errors.Is(err, ErrConflict) {
		t.Fatal("parallel family resolver", err)
	}
	if err = f.s.TransitionOperation(t.Context(), one.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	late := f.a
	late.Now = late.Now.Add(time.Hour)
	a, err := f.s.AdmitDropPlan(t.Context(), one.ID, late)
	if err != nil || a.AttemptOperationID != root.ID || a.RecoveryOf != root.ID {
		t.Fatal(a, err)
	}
	step := ops.DropStepPayload{PlanID: p.ID, AttemptOperationID: root.ID, Action: drop.Keep, Incarnation: string(prepared.Incarnation), Step: "lifetime", Stage: "intent"}
	if err = f.s.AppendDropStep(t.Context(), one.ID, step); err != nil {
		t.Fatal(err)
	}
	step.AttemptOperationID = one.ID
	raw, _ := json.Marshal(step)
	if _, err = f.s.AppendEvent(t.Context(), one.ID, ops.Event{Kind: "drop_step", Payload: raw}); !errors.Is(err, ErrConflict) {
		t.Fatal("generic event bypassed original attempt", err)
	}
	if err = f.s.CompleteTask(t.Context(), one.ID, ops.RecoveryRequired, ops.TaskOutcome{Error: "conflict"}); err != nil {
		t.Fatal(err)
	}
	intent.RecoveryOf = one.ID
	two, _, err := f.s.CreateOperation(t.Context(), intent, f.a.Requester, "resolver-successor")
	if err != nil {
		t.Fatal(err)
	}
	a, err = f.s.ReadDropAttempt(t.Context(), two.ID)
	if err != nil || a.AttemptOperationID != root.ID || a.RecoveryOf != one.ID {
		t.Fatal(a, err)
	}
}

func assertDropValuesNoToken(t *testing.T, values []any, token string) {
	t.Helper()
	for _, value := range values {
		if text, ok := value.([]byte); ok && strings.Contains(string(text), token) {
			t.Fatal("raw token in blob")
		}
	}
}

func TestDropCapacityGlobalQuotaAndFilesystemFloorAreDistinct(t *testing.T) {
	f := newDropFixture(t)
	f.a.Limits.Bytes = 2
	f.a.Limits.Inodes = 11
	first := f.uploadOperation(t, "", "first-device")
	if _, err := f.s.AdmitDropUpload(t.Context(), first.ID, f.a, f.c); err != nil {
		t.Fatal(err)
	}
	second := f.uploadOperation(t, "", "second-device")
	other := f.c
	other.Filesystem = dropHash("e")
	if _, err := f.s.AdmitDropUpload(t.Context(), second.ID, f.a, other); !errors.Is(err, ErrConflict) {
		t.Fatal("second device bypassed global quota", err)
	}
	f.a.Limits.Bytes, f.a.Limits.Inodes = 100, 100
	other.AvailableInodes = other.ReserveInodes + 2
	if _, err := f.s.AdmitDropUpload(t.Context(), second.ID, f.a, other); !errors.Is(err, ErrConflict) {
		t.Fatal("inode floor bypassed", err)
	}
	other.AvailableInodes = other.ReserveInodes + 11
	other.AvailableBytes = other.ReserveBytes + 2
	if _, err := f.s.AdmitDropUpload(t.Context(), second.ID, f.a, other); err != nil {
		t.Fatal("unrelated device charged against observed free floor", err)
	}
}

func TestDropProtectedInputsAndTombstoneCapacity(t *testing.T) {
	f := newDropFixture(t)
	in := f.input()
	in.TokenSHA256 = "raw-owner-token-never-store"
	if _, err := f.s.SaveDropUploadInput(t.Context(), in, f.a.Limits); !errors.Is(err, ErrInvalid) {
		t.Fatal("raw owner token admitted", err)
	}
	missing := ops.Intent{Kind: ops.DropUploadPrepare, SecretRef: dropHash("5")}
	if _, _, err := f.s.CreateOperation(t.Context(), missing, f.a.Requester, "missing-input"); err == nil {
		t.Fatal("unprotected upload operation accepted")
	}
	ref, err := f.s.SaveDropUploadInput(t.Context(), f.input(), f.a.Limits)
	if err != nil {
		t.Fatal(err)
	}
	missing.SecretRef = ref
	if _, _, err = f.s.CreateOperation(t.Context(), missing, "deploy:"+strings.Repeat("6", 64), "wrong-principal"); !errors.Is(err, ErrConflict) {
		t.Fatal("crossed protected requester", err)
	}
	f.a.Limits.Names = 1
	burned := f.prepared(t, "capacity", "first")
	if _, err = f.s.db.ExecContext(t.Context(), "UPDATE drop_incarnations SET state='abandoned',state_version=state_version+1 WHERE id=?", burned.Incarnation); err != nil {
		t.Fatal(err)
	}
	op := f.uploadOperation(t, "", "second")
	next := f.preparation(t, op)
	if _, err = f.s.RecordDropPreparation(t.Context(), op.ID, 2, next, f.a, f.ns); !errors.Is(err, ErrConflict) {
		t.Fatal("terminal tombstone freed name capacity", err)
	}
}

func TestDropVisitDisposalAndGrantConsumptionSerialize(t *testing.T) {
	f := newDropFixture(t)
	prepared := f.prepared(t, "visits", "upload")
	seedLiveDrop(t, f, prepared)
	visit := drop.Visit{Method: "GET", Path: "/", FetchMode: "navigate", FetchDest: "document", FetchSite: "none", Status: 200, Content: true, Authorized: true}
	if err := f.s.RenewDropVisit(t.Context(), prepared.Incarnation, 2, visit, f.a.Now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	observed, err := f.s.ReadDropIncarnation(t.Context(), prepared.Incarnation)
	if err != nil || observed.StateVersion != 2 || !observed.Lifetime.LastVisit.Equal(f.a.Now.Add(time.Hour)) {
		t.Fatal("visit changed the resource version or lost renewal", observed, err)
	}
	p := f.plan(t, drop.Share, prepared.Name, prepared.Incarnation, 2, drop.ActionPayload{Share: &drop.ShareInput{TokenSHA256: dropHash("4"), GrantTTL: time.Hour}})
	op := f.apply(t, p)
	if _, err := f.s.AdmitDropPlan(t.Context(), op.ID, f.a); err != nil {
		t.Fatal(err)
	}
	grant, err := f.s.CreateDropViewGrant(t.Context(), op.ID, 2, f.a.Now, f.a.Limits)
	if err != nil {
		t.Fatal(err)
	}
	finishCompletionTask(t, f, op, completionReceipt(t, f, p, op))
	var wins atomic.Int64
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, e := f.s.ConsumeDropGrant(t.Context(), prepared.Incarnation, "view", grant.TokenSHA256, f.a.Requester, f.a.Now); e == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal("one-use grant consumption", wins.Load())
	}
	deletion := f.plan(t, drop.Delete, prepared.Name, prepared.Incarnation, 3, drop.ActionPayload{})
	deleting := f.apply(t, deletion)
	if _, err = f.s.AdmitDropPlan(t.Context(), deleting.ID, f.a); err != nil {
		t.Fatal(err)
	}
	if err = f.s.BeginDropDisposal(t.Context(), deleting.ID, 3, f.a.Now); err != nil {
		t.Fatal(err)
	}
	if err = f.s.RenewDropVisit(t.Context(), prepared.Incarnation, 4, visit, f.a.Now.Add(2*time.Hour)); err == nil {
		t.Fatal("visit resurrected disposing incarnation")
	}
	var revoked bool
	if err = f.s.db.QueryRowContext(t.Context(), "SELECT revoked FROM drop_grants WHERE id=?", grant.ID).Scan(&revoked); err != nil || !revoked {
		t.Fatal("disposal did not atomically revoke", revoked, err)
	}
}

func TestDropGatewayStaleAcknowledgementRefuses(t *testing.T) {
	f := newDropFixture(t)
	h, err := f.s.ReadDropGatewayHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.AcknowledgeDropGatewayHead(t.Context(), h.Generation-1, h.Digest, "old-boot"); !errors.Is(err, ErrConflict) {
		t.Fatal("stale generation ack accepted", err)
	}
	if err = f.s.AcknowledgeDropGatewayHead(t.Context(), h.Generation, dropHash("7"), "old-boot"); !errors.Is(err, ErrConflict) {
		t.Fatal("wrong digest ack accepted", err)
	}
	if _, err = f.s.db.ExecContext(t.Context(), "DELETE FROM drop_gateway_heads WHERE generation=?", h.Generation); err == nil {
		t.Fatal("desired head deleted")
	}
}

func TestDropPreparationNormalizesTimestampWithoutLosingInstant(t *testing.T) {
	f := newDropFixture(t)
	op := f.uploadOperation(t, "time", "upload")
	p := f.preparation(t, op)
	p.CreatedAt = p.CreatedAt.In(time.FixedZone("seconds-offset", 127))
	p.TTL = 32 * 24 * time.Hour
	stored, err := f.s.RecordDropPreparation(t.Context(), op.ID, 2, p, f.a, f.ns)
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.s.ReadDropUpload(t.Context(), op.ID)
	if err != nil || u.Preparation == nil || !u.Preparation.CreatedAt.Equal(p.CreatedAt) || !stored.CreatedAt.Equal(u.Preparation.CreatedAt) || u.Preparation.TTL != p.TTL {
		t.Fatal("preparation timestamp or TTL did not round-trip", u, err)
	}
}

// The gateway prerequisite is metadata-only here. The actual app release, store
// inventory and plan are real and must retain their port during local drop work.
func TestDropLocalPendingKeepsCommittedAppPort(t *testing.T) {
	f := newDropFixture(t)
	var gateway string
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT id FROM operations WHERE kind='drop_apply'").Scan(&gateway); err != nil {
		t.Fatal(err)
	}
	if err := f.s.CompleteTask(t.Context(), gateway, ops.Failed, ops.TaskOutcome{Error: result.Conflict}); err != nil {
		t.Fatal(err)
	}
	input := fixture(t)
	p, err := plan.Build(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.SavePlan(t.Context(), p, input.Desired); err != nil {
		t.Fatal(err)
	}
	unit, err := quadlet.Render(input.Desired, p, *p.Image.ManifestDigest.Value)
	if err != nil {
		t.Fatal(err)
	}
	site, err := caddy.CommittedSite(input.Desired, 20000)
	if err != nil {
		t.Fatal(err)
	}
	route, err := caddy.Render(site)
	if err != nil {
		t.Fatal(err)
	}
	release := Release{ID: "app-head", PlanID: p.Hash, Image: p.Image, HostPort: p.HostPort, Secrets: p.Secrets, Units: []target.Unit{{Name: unit.Name(), Hash: unit.Hash()}}, CaddyFile: target.CaddyFile{Name: "hello.caddy", Hash: digest(route)}}
	if err = f.s.CommitRelease(t.Context(), "hello", release); err != nil {
		t.Fatal(err)
	}
	local := f.uploadOperation(t, "local", "local")
	for _, state := range []ops.State{ops.Preflight, ops.RecoveryRequired} {
		if state == ops.RecoveryRequired {
			err = f.s.CompleteTask(t.Context(), local.ID, state, ops.TaskOutcome{Error: result.RecoveryRequired})
		}
		if err != nil {
			t.Fatal(err)
		}
		inventory, err := f.s.InventoryState(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(inventory.Apps) != 1 || inventory.Apps[0].PortReservation == nil || inventory.Apps[0].PortReservation.Port != p.HostPort {
			t.Fatal("local drop revoked app port", state, inventory)
		}
	}
	global := f.plan(t, drop.GatewayDisable, "", "", 0, drop.ActionPayload{Gateway: &drop.GatewayInput{Revision: f.a.GatewayRevision, ConfigDigest: dropHash("e")}})
	f.apply(t, global)
	inventory, err := f.s.InventoryState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if inventory.Apps[0].PortReservation != nil {
		t.Fatal("global gateway unknown lost its app fence")
	}
}

func TestDropPromisesIncludeWorkspaceAndLeaseInodes(t *testing.T) {
	f := newDropFixture(t)
	bytes, inodes := dropUploadPromise(f.input())
	if bytes != 2 || inodes != 11 {
		t.Fatal("single file promise omits its workspace/leases", bytes, inodes)
	}
	in := f.input()
	in.Format = "tar"
	bytes, inodes = dropUploadPromise(in)
	if bytes != (64<<20)+1 || inodes != 10010 {
		t.Fatal("archive promise omits expansion or workspace", bytes, inodes)
	}
}
