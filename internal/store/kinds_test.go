//go:build linux

package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
)

func TestSecretOperationBeforeRelease(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	intent := ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "hello-token"}
	op, old, err := s.CreateOperation(ctx, intent, "requester", "first")
	if err != nil || old || op.PlanID != "" || op.Kind != ops.SecretSet {
		t.Fatal(op, old, err)
	}
	if err = s.SetOperationState(ctx, op.ID, ops.Preflight); err == nil {
		t.Fatal("secret operation accepted deploy state")
	}
	if err = s.SetOperationState(ctx, op.ID, ops.Preparing); err != nil {
		t.Fatal(err)
	}
	if err = s.SetOperationState(ctx, op.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	same, old, err := s.CreateOperation(ctx, intent, "requester", "first")
	if err != nil || !old || same.ID != op.ID {
		t.Fatal(same, old, err)
	}
	got, err := s.LastOperation(ctx, "hello")
	if err != nil || got.ID != op.ID {
		t.Fatal(got, err)
	}
	if err = s.SetOperationState(ctx, op.ID, ops.Starting); err == nil {
		t.Fatal("secret operation accepted illegal transition")
	}
	if _, err = s.db.Exec("UPDATE operations SET state='starting' WHERE id=?", op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.GetOperation(ctx, op.ID); err == nil {
		t.Fatal("readback accepted invalid secret state")
	}
}
func TestSecretAuditBoundToOperationIdentity(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	op, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "hello-token"}, "requester", "audit")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"brine.other.hello-token.v1", "brine.hello.other-ref.v1"} {
		payload, _ := json.Marshal(ops.SecretVersionPayload{Name: name, Outcome: "intent"})
		if _, err := s.AppendEvent(ctx, op.ID, ops.Event{Kind: "secret_version", Payload: payload}); err == nil {
			t.Fatal("foreign assignment accepted", name)
		}
	}
	if _, err := s.AppendEvent(ctx, op.ID, ops.Event{Kind: "launch", Payload: json.RawMessage(`{"outcome":"intent"}`)}); err == nil {
		t.Fatal("secret accepted deploy event")
	}
}
