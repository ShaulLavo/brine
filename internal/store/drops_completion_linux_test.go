//go:build linux

package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
)

// Gateway and live rows are metadata fixtures, not physical executor evidence.
func TestDropMutationCompletionSurvivesVisits(t *testing.T) {
	for _, action := range []drop.Action{drop.Keep, drop.Expire, drop.Share, drop.RevokeShare} {
		checkDropCompletionDepths(t, action)
	}
}

func checkDropCompletionDepths(t *testing.T, action drop.Action) {
	t.Helper()
	for depth := range 3 {
		t.Run(fmt.Sprintf("%s/resolvers-%d", action, depth), func(t *testing.T) { checkDropCompletionVisit(t, action, depth) })
	}
}

func completionMutationFixture(t *testing.T, action drop.Action) (dropFixture, drop.Plan, ops.Operation, drop.Receipt) {
	t.Helper()
	f := newDropFixture(t)
	prepared := f.prepared(t, "completion", "upload")
	seedLiveDrop(t, f, prepared)
	version := uint64(2)
	payload := drop.ActionPayload{}
	if action == drop.Share {
		payload.Share = &drop.ShareInput{TokenSHA256: dropHash("4"), GrantTTL: time.Hour}
	}
	if action == drop.RevokeShare {
		grant := seedCompletionGrant(t, f, prepared)
		version = 3
		payload.RevokeShare = &drop.RevokeShareInput{GrantID: grant.ID}
	}
	p := f.plan(t, action, prepared.Name, prepared.Incarnation, version, payload)
	op := f.apply(t, p)
	if _, err := f.s.AdmitDropPlan(t.Context(), op.ID, f.a); err != nil {
		t.Fatal(err)
	}
	if err := commitCompletionAction(t, f, p, op); err != nil {
		t.Fatal(err)
	}
	r := completionReceipt(t, f, p, op)
	return f, p, op, r
}

func seedCompletionGrant(t *testing.T, f dropFixture, prepared DropPreparation) DropGrant {
	t.Helper()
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
	return grant
}

func commitCompletionAction(t *testing.T, f dropFixture, p drop.Plan, op ops.Operation) error {
	t.Helper()
	switch p.Action {
	case drop.Keep, drop.Expire:
		return f.s.CommitDropLifetime(t.Context(), op.ID, p.StateVersion, f.a.Now)
	case drop.Share:
		_, err := f.s.CreateDropViewGrant(t.Context(), op.ID, p.StateVersion, f.a.Now, f.a.Limits)
		return err
	case drop.RevokeShare:
		return f.s.RevokeDropGrant(t.Context(), op.ID, p.StateVersion, f.a.Now)
	default:
		t.Fatal("unsupported fixture action", p.Action)
		return nil
	}
}

func completionReceipt(t *testing.T, f dropFixture, p drop.Plan, op ops.Operation) drop.Receipt {
	t.Helper()
	d, err := f.s.ReadDropIncarnation(t.Context(), p.Incarnation)
	if err != nil {
		t.Fatal(err)
	}
	r := drop.Receipt{OperationID: drop.OperationID(op.ID), AttemptOperationID: drop.OperationID(op.ID), PlanID: p.ID, Action: p.Action, Name: p.Name, Incarnation: p.Incarnation, State: d.Lifetime.State, Visibility: d.Visibility}
	if deadline, has := d.Lifetime.Deadline(); has {
		r.ExpiresAt = &deadline
	}
	if p.Action == drop.Share {
		r.GrantID, err = f.s.ReadDropGrantResult(t.Context(), op.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	r.ManifestGeneration = completionGateway(t, f, op.ID)
	return r
}

func completionGateway(t *testing.T, f dropFixture, operation string) uint64 {
	t.Helper()
	head, err := f.s.RecordDropGatewayHead(t.Context(), operation, dropHash("8"), "enabled")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.AcknowledgeDropGatewayHead(t.Context(), head.Generation, head.Digest, "completion-fixture-boot"); err != nil {
		t.Fatal(err)
	}
	return head.Generation
}

func checkDropCompletionVisit(t *testing.T, action drop.Action, depth int) {
	f, p, op, receipt := completionMutationFixture(t, action)
	post, err := f.s.ReadDropIncarnation(t.Context(), p.Incarnation)
	if err != nil {
		t.Fatal(err)
	}
	visit := drop.Visit{Method: "GET", Path: "/", FetchMode: "navigate", FetchDest: "document", FetchSite: "none", Status: 200, Content: true, Authorized: true}
	if err = f.s.RenewDropVisit(t.Context(), p.Incarnation, post.StateVersion, visit, f.a.Now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for i := range depth {
		op, receipt = completionResolver(t, f, p, op, receipt, i)
	}
	if err := commitCompletionAction(t, f, p, op); err == nil {
		t.Fatal("completion replayed the resource effect")
	}
	finishCompletionTask(t, f, op, receipt)
	var mutations int
	if err = f.s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM drop_attempts WHERE attempt_operation_id=? AND mutation_version IS NOT NULL", receipt.AttemptOperationID).Scan(&mutations); err != nil || mutations != 1 {
		t.Fatal("family lost its single effect", mutations, err)
	}
	if action == drop.RevokeShare {
		if _, err = f.s.ConsumeDropGrant(t.Context(), p.Incarnation, "view", dropHash("4"), f.a.Requester, f.a.Now.Add(time.Minute)); err == nil {
			t.Fatal("completion revived a revoked grant")
		}
	}
}

func completionResolver(t *testing.T, f dropFixture, p drop.Plan, previous ops.Operation, receipt drop.Receipt, index int) (ops.Operation, drop.Receipt) {
	t.Helper()
	if err := f.s.CompleteTask(t.Context(), previous.ID, ops.RecoveryRequired, ops.TaskOutcome{Error: "conflict"}); err != nil {
		t.Fatal(err)
	}
	op, _, err := f.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.DropResolve, SecretRef: p.ID, RecoveryOf: previous.ID}, f.a.Requester, fmt.Sprintf("completion-resolver-%d", index))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	late := f.a
	late.Now = late.Now.Add(time.Hour)
	if _, err = f.s.AdmitDropPlan(t.Context(), op.ID, late); err != nil {
		t.Fatal(err)
	}
	receipt.OperationID, receipt.RecoveryOf = drop.OperationID(op.ID), drop.OperationID(previous.ID)
	receipt.ManifestGeneration = completionGateway(t, f, op.ID)
	return op, receipt
}

func finishCompletionTask(t *testing.T, f dropFixture, op ops.Operation, receipt drop.Receipt) {
	t.Helper()
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.CompleteTask(t.Context(), op.ID, ops.Succeeded, ops.TaskOutcome{Receipt: raw}); err != nil {
		t.Fatal("committed mutation could not settle", err)
	}
}

func TestDropCompletionStillRejectsChangedResourceAndIdentity(t *testing.T) {
	for _, change := range []string{"keep", "dispose", "plan", "incarnation", "requester", "unadmitted"} {
		t.Run(change, func(t *testing.T) { checkDropCompletionRefusal(t, change) })
	}
}

func checkDropCompletionRefusal(t *testing.T, change string) {
	f, p, op, receipt := completionMutationFixture(t, drop.Keep)
	if change == "requester" {
		_, _, err := f.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.DropApply, SecretRef: p.ID}, "deploy:"+strings.Repeat("f", 64), "foreign-requester")
		if err == nil {
			t.Fatal("foreign requester admitted")
		}
		return
	}
	if change == "unadmitted" {
		p = f.plan(t, drop.Keep, p.Name, p.Incarnation, p.StateVersion+1, drop.ActionPayload{})
		op = f.apply(t, p)
		receipt.PlanID = p.ID
		receipt.OperationID, receipt.AttemptOperationID = drop.OperationID(op.ID), drop.OperationID(op.ID)
	}
	if change == "keep" || change == "dispose" {
		mutateAfterCompletionIntent(t, f, p, change)
	}
	if change == "plan" {
		receipt.PlanID = dropHash("9")
	}
	if change == "incarnation" {
		receipt.Incarnation = drop.IncarnationID("d" + strings.Repeat("a", 26))
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.CompleteTask(t.Context(), op.ID, ops.Succeeded, ops.TaskOutcome{Receipt: raw}); err == nil {
		t.Fatal("changed resource or receipt completed")
	}
}

func mutateAfterCompletionIntent(t *testing.T, f dropFixture, original drop.Plan, change string) {
	t.Helper()
	action := drop.Keep
	if change == "dispose" {
		action = drop.Delete
	}
	p := f.plan(t, action, original.Name, original.Incarnation, original.StateVersion+1, drop.ActionPayload{})
	op := f.apply(t, p)
	if _, err := f.s.AdmitDropPlan(t.Context(), op.ID, f.a); err == nil {
		t.Fatal("unsettled completion permitted another family")
	}
	// Simulate an out-of-band metadata change to keep testing the independent
	// completion-version guard, which admission must not replace.
	if _, err := f.s.db.ExecContext(t.Context(), "UPDATE drop_incarnations SET state_version=state_version+1 WHERE id=?", original.Incarnation); err != nil {
		t.Fatal(err)
	}
}

func TestDropVisitBookkeepingCannotChangeResourceFields(t *testing.T) {
	f, p, _, _ := completionMutationFixture(t, drop.Keep)
	for _, query := range []string{
		"UPDATE drop_incarnations SET pinned=0 WHERE id=?",
		"UPDATE drop_incarnations SET window_ns=window_ns+1 WHERE id=?",
		"UPDATE drop_incarnations SET visibility='public' WHERE id=?",
		"UPDATE drop_incarnations SET state='disposing' WHERE id=?",
		"UPDATE drop_incarnations SET last_visit_ns=-1 WHERE id=?",
	} {
		if _, err := f.s.db.ExecContext(t.Context(), query, p.Incarnation); err == nil {
			t.Fatal("visit-only update changed resource state", query)
		}
	}
}

// An exact acknowledged head is historical effect evidence. A later unrelated
// head must not replace that receipt's generation or invalidate its result.
func TestDropCompletionReadsItsExactRetainedGatewayHead(t *testing.T) {
	f, _, op, receipt := completionMutationFixture(t, drop.Keep)
	var gateway string
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT operation_id FROM drop_gateway_heads ORDER BY generation LIMIT 1").Scan(&gateway); err != nil {
		t.Fatal(err)
	}
	h, err := f.s.RecordDropGatewayHead(t.Context(), gateway, dropHash("9"), "enabled")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.AcknowledgeDropGatewayHead(t.Context(), h.Generation, h.Digest, "unrelated-publication"); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.CompleteTask(t.Context(), op.ID, ops.Succeeded, ops.TaskOutcome{Receipt: raw}); err != nil {
		t.Fatal("unrelated head invalidated immutable effect", err)
	}
}
