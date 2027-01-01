package dispatch

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

type ApplyArgs struct {
	PlanID         string `json:"plan_id"`
	IdempotencyKey string `json:"idempotency_key"`
}
type OperationArgs struct {
	OperationID string `json:"operation_id"`
	AfterCursor uint64 `json:"after_cursor"`
}
type JobOperations interface {
	Apply(context.Context, string, string) (jobs.Accepted, error)
	Operation(context.Context, string, uint64) (jobs.Status, error)
}
type Authorization func(context.Context, Class) error

// WithJobs configures trusted host dependencies, never requester-provided code.
// Mutations remain closed when authorization is absent.
func (s *Server) WithJobs(jobs JobOperations, authorize Authorization) *Server {
	copy := *s
	copy.jobs, copy.authorize = jobs, authorize
	return &copy
}
func decodeIDAndKey(raw json.RawMessage, idField string, validID func(string) bool) (string, string, error) {
	f, err := strictjson.Object(raw, idField, "idempotency_key")
	if err != nil {
		return "", "", err
	}
	id, err := strictjson.Value[string](f[idField])
	if err != nil || !validID(id) {
		return "", "", strictjson.ErrObject
	}
	key, err := strictjson.Value[string](f["idempotency_key"])
	if err != nil || !jobs.ValidID(key) {
		return "", "", strictjson.ErrObject
	}
	return id, key, nil
}
func decodeApply(raw json.RawMessage) (any, error) {
	id, key, err := decodeIDAndKey(raw, "plan_id", jobs.ValidPlanID)
	if err != nil {
		return nil, err
	}
	return ApplyArgs{PlanID: id, IdempotencyKey: key}, nil
}
func decodeOperation(raw json.RawMessage) (any, error) {
	f, err := strictjson.Object(raw, "operation_id", "after_cursor")
	if err != nil {
		return nil, err
	}
	id, err := strictjson.Value[string](f["operation_id"])
	if err != nil || !jobs.ValidID(id) {
		return nil, strictjson.ErrObject
	}
	cursor, err := strictjson.Value[uint64](f["after_cursor"])
	if err != nil {
		return nil, err
	}
	return OperationArgs{OperationID: id, AfterCursor: cursor}, nil
}
func decodeAccepted(raw json.RawMessage) (jobs.Accepted, error) {
	f, err := strictjson.Object(raw, "status", "operation_id")
	if err != nil {
		return jobs.Accepted{}, err
	}
	status, err := strictjson.Value[string](f["status"])
	if err != nil || status != "accepted" {
		return jobs.Accepted{}, strictjson.ErrObject
	}
	id, err := strictjson.Value[string](f["operation_id"])
	if err != nil || !jobs.ValidID(id) {
		return jobs.Accepted{}, strictjson.ErrObject
	}
	return jobs.Accepted{Status: status, OperationID: id}, nil
}
func decodeStatus(raw json.RawMessage) (jobs.Status, error) {
	bad := func() (jobs.Status, error) { return jobs.Status{}, strictjson.ErrObject }
	f, err := strictjson.OptionalObject(raw, []string{"operation", "events", "next_cursor"}, []string{"outcome", "resolved_by", "lifecycle"})
	if err != nil {
		return bad()
	}
	var identity struct {
		Kind ops.Kind `json:"kind"`
	}
	if json.Unmarshal(f["operation"], &identity) != nil {
		return bad()
	}
	keys := []string{"id", "plan_id", "kind", "app", "secret_ref", "state", "created_at", "updated_at"}
	if identity.Kind.IsResolver() {
		keys = append(keys, "recovery_of")
	}
	opFields, err := strictjson.Object(f["operation"], keys...)
	if err != nil {
		return bad()
	}
	op, err := strictjson.Value[ops.Operation](f["operation"])
	if err != nil || !jobs.ValidID(op.ID) || !ops.ValidOperation(op) {
		return bad()
	}
	for _, key := range []string{"id", "plan_id", "kind", "app", "secret_ref", "state"} {
		if _, err := strictjson.Value[string](opFields[key]); err != nil {
			return bad()
		}
	}
	// Decode each timestamp as well as the object to reject null timestamps.
	for _, key := range []string{"created_at", "updated_at"} {
		if _, err := strictjson.Value[time.Time](opFields[key]); err != nil {
			return bad()
		}
	}
	raws, err := strictjson.Value[[]json.RawMessage](f["events"])
	if err != nil || len(raws) > jobs.EventPageLimit {
		return bad()
	}
	events := make([]ops.Event, 0, len(raws))
	var sequence uint64
	for _, raw := range raws {
		var header struct {
			Kind  string    `json:"kind"`
			State ops.State `json:"state"`
		}
		if json.Unmarshal(raw, &header) != nil {
			return bad()
		}
		fields := []string{"sequence", "kind", "created_at"}
		if header.State != "" {
			fields = append(fields, "state")
		}
		if header.Kind != "state" {
			fields = append(fields, "payload")
		}
		f, err := strictjson.Object(raw, fields...)
		if err != nil {
			return bad()
		}
		event, err := strictjson.Value[ops.Event](raw)
		if err != nil || event.Sequence == 0 || event.Sequence <= sequence || ops.ValidateOperationEvent(op, event) != nil {
			return bad()
		}
		if _, err := strictjson.Value[time.Time](f["created_at"]); err != nil {
			return bad()
		}
		sequence = event.Sequence
		events = append(events, event)
	}
	cursor, err := strictjson.Value[uint64](f["next_cursor"])
	if err != nil || (len(events) > 0 && cursor != sequence) {
		return bad()
	}
	var outcome *ops.TaskOutcome
	if value, ok := f["outcome"]; ok {
		parsed, err := ops.DecodeWireTaskOutcome(op, value)
		if err != nil {
			return bad()
		}
		outcome = &parsed
	}
	if op.Kind.IsTask() && op.State == ops.Succeeded && outcome == nil {
		return bad()
	}
	var resolvedBy *ops.Resolution
	if value, ok := f["resolved_by"]; ok {
		resolvedBy, err = decodeResolvedBy(op, value)
		if err != nil {
			return bad()
		}
	}
	var lifecycle plan.ChangeKind
	if value, ok := f["lifecycle"]; ok {
		lifecycle, err = strictjson.Value[plan.ChangeKind](value)
		if err != nil || lifecycle == "" || op.PlanID == "" {
			return bad()
		}
	}
	return jobs.Status{Operation: op, Events: events, NextCursor: cursor, Outcome: outcome, ResolvedBy: resolvedBy, Lifecycle: lifecycle}, nil
}

// Only a recovery_required deploy, resolve or secret_set has resolve descendants.
func decodeResolvedBy(source ops.Operation, raw json.RawMessage) (*ops.Resolution, error) {
	if source.State != ops.RecoveryRequired || source.Kind != ops.Deploy && source.Kind != ops.Resolve && source.Kind != ops.SecretSet {
		return nil, strictjson.ErrObject
	}
	if _, err := strictjson.Object(raw, "id", "state"); err != nil {
		return nil, err
	}
	r, err := strictjson.Value[ops.Resolution](raw)
	if err != nil || !jobs.ValidID(r.ID) || r.ID == source.ID || !ops.ValidState(r.State) {
		return nil, strictjson.ErrObject
	}
	return &r, nil
}
