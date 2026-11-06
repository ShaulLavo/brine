package dispatch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

const DropChunkLimit = 1 << 20

var dropDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type DropUploadPlanArgs struct {
	FileName    string `json:"file_name"`
	Format      string `json:"format"`
	InputBytes  int64  `json:"input_bytes"`
	InputSHA256 string `json:"input_sha256"`
	TokenSHA256 string `json:"token_sha256"`
	Name        string `json:"name"`
	Keep        bool   `json:"keep"`
	SPA         bool   `json:"spa"`
}
type DropUploadApplyArgs ApplyArgs
type DropApplyArgs ApplyArgs
type DropResolveArgs struct {
	OperationID    string `json:"operation_id"`
	IdempotencyKey string `json:"idempotency_key"`
}
type DropChunkArgs struct {
	OperationID string `json:"operation_id"`
	Offset      int64  `json:"offset"`
	Data        string `json:"data"`
	Digest      string `json:"digest"`
}
type DropPlanResult struct {
	PlanID string `json:"plan_id"`
	Zone   string `json:"zone"`
}
type DropChunkResult struct {
	OperationID     string `json:"operation_id"`
	Offset          int64  `json:"offset"`
	CommittedLength int64  `json:"committed_length"`
	Digest          string `json:"digest"`
}
type DropOperations interface {
	UploadStatus(context.Context, DropUploadStatusArgs) (DropUploadProgress, error)
	UploadPlan(context.Context, DropUploadPlanArgs) (DropPlanResult, error)
	UploadApply(context.Context, DropUploadApplyArgs) (jobs.Accepted, error)
	Chunk(context.Context, DropChunkArgs) (DropChunkResult, error)
	Plan(context.Context, drop.PlanRequest) (DropPlanResult, error)
	Apply(context.Context, DropApplyArgs) (jobs.Accepted, error)
	Resolve(context.Context, DropResolveArgs) (jobs.Accepted, error)
}

func decodeDropUploadPlan(raw json.RawMessage) (any, error) {
	f, err := strictjson.Object(raw, "file_name", "format", "input_bytes", "input_sha256", "token_sha256", "name", "keep", "spa")
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"file_name", "format", "input_sha256", "token_sha256", "name"} {
		if _, err = strictjson.Value[string](f[name]); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"keep", "spa"} {
		if _, err = strictjson.Value[bool](f[name]); err != nil {
			return nil, err
		}
	}
	if _, err = strictjson.Value[int64](f["input_bytes"]); err != nil {
		return nil, err
	}
	var a DropUploadPlanArgs
	if json.Unmarshal(raw, &a) != nil || a.InputBytes <= 0 || a.InputBytes > 64<<20 || !dropDigest.MatchString(a.InputSHA256) || !dropDigest.MatchString(a.TokenSHA256) {
		return nil, strictjson.ErrObject
	}
	if a.Format != "file" && a.Format != "tar" && a.Format != "tar+gzip" && a.Format != "zip" {
		return nil, strictjson.ErrObject
	}
	ns, _ := drop.NewNamespace("validation.invalid", nil)
	if a.Name != "" {
		if _, err = ns.Custom(a.Name, func(drop.Name) bool { return false }); err != nil {
			return nil, err
		}
	}
	return a, nil
}
func decodeDropChunk(raw json.RawMessage) (any, error) {
	f, err := strictjson.Object(raw, "operation_id", "offset", "data", "digest")
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"operation_id", "data", "digest"} {
		if _, err = strictjson.Value[string](f[name]); err != nil {
			return nil, err
		}
	}
	if _, err = strictjson.Value[int64](f["offset"]); err != nil {
		return nil, err
	}
	var a DropChunkArgs
	if json.Unmarshal(raw, &a) != nil || !jobs.ValidID(a.OperationID) || a.Offset < 0 || a.Offset >= 64<<20 || a.Offset%DropChunkLimit != 0 || !dropDigest.MatchString(a.Digest) {
		return nil, strictjson.ErrObject
	}
	if _, err = DecodeDropChunkBytes(a.Data); err != nil {
		return nil, err
	}
	return a, nil
}
func DecodeDropChunkBytes(s string) ([]byte, error) {
	if len(s) == 0 || len(s) > base64.StdEncoding.EncodedLen(DropChunkLimit) || strings.ContainsAny(s, "\r\n\t ") {
		return nil, strictjson.ErrObject
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(raw) > DropChunkLimit || len(raw) == 0 || base64.StdEncoding.EncodeToString(raw) != s {
		return nil, strictjson.ErrObject
	}
	return raw, nil
}
func decodeDropPlan(raw json.RawMessage) (any, error) {
	var r drop.PlanRequest
	err := json.Unmarshal(raw, &r)
	return r, err
}
func decodeDropUploadApply(raw json.RawMessage) (any, error) {
	v, err := decodeApply(raw)
	if err != nil {
		return nil, err
	}
	return DropUploadApplyArgs(v.(ApplyArgs)), nil
}
func decodeDropApply(raw json.RawMessage) (any, error) {
	v, err := decodeApply(raw)
	if err != nil {
		return nil, err
	}
	return DropApplyArgs(v.(ApplyArgs)), nil
}
func decodeDropResolve(raw json.RawMessage) (any, error) {
	v, err := stringFields(raw, "operation_id", "idempotency_key")
	if err != nil {
		return nil, err
	}
	a := DropResolveArgs{v[0], v[1]}
	if !jobs.ValidID(a.OperationID) || !jobs.ValidID(a.IdempotencyKey) {
		return nil, strictjson.ErrObject
	}
	return a, nil
}
func (s *Server) dropOperation(ctx context.Context, args any) (any, error) {
	if s.Drops == nil {
		return nil, result.New(result.DependencyMissing, nil)
	}
	switch a := args.(type) {
	case DropUploadStatusArgs:
		return s.Drops.UploadStatus(ctx, a)
	case DropUploadPlanArgs:
		return s.Drops.UploadPlan(ctx, a)
	case DropUploadApplyArgs:
		return s.Drops.UploadApply(ctx, a)
	case DropChunkArgs:
		return s.Drops.Chunk(ctx, a)
	case drop.PlanRequest:
		return s.Drops.Plan(ctx, a)
	case DropApplyArgs:
		return s.Drops.Apply(ctx, a)
	case DropResolveArgs:
		return s.Drops.Resolve(ctx, a)
	default:
		return nil, result.New(result.DispatchInvalidRequest, nil)
	}
}
func decodeDropPlanResult(raw json.RawMessage) (DropPlanResult, error) {
	v, err := stringFields(raw, "plan_id", "zone")
	if err != nil {
		return DropPlanResult{}, err
	}
	if !jobs.ValidPlanID(v[0]) {
		return DropPlanResult{}, strictjson.ErrObject
	}
	if _, err = drop.NewNamespace(v[1], nil); err != nil {
		return DropPlanResult{}, err
	}
	return DropPlanResult{PlanID: v[0], Zone: v[1]}, nil
}
func decodeDropChunkResult(raw json.RawMessage) (DropChunkResult, error) {
	f, err := strictjson.Object(raw, "operation_id", "offset", "committed_length", "digest")
	if err != nil {
		return DropChunkResult{}, err
	}
	var r DropChunkResult
	if json.Unmarshal(raw, &r) != nil || !jobs.ValidID(r.OperationID) || !dropDigest.MatchString(r.Digest) || r.Offset < 0 || r.Offset%DropChunkLimit != 0 || r.CommittedLength <= r.Offset || r.CommittedLength-r.Offset > DropChunkLimit {
		return r, strictjson.ErrObject
	}
	for _, key := range []string{"offset", "committed_length"} {
		if _, err = strictjson.Value[int64](f[key]); err != nil {
			return r, err
		}
	}
	return r, nil
}

type DropUploadStatusArgs struct {
	OperationID string `json:"operation_id"`
}
type DropUploadProgress struct {
	OperationID     string `json:"operation_id"`
	PlanID          string `json:"plan_id"`
	State           string `json:"state"`
	CommittedLength int64  `json:"committed_length"`
}

func decodeDropUploadStatus(raw json.RawMessage) (any, error) {
	v, err := stringFields(raw, "operation_id")
	if err != nil {
		return nil, err
	}
	if !jobs.ValidID(v[0]) {
		return nil, strictjson.ErrObject
	}
	return DropUploadStatusArgs{v[0]}, nil
}
func decodeDropUploadProgress(raw json.RawMessage) (DropUploadProgress, error) {
	f, err := strictjson.Object(raw, "operation_id", "plan_id", "state", "committed_length")
	if err != nil {
		return DropUploadProgress{}, err
	}
	var p DropUploadProgress
	if json.Unmarshal(raw, &p) != nil || !jobs.ValidID(p.OperationID) || !jobs.ValidPlanID(p.PlanID) || p.CommittedLength < 0 || p.CommittedLength > 64<<20 {
		return p, strictjson.ErrObject
	}
	if _, err = strictjson.Value[int64](f["committed_length"]); err != nil {
		return p, err
	}
	switch p.State {
	case "starting", "awaiting_input", "prepared", "recovery_required", "reaped":
		return p, nil
	default:
		return p, strictjson.ErrObject
	}
}
