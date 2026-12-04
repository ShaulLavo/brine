package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
)

func TestHostRecoveryPendingGuidanceNamesTheRetryForTheKind(t *testing.T) {
	failure, _ := json.Marshal(ops.FailurePayload{Code: "host_recovery_pending"})
	blocker, _ := json.Marshal(ops.RecoveryBlockerPayload{OperationID: "op2", App: "maple"})
	events := []ops.Event{{Kind: "recovery_blocker", Payload: blocker}, {Kind: "failure", Payload: failure}}
	flags := operationFlags{target: "vps"}
	cases := []struct {
		name   string
		op     ops.Operation
		want   string
		refuse string
	}{
		{"deploy", ops.Operation{ID: "op1", Kind: ops.Deploy, App: "web", State: ops.Failed}, "apply the plan again with a new idempotency key", "brine resolve"},
		{"plan resolution", ops.Operation{ID: "op1", Kind: ops.Resolve, App: "web", RecoveryOf: "source1", State: ops.Failed}, "brine resolve source1 --target vps", "apply"},
		{"secret resolution", ops.Operation{ID: "op1", Kind: ops.Resolve, App: "web", SecretRef: "token", RecoveryOf: "source2", State: ops.Failed}, "brine resolve source2 --target vps", "apply"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guidance := recoveryGuidance(flags, tc.op, events, true)
			if !strings.Contains(guidance, "brine reconcile --dry-run --target vps") || !strings.Contains(guidance, "brine reconcile --target vps") || !strings.Contains(guidance, tc.want) || strings.Contains(guidance, tc.refuse) {
				t.Fatalf("guidance %q", guidance)
			}
		})
	}
	other, _ := json.Marshal(ops.FailurePayload{Code: "lock_unavailable"})
	op := ops.Operation{ID: "op1", Kind: ops.Deploy, App: "web", State: ops.Failed}
	if guidance := recoveryGuidance(flags, op, []ops.Event{{Kind: "failure", Payload: other}}, true); guidance != "" {
		t.Fatalf("unrelated failure guidance %q", guidance)
	}
}

func TestWorkerStartGuidanceNamesTheStageAndRetry(t *testing.T) {
	failure, _ := json.Marshal(ops.FailurePayload{Code: ops.WorkerStartFailed, Stage: ops.StartRunnerStorage})
	events := []ops.Event{{Kind: "launch", Payload: []byte(`{"outcome":"completed"}`)}, {Kind: "failure", Payload: failure}}
	flags := operationFlags{target: "vps"}
	cases := []struct {
		name string
		op   ops.Operation
		want string
	}{
		{"deploy", ops.Operation{ID: "op1", Kind: ops.Deploy, App: "web", State: ops.Failed}, "apply the plan again with a new idempotency key"},
		{"resolution", ops.Operation{ID: "op1", Kind: ops.Resolve, App: "web", RecoveryOf: "source1", State: ops.Failed}, "brine resolve source1 --target vps"},
		{"reconcile", ops.Operation{ID: "op1", Kind: ops.Reconcile, State: ops.Failed}, "run: brine reconcile --target vps"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guidance := recoveryGuidance(flags, tc.op, events, true)
			if !strings.Contains(guidance, "stage runner_storage") || !strings.Contains(guidance, "brine doctor --target vps") || !strings.Contains(guidance, tc.want) {
				t.Fatalf("guidance %q", guidance)
			}
		})
	}
	queued := ops.Operation{ID: "op1", Kind: ops.Deploy, App: "web", State: ops.Queued}
	if guidance := recoveryGuidance(flags, queued, events, true); guidance != "" {
		t.Fatalf("guidance before failure %q", guidance)
	}
}
