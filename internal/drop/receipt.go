package drop

import (
	"encoding/json"
	"time"
)

const MaxReceiptBytes = 8 << 10

// Receipt carries no capability bytes. Task composition must additionally bind
// its kind, plan, operation and resolver family against protected store rows.
type Receipt struct {
	GrantID            GrantID       `json:"grant_id,omitempty"`
	OperationID        OperationID   `json:"operation_id"`
	PlanID             string        `json:"plan_id"`
	RecoveryOf         OperationID   `json:"recovery_of,omitempty"`
	AttemptOperationID OperationID   `json:"attempt_operation_id"`
	Action             Action        `json:"action"`
	Incarnation        IncarnationID `json:"incarnation,omitempty"`
	Name               Name          `json:"name,omitempty"`
	State              State         `json:"state,omitempty"`
	Visibility         Visibility    `json:"visibility,omitempty"`
	ExpiresAt          *time.Time    `json:"expires_at,omitempty"`
	ManifestGeneration uint64        `json:"manifest_generation"`
}

type receiptWire Receipt

func (r Receipt) valid() bool {
	if !operationIDPattern.MatchString(string(r.OperationID)) || !digestValid(r.PlanID) {
		return false
	}
	if _, err := r.Action.ResourceClass(); err != nil {
		return false
	}
	if r.Action == Share {
		if !validRandomID(string(r.GrantID), 'g') {
			return false
		}
	} else if r.GrantID != "" {
		return false
	}
	if !r.validFamilyShape() {
		return false
	}
	if !r.Action.incarnationScoped() {
		return r.Name == "" && r.Incarnation == "" && r.State == "" && r.Visibility == "" && r.ExpiresAt == nil
	}
	if !identityPair(r.Name, r.Incarnation) || !r.Visibility.valid() || r.ManifestGeneration == 0 {
		return false
	}
	if r.ExpiresAt != nil && !validRecordTime(*r.ExpiresAt) {
		return false
	}
	if r.Action == Delete || r.Action == TTLDispose {
		return r.State == Disposed && r.ExpiresAt == nil
	}
	if r.Action == Keep && r.ExpiresAt != nil || r.Action == Expire && r.ExpiresAt == nil {
		return false
	}
	if r.Action == Publish && r.Visibility != Public {
		return false
	}
	return r.State == Live
}

// This checks shape only. RecoveryOf may name a previous resolver, while the
// stable AttemptOperationID always names the original admitted effect owner.
// Actual ancestry, kind, input and single-active-family checks belong to U7.
func (r Receipt) validFamilyShape() bool {
	if !operationIDPattern.MatchString(string(r.AttemptOperationID)) {
		return false
	}
	if r.RecoveryOf == "" {
		return r.AttemptOperationID == r.OperationID
	}
	return operationIDPattern.MatchString(string(r.RecoveryOf)) && r.RecoveryOf != r.OperationID && r.AttemptOperationID != r.OperationID
}

func (r Receipt) MarshalJSON() ([]byte, error) {
	if !r.valid() {
		return nil, ErrRecord
	}
	raw, err := json.Marshal(receiptWire(r))
	if err != nil || len(raw) > MaxReceiptBytes {
		return nil, ErrRecord
	}
	return raw, nil
}

func DecodeReceipt(raw []byte) (Receipt, error) {
	value, err := decodeRecord[receiptWire](raw, MaxReceiptBytes, []string{"operation_id", "plan_id", "attempt_operation_id", "action", "manifest_generation"}, []string{"grant_id", "recovery_of", "incarnation", "name", "state", "visibility", "expires_at"})
	if err != nil || !Receipt(value).valid() {
		return Receipt{}, ErrRecord
	}
	return Receipt(value), nil
}

func (r *Receipt) UnmarshalJSON(raw []byte) error {
	value, err := DecodeReceipt(raw)
	if err == nil {
		*r = value
	}
	return err
}
