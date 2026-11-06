package ops

import (
	"encoding/json"
	"slices"

	"github.com/ShaulLavo/brine/internal/strictjson"
)

// DropUploadPayload journals upload preparation, not a serving or gateway grant.
type DropUploadPayload struct {
	PlanID   string `json:"plan_id"`
	UploadID string `json:"upload_id"`
	Step     string `json:"step"`
	Stage    string `json:"stage"`
}

func decodeDropUploadEvent(raw []byte) (DropUploadPayload, error) {
	p := DropUploadPayload{}
	f, err := strictjson.Object(raw, "plan_id", "upload_id", "step", "stage")
	if err != nil {
		return p, ErrInvalidEvent
	}
	for _, value := range f {
		if _, err := strictjson.Value[string](value); err != nil {
			return p, ErrInvalidEvent
		}
	}
	if json.Unmarshal(raw, &p) != nil || !planID.MatchString(p.PlanID) || !operationID.MatchString(p.UploadID) || !slices.Contains([]string{"files", "seal", "preparation"}, p.Step) || !slices.Contains([]string{"intent", "settled", "unknown"}, p.Stage) {
		return p, ErrInvalidEvent
	}
	return p, nil
}
func validateDropUploadEvent(op Operation, e Event) error {
	p, err := decodeDropUploadEvent(e.Payload)
	if err != nil || op.Kind != DropUploadPrepare && op.Kind != DropResolve || p.PlanID != op.SecretRef || op.Kind == DropUploadPrepare && p.UploadID != op.ID {
		return ErrInvalidEvent
	}
	return nil
}
