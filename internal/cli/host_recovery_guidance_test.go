package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
)

func TestHostRecoveryPendingGuidancePointsToReconcile(t *testing.T) {
	failure, _ := json.Marshal(ops.FailurePayload{Code: "host_recovery_pending"})
	blocker, _ := json.Marshal(ops.RecoveryBlockerPayload{OperationID: "op2", App: "maple"})
	events := []ops.Event{{Kind: "recovery_blocker", Payload: blocker}, {Kind: "failure", Payload: failure}}
	op := ops.Operation{ID: "op1", Kind: ops.Deploy, App: "web", State: ops.Failed}
	guidance := recoveryGuidance(operationFlags{target: "vps"}, op, events, true)
	if !strings.HasSuffix(guidance, "brine reconcile --dry-run --target vps") {
		t.Fatalf("guidance %q", guidance)
	}
	other, _ := json.Marshal(ops.FailurePayload{Code: "lock_unavailable"})
	if guidance := recoveryGuidance(operationFlags{target: "vps"}, op, []ops.Event{{Kind: "failure", Payload: other}}, true); guidance != "" {
		t.Fatalf("unrelated failure guidance %q", guidance)
	}
}
