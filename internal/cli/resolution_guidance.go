package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ShaulLavo/brine/internal/ops"
)

func recoveryGuidance(f operationFlags, op ops.Operation, events []ops.Event, complete bool) string {
	if op.State == ops.LaunchUnknown {
		return fmt.Sprintf("Operation %s launch outcome is not known; do not relaunch. Inspect launch uncertainty with: %s", op.ID, f.command("reconcile", "--dry-run"))
	}
	if op.State == ops.Failed && hostRecoveryPending(events) {
		return hostRecoveryGuidance(f, op)
	}
	if stage := workerStartStage(events); op.State == ops.Failed && stage != "" {
		return workerStartGuidance(f, op, stage)
	}
	if op.State == ops.RolledBack && previousLeftStopped(events) {
		return "The previous release was left stopped because the policy doesn't allow it. Allow it again and run: " + f.command("start", op.App) + " Or deploy a version that the policy allows."
	}
	note := ""
	if complete && lifecycleReceipt(op, events) {
		note = "Resolve never starts or stops an app. A start or restart needs it running first: " + f.command("start", op.App) + " After a stop it may still be running; stop it with: " + f.command("stop", op.App)
	}
	if op.State == ops.Succeeded && op.Kind == ops.Resolve {
		return note
	}
	if op.State != ops.RecoveryRequired {
		return ""
	}
	if op.Kind == ops.Reconcile {
		return "Inspect affected app operation status; preview remaining recovery with: " + f.command("reconcile", "--dry-run")
	}
	if complete && resolutionPrefixSupported(op, events) {
		return strings.TrimSpace("Inspect supported recovery with: " + f.command("resolve", op.ID) + " " + note)
	}
	return "Inspect the full recorded history and live app state; supported automatic resolution is not established for this receipt."
}

// lifecycleReceipt reports a start, restart or stop. One that ends at preflight
// does not show its command.
func lifecycleReceipt(op ops.Operation, events []ops.Event) bool {
	for _, event := range events {
		var step ops.StepPayload
		if event.Kind == "step" && json.Unmarshal(event.Payload, &step) == nil && step.Step != "preflight" {
			return step.Step == "stop_unit" || step.Step == "reload_units"
		}
	}
	return op.PlanID != ""
}

// familyGuidance never suggests a resolve the host would refuse. A settled or
// active member fences the whole family; a recovery_required member is the
// newer receipt to inspect. Only a failed latest member leaves the source's
// own guidance in force.
func familyGuidance(f operationFlags, r ops.Resolution, own string) string {
	switch {
	case resolutionSettled(r.State):
		return ""
	case r.State == ops.Failed:
		return own
	default:
		return "Inspect the newer resolution with: " + f.command("status", "--operation", r.ID)
	}
}

// This is journal eligibility, not a live-state safety assessment. Status only
// offers inspection for a complete supported prefix; diagnose has no prefix
// evidence and therefore directs the operator to status instead.
func resolutionPrefixSupported(op ops.Operation, events []ops.Event) bool {
	if op.State != ops.RecoveryRequired || op.Kind != ops.Deploy && op.Kind != ops.SecretSet && op.Kind != ops.Resolve {
		return false
	}
	if op.Kind == ops.SecretSet || op.Kind == ops.Resolve && op.PlanID == "" {
		name := ""
		for _, event := range events {
			if event.Kind != "secret_version" {
				continue
			}
			var version ops.SecretVersionPayload
			if ops.ValidateEvent(event) != nil || json.Unmarshal(event.Payload, &version) != nil || !strings.HasPrefix(version.Name, "brine."+op.App+"."+op.SecretRef+".v") || name != "" && name != version.Name {
				return false
			}
			name = version.Name
		}
		return name != ""
	}
	var validPrefix bool
	events, _, validPrefix = ops.InspectionPrefix(events)
	if !validPrefix {
		return false
	}
	paths := [][]string{
		{"preflight", "stop_unit", "reload_units", "start_unit", "check_direct", "check_udp"},
		{"preflight", "reload_units", "start_unit", "check_direct", "check_udp"},
		{"preflight", "pull_image", "verify_image", "ensure_secrets", "stage_unit", "quiesce_old", "install_unit", "reload_units", "start_unit", "check_direct", "publish_route", "check_routed", "commit"},
		{"preflight", "withdraw_route", "stop_unit", "remove_unit", "reload_units", "retire_app"},
		{"preflight", "prepare_udp", "withdraw_route", "stop_unit", "remove_unit", "reload_units", "check_udp_retired", "retire_app"},
	}
	for _, path := range paths {
		index := 0
		last := ""
		valid := true
		for _, event := range events {
			if event.Kind != "step" {
				continue
			}
			var step ops.StepPayload
			if ops.ValidateEvent(event) != nil || json.Unmarshal(event.Payload, &step) != nil || index >= len(path) || step.Step != path[index] {
				valid = false
				break
			}
			last = step.Step
			switch step.Outcome {
			case "completed":
				index++
			case "intent", "unknown":
			case "failed":
				// A removal repeats a failed effect after the same live checks.
				valid = valid && slices.Contains(path, "retire_app") && step.Step != "preflight"
			default:
				valid = false
			}
		}
		if valid && last != "" && last != "publish_route" && last != "check_routed" {
			return true
		}
	}
	return false
}

// previousLeftStopped reports a rollback that settled after a refused start.
func previousLeftStopped(events []ops.Event) bool {
	var start ops.StepPayload
	for _, event := range events {
		var step ops.StepPayload
		if event.Kind == "step" && json.Unmarshal(event.Payload, &step) == nil && step.Step == "rollback_start" {
			start = step
		}
	}
	return start.Code == "effect_refused"
}

func hostRecoveryPending(events []ops.Event) bool {
	return slices.ContainsFunc(events, func(event ops.Event) bool {
		var failure ops.FailurePayload
		return event.Kind == "failure" && json.Unmarshal(event.Payload, &failure) == nil && failure.Code == "host_recovery_pending"
	})
}

// workerStartStage returns the refused stage of a worker that never started.
func workerStartStage(events []ops.Event) string {
	for _, event := range events {
		var failure ops.FailurePayload
		if event.Kind == "failure" && json.Unmarshal(event.Payload, &failure) == nil && failure.Code == ops.WorkerStartFailed {
			return failure.Stage
		}
	}
	return ""
}

// workerStartGuidance explains a worker that exited before its runner started.
// Nothing changed, so the retry is the same request under a new key.
func workerStartGuidance(f operationFlags, op ops.Operation, stage string) string {
	refused := "The operation worker could not start (stage " + stage + "), so this operation changed nothing. Check target readiness with: " + f.command("doctor") + " Then "
	switch op.Kind {
	case ops.Reconcile:
		return refused + "run: " + f.command("reconcile")
	case ops.Resolve:
		return refused + "retry the resolution with a new idempotency key: " + f.command("resolve", op.RecoveryOf)
	default:
		return refused + "apply the plan again with a new idempotency key."
	}
}

// hostRecoveryGuidance names the retry for the refused operation's kind. A
// refused resolution is retried against its original source, never applied.
func hostRecoveryGuidance(f operationFlags, op ops.Operation) string {
	refused := "Another app or a host-wide job needs recovery, so this operation changed nothing. Preview host recovery with: " + f.command("reconcile", "--dry-run") + " Then run: " + f.command("reconcile") + " After the reconcile operation succeeds, "
	if op.Kind == ops.Resolve {
		return refused + "retry the resolution with a new idempotency key: " + f.command("resolve", op.RecoveryOf)
	}
	return refused + "apply the plan again with a new idempotency key, or review a fresh plan if apply reports it stale."
}
