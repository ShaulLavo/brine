package ops

import (
	"encoding/json"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

// DropPreparationReceipt binds a completed upload to its protected immutable seal.
// It is not a serving, process, gateway or configuration receipt.
type DropPreparationReceipt struct {
	UploadID           string             `json:"upload_id"`
	RecoveryOf         string             `json:"recovery_of"`
	AttemptOperationID string             `json:"attempt_operation_id"`
	OperationID        string             `json:"operation_id"`
	PlanID             string             `json:"plan_id"`
	PreparationDigest  string             `json:"preparation_digest"`
	SealDigest         string             `json:"seal_digest"`
	TreeDigest         string             `json:"tree_digest"`
	Name               drop.Name          `json:"name"`
	Incarnation        drop.IncarnationID `json:"incarnation"`
}

func DecodeDropPreparationReceipt(raw []byte) (DropPreparationReceipt, error) {
	var p DropPreparationReceipt
	fields, err := strictjson.Object(raw, "upload_id", "recovery_of", "attempt_operation_id", "operation_id", "plan_id", "preparation_digest", "seal_digest", "tree_digest", "name", "incarnation")
	if err != nil || json.Unmarshal(raw, &p) != nil || !operationID.MatchString(p.OperationID) {
		return p, ErrInvalidEvent
	}
	for _, value := range fields {
		if _, err := strictjson.Value[string](value); err != nil {
			return p, ErrInvalidEvent
		}
	}
	if !operationID.MatchString(p.UploadID) || p.AttemptOperationID != p.UploadID || p.RecoveryOf == "" && p.OperationID != p.UploadID || p.RecoveryOf != "" && (!operationID.MatchString(p.RecoveryOf) || p.OperationID == p.UploadID || p.RecoveryOf == p.OperationID) {
		return p, ErrInvalidEvent
	}
	for _, h := range []string{p.PlanID, p.PreparationDigest, p.SealDigest, p.TreeDigest} {
		if !planID.MatchString(h) {
			return p, ErrInvalidEvent
		}
	}
	ns, err := drop.NewNamespace("validation.invalid", nil)
	if err != nil {
		return p, err
	}
	if _, err = ns.Custom(string(p.Name), func(drop.Name) bool { return false }); err != nil {
		return p, ErrInvalidEvent
	}
	if _, err = drop.ParseIncarnation(string(p.Incarnation)); err != nil {
		return p, ErrInvalidEvent
	}
	return p, nil
}
