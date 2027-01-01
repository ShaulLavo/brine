package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

func TestResolveCLIUsesClosedAcceptanceProtocol(t *testing.T) {
	var out bytes.Buffer
	calls := 0
	deps := Dependencies{Context: context.Background(), Stdin: bytes.NewReader(nil), Stdout: &out, Stderr: io.Discard}
	deps.LoadOperationTarget = func(_ string, name string) (transport.Target, error) { return transport.Target{Name: name}, nil }
	deps.OperationClient = callFunc(func(_ context.Context, _ transport.Target, request dispatch.Request) (result.Envelope, error) {
		calls++
		var args dispatch.ResolveArgs
		if request.Op != "resolve" || json.Unmarshal(request.Args, &args) != nil || args.OperationID != "source-operation" || args.IdempotencyKey != "stable-key" {
			t.Fatalf("request %+v", request)
		}
		if _, err := dispatch.EncodeRequest(boundRequest(request)); err != nil {
			t.Fatal(err)
		}
		return result.Success("brine resolve", jobs.Accepted{Status: "accepted", OperationID: "resolution-job"}), nil
	})
	if err := Execute(deps, []string{"resolve", "source-operation", "--target", "fixture", "--idempotency-key", "stable-key", "--json"}); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
	if !strings.Contains(out.String(), "resolution-job") {
		t.Fatal(out.String())
	}
	calls = 0
	if err := Execute(deps, []string{"resolve", "../untrusted", "--target", "fixture"}); err == nil || calls != 0 {
		t.Fatal("invalid source reached transport", err, calls)
	}
}

func TestRecoveryStatusSuggestsSupportedCommand(t *testing.T) {
	for _, kind := range []ops.Kind{ops.Deploy, ops.SecretSet, ops.Resolve, ops.Reconcile} {
		t.Run(string(kind), func(t *testing.T) {
			var out bytes.Buffer
			deps := Dependencies{Context: context.Background(), Stdin: bytes.NewReader(nil), Stdout: &out, Stderr: io.Discard}
			deps.LoadOperationTarget = func(_ string, name string) (transport.Target, error) { return transport.Target{Name: name}, nil }

			events := []ops.Event{}
			operation := ops.Operation{ID: "receipt", Kind: kind, State: ops.RecoveryRequired, App: "hello", PlanID: "fixture-plan"}
			if kind == ops.SecretSet {
				operation.PlanID = ""
				operation.SecretRef = "token"
				payload, _ := json.Marshal(ops.SecretVersionPayload{Name: "brine.hello.token.v1", Outcome: "unknown"})
				events = append(events, ops.Event{Sequence: 1, Kind: "secret_version", Payload: payload})
			} else if kind != ops.Reconcile {
				for i, step := range []string{"preflight", "withdraw_route", "stop_unit"} {
					payload, _ := json.Marshal(ops.StepPayload{Step: step, Outcome: "completed"})
					events = append(events, ops.Event{Sequence: uint64(i + 1), Kind: "step", Payload: payload})
				}
			}
			deps.OperationClient = callFunc(func(context.Context, transport.Target, dispatch.Request) (result.Envelope, error) {
				return result.Success("brine host operation", jobs.Status{Operation: operation, Events: events, NextCursor: uint64(len(events))}), nil
			})

			if err := Execute(deps, []string{"status", "--operation", "receipt", "--target", "fixture"}); err != nil {
				t.Fatal(err)
			}
			if kind == ops.Reconcile {
				if strings.Contains(out.String(), "brine resolve") || !strings.Contains(out.String(), "brine reconcile --dry-run") {
					t.Fatal(out.String())
				}
			} else if !strings.Contains(out.String(), "brine resolve receipt --target fixture") {
				t.Fatal(out.String())
			}
		})
	}
}

func TestStatusSaysThatThePolicyLeftThePreviousReleaseStopped(t *testing.T) {
	refused := ops.StepPayload{Step: "rollback_start", Outcome: "failed", Code: "effect_refused"}
	started := ops.StepPayload{Step: "rollback_start", Outcome: "completed"}
	for start, want := range map[ops.StepPayload]string{refused: "run: brine start hello --target fixture", started: ""} {
		payload, err := json.Marshal(start)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		deps := Dependencies{Context: t.Context(), Stdin: bytes.NewReader(nil), Stdout: &out, Stderr: io.Discard}
		deps.LoadOperationTarget = func(_ string, name string) (transport.Target, error) { return transport.Target{Name: name}, nil }
		deps.OperationClient = callFunc(func(context.Context, transport.Target, dispatch.Request) (result.Envelope, error) {
			operation := ops.Operation{ID: "receipt", Kind: ops.Deploy, State: ops.RolledBack, App: "hello", PlanID: "fixture-plan"}
			return result.Success("brine host operation", jobs.Status{Operation: operation, Events: []ops.Event{{Sequence: 1, Kind: "step", Payload: payload}}, NextCursor: 1}), nil
		})
		if err := Execute(deps, []string{"status", "--operation", "receipt", "--target", "fixture"}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "left stopped") != (want != "") {
			t.Errorf("status after %s: %s", start.Outcome, out.String())
		}
	}
}

func TestStatusDoesNotOfferResolveWithoutSupportedPrefix(t *testing.T) {
	for _, step := range []string{"", "rollback_quiesce", "stop_unit"} {
		t.Run(step, func(t *testing.T) {
			var out bytes.Buffer
			events := []ops.Event{}
			if step != "" {
				payload, _ := json.Marshal(ops.StepPayload{Step: step, Outcome: "unknown", Code: "interrupted"})
				events = append(events, ops.Event{Sequence: 1, Kind: "step", Payload: payload})
			}
			deps := Dependencies{Context: context.Background(), Stdin: bytes.NewReader(nil), Stdout: &out, Stderr: io.Discard}
			deps.LoadOperationTarget = func(_ string, name string) (transport.Target, error) { return transport.Target{Name: name}, nil }
			deps.OperationClient = callFunc(func(context.Context, transport.Target, dispatch.Request) (result.Envelope, error) {
				return result.Success("brine host operation", jobs.Status{Operation: ops.Operation{ID: "receipt", Kind: ops.Deploy, State: ops.RecoveryRequired}, Events: events, NextCursor: uint64(len(events))}), nil
			})
			if err := Execute(deps, []string{"status", "--operation", "receipt", "--target", "fixture"}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), "brine resolve") {
				t.Fatal(out.String())
			}
		})
	}
}

func TestResolutionGuidanceOffersAFailedRemovalStep(t *testing.T) {
	operation := ops.Operation{ID: "receipt", Kind: ops.Deploy, State: ops.RecoveryRequired, PlanID: "fixture-plan"}
	for _, tc := range []struct {
		failed    string
		completed []string
		want      bool
	}{
		{"withdraw_route", []string{"preflight"}, true},
		{"stop_unit", []string{"preflight", "prepare_udp", "withdraw_route"}, true},
		{"preflight", nil, false},
		{"reload_units", []string{"preflight", "pull_image", "verify_image", "ensure_secrets", "stage_unit", "quiesce_old", "install_unit"}, false},
	} {
		events := []ops.Event{}
		for _, step := range append(slices.Clone(tc.completed), tc.failed) {
			payload, _ := json.Marshal(ops.StepPayload{Step: step, Outcome: "completed"})
			events = append(events, ops.Event{Kind: "step", Payload: payload})
		}
		events[len(events)-1].Payload, _ = json.Marshal(ops.StepPayload{Step: tc.failed, Outcome: "failed", Code: "unit_failed"})
		if resolutionPrefixSupported(operation, events) != tc.want {
			t.Errorf("failed %s after %v: want resolve advice %v", tc.failed, tc.completed, tc.want)
		}
	}
}

func TestResolutionGuidanceRecognizesProvenNoEffectRefusal(t *testing.T) {
	operation := ops.Operation{ID: "receipt", Kind: ops.Resolve, State: ops.RecoveryRequired, PlanID: "fixture-plan"}
	var events []ops.Event
	appendStep := func(step, outcome, code string) {
		payload, _ := json.Marshal(ops.StepPayload{Step: step, Outcome: outcome, Code: code})
		events = append(events, ops.Event{Kind: "step", Payload: payload})
	}
	for _, step := range []string{"preflight", "pull_image", "verify_image", "ensure_secrets", "stage_unit", "quiesce_old", "install_unit", "reload_units", "start_unit"} {
		appendStep(step, "completed", "")
	}
	appendStep("check_direct", "intent", "")
	appendStep("check_direct", "failed", "health_failed")
	appendStep("rollback_quiesce", "intent", "")
	appendStep("rollback_quiesce", "failed", "rollback_failed")
	if resolutionPrefixSupported(operation, events) {
		t.Fatal("ambiguous failure received resolve advice")
	}
	events = events[:len(events)-1]
	appendStep("rollback_quiesce", "failed", "effect_refused")
	if !resolutionPrefixSupported(operation, events) {
		t.Fatal("proven no-effect refusal suppressed inspection advice")
	}
}

// The receipts end at preflight, so only the command tells what resolve does.
func TestResolutionGuidanceNamesWhatResolveLeavesUndone(t *testing.T) {
	payload, _ := json.Marshal(ops.StepPayload{Step: "preflight", Outcome: "completed"})
	events := []ops.Event{{Kind: "step", Payload: payload}}
	resolve := "Inspect supported recovery with: brine resolve receipt --target fixture"
	for _, tc := range []struct {
		lifecycle plan.ChangeKind
		state     ops.State
		want      string
	}{
		{"", ops.RecoveryRequired, resolve},
		{plan.RemoveApp, ops.RecoveryRequired, resolve},
		{plan.RestartApp, ops.RecoveryRequired, resolve + " It does not start the app, which has to run first: brine start hello --target fixture"},
		{plan.StartApp, ops.RecoveryRequired, resolve + " It does not start the app, which has to run first: brine start hello --target fixture"},
		{plan.StopApp, ops.RecoveryRequired, resolve + " It does not stop the app. If the app is still running, stop it with: brine stop hello --target fixture"},
		{plan.StopApp, ops.Succeeded, "This resolve closed the receipt of a stop. It does not stop the app. If the app is still running, stop it with: brine stop hello --target fixture"},
		{plan.RemoveApp, ops.Succeeded, ""},
	} {
		operation := ops.Operation{ID: "receipt", Kind: ops.Resolve, State: tc.state, App: "hello", PlanID: "fixture-plan"}
		if got := recoveryGuidance(operationFlags{target: "fixture"}, operation, events, true, tc.lifecycle); got != tc.want {
			t.Errorf("%q %s: %s", tc.lifecycle, tc.state, got)
		}
	}
}
