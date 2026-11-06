package ops

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
)

func TestDropKindsAndClosedTaskReceipts(t *testing.T) {
	ref := "sha256:" + strings.Repeat("a", 64)
	for _, kind := range []Kind{DropUploadPrepare, DropApply, DropResolve} {
		intent := Intent{Kind: kind, SecretRef: ref}
		if kind == DropResolve {
			intent.RecoveryOf = "prior"
		}
		if !ValidIntent(intent) || !kind.IsTask() || !CanTransitionFor(kind, Queued, Preflight) || CanTransitionFor(kind, Preflight, Preparing) {
			t.Fatal("unregistered task", kind)
		}
		intent.App = "fake-app"
		if ValidIntent(intent) {
			t.Fatal("drop task borrowed app identity")
		}
	}
	id := drop.IncarnationID("daaaaaaaaaaaaaaaaaaaaaaaaaa")
	actions := []drop.Action{drop.Create, drop.Share, drop.RevokeShare, drop.Keep, drop.Expire, drop.Delete, drop.Publish, drop.ReapUpload, drop.TTLDispose, drop.GatewayEnable, drop.GatewayDisable}
	for _, action := range actions {
		r := drop.Receipt{OperationID: "executing", AttemptOperationID: "original", RecoveryOf: "immediate", PlanID: ref, Action: action, ManifestGeneration: 1}
		if action != drop.ReapUpload && action != drop.GatewayEnable && action != drop.GatewayDisable {
			r.Incarnation, r.Name, r.State, r.Visibility = id, "demo", drop.Live, drop.Private
		}
		if action == drop.Delete || action == drop.TTLDispose {
			r.State = drop.Disposed
		}
		if action == drop.Publish {
			r.Visibility = drop.Public
		}
		if action == drop.Expire {
			expiry := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
			r.ExpiresAt = &expiry
		}
		if action == drop.Share {
			r.GrantID = "gaaaaaaaaaaaaaaaaaaaaaaaaaa"
		}
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(action, err)
		}
		op := Operation{ID: "executing", Kind: DropResolve, SecretRef: ref, RecoveryOf: "immediate", State: Succeeded}
		if _, err = DecodeTaskReceipt(op, raw); err != nil {
			t.Fatal(action, err)
		}
		op.RecoveryOf = "original"
		if _, err = DecodeTaskReceipt(op, raw); err == nil {
			t.Fatal("immediate recovery became stable original")
		}
	}
	op := Operation{ID: "upload", Kind: DropUploadPrepare, SecretRef: ref, State: Succeeded}
	if _, err := DecodeTaskReceipt(op, json.RawMessage(`{"operation_id":"upload"}`)); err == nil {
		t.Fatal("pre-created upload metadata became successful receipt")
	}
}

func TestDropStepCodecRefusesUnknownAndCrossedInput(t *testing.T) {
	ref := "sha256:" + strings.Repeat("a", 64)
	p := DropStepPayload{PlanID: ref, AttemptOperationID: "apply", Action: drop.Keep, Incarnation: "daaaaaaaaaaaaaaaaaaaaaaaaaa", Step: "lifetime", Stage: "intent"}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	op := Operation{ID: "apply", Kind: DropApply, SecretRef: ref, State: Preflight}
	if err = ValidateOperationEvent(op, Event{Kind: "drop_step", Payload: raw}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{strings.Replace(string(raw), `"incarnation":"daaaaaaaaaaaaaaaaaaaaaaaaaa"`, `"incarnation":null`, 1), strings.Replace(string(raw), `"lifetime"`, `"trash"`, 1), strings.Replace(string(raw), "\"intent\"", "\"done\"", 1), strings.Replace(string(raw), "\"lifetime\"", "\"arbitrary\"", 1), strings.Replace(string(raw), "\"plan_id\":", "\"token\":\"raw\",\"plan_id\":", 1)} {
		if err = ValidateEvent(Event{Kind: "drop_step", Payload: json.RawMessage(bad)}); err == nil {
			t.Fatal("open step schema", bad)
		}
	}
	op.SecretRef = "sha256:" + strings.Repeat("b", 64)
	if err = ValidateOperationEvent(op, Event{Kind: "drop_step", Payload: raw}); err == nil {
		t.Fatal("crossed plan step")
	}
}
