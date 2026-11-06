package ops

import (
	"encoding/json"
	"slices"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

func (k Kind) IsDrop() bool { return k == DropUploadPrepare || k == DropApply || k == DropResolve }

// DropStepPayload is reference-only journal intent or settlement. It is not
// filesystem evidence. The store additionally joins the original attempt.
type DropStepPayload struct {
	PlanID             string      `json:"plan_id"`
	AttemptOperationID string      `json:"attempt_operation_id"`
	Action             drop.Action `json:"action"`
	Incarnation        string      `json:"incarnation"`
	Step               string      `json:"step"`
	Stage              string      `json:"stage"`
}

func decodeDropStep(raw []byte) (DropStepPayload, error) {
	var p DropStepPayload
	values, err := strictjson.Object(raw, "plan_id", "attempt_operation_id", "action", "incarnation", "step", "stage")
	if err != nil {
		return p, ErrInvalidEvent
	}
	for _, value := range values {
		if _, err := strictjson.Value[string](value); err != nil {
			return p, ErrInvalidEvent
		}
	}
	if json.Unmarshal(raw, &p) != nil || !planID.MatchString(p.PlanID) || !operationID.MatchString(p.AttemptOperationID) {
		return p, ErrInvalidEvent
	}
	if _, err := p.Action.ResourceClass(); err != nil {
		return p, ErrInvalidEvent
	}
	scoped := p.Action != drop.ReapUpload && p.Action != drop.GatewayEnable && p.Action != drop.GatewayDisable
	if scoped {
		if _, err := drop.ParseIncarnation(p.Incarnation); err != nil {
			return p, ErrInvalidEvent
		}
	} else if p.Incarnation != "" {
		return p, ErrInvalidEvent
	}
	if !validDropStep(p.Action, p.Step) || !slices.Contains([]string{"intent", "settled", "unknown"}, p.Stage) {
		return p, ErrInvalidEvent
	}
	return p, nil
}

func validateDropEvent(op Operation, e Event) error {
	p, err := decodeDropStep(e.Payload)
	if err != nil || op.Kind == DropUploadPrepare || op.State != Preflight || p.PlanID != op.SecretRef || op.Kind == DropApply && p.AttemptOperationID != op.ID {
		return ErrInvalidEvent
	}
	return nil
}

func validDropStep(action drop.Action, step string) bool {
	if step == "admission" {
		return true
	}
	if step == "manifest" {
		return action != drop.ReapUpload
	}
	switch action {
	case drop.Create:
		return step == "claim" || step == "content" || step == "grant"
	case drop.Share, drop.RevokeShare:
		return step == "grant"
	case drop.Keep, drop.Expire:
		return step == "lifetime"
	case drop.Delete, drop.TTLDispose:
		return slices.Contains([]string{"deny", "drain", "trash", "absence"}, step)
	case drop.Publish:
		return step == "visibility"
	case drop.ReapUpload:
		return step == "trash" || step == "absence"
	case drop.GatewayEnable, drop.GatewayDisable:
		return step == "gateway"
	default:
		return false
	}
}
