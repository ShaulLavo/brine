package dispatch

import (
	"context"
	"encoding/json"

	"github.com/ShaulLavo/brine/internal/jobs"
)

type ResolveArgs struct {
	OperationID    string `json:"operation_id"`
	IdempotencyKey string `json:"idempotency_key"`
}
type ResolutionJobs interface {
	Resolve(context.Context, string, string) (jobs.Accepted, error)
}

func decodeResolve(raw json.RawMessage) (any, error) {
	id, key, err := decodeIDAndKey(raw, "operation_id", jobs.ValidID)
	if err != nil {
		return nil, err
	}
	return ResolveArgs{OperationID: id, IdempotencyKey: key}, nil
}
