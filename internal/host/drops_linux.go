//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/dropartifact"
	"github.com/ShaulLavo/brine/internal/dropops"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

type dropOperations struct {
	service  Service
	jobs     jobs.Service
	stateDir string
}

func (o dropOperations) executor(ctx context.Context) (*dropops.Executor, error) {
	p, err := o.service.Policy.Load(ctx)
	if err != nil {
		return nil, err
	}
	policy, ok := p.Drops()
	if !ok || !policy.Enabled {
		return nil, result.New(result.PolicyRefused, nil)
	}
	pinned, err := dropops.PinRoot(policy.Root)
	if err != nil {
		return nil, err
	}
	files, err := dropops.OpenFilesystem(policy.Root, pinned)
	if err != nil {
		return nil, err
	}
	// No synthetic gateway adapter is installed here. U8/U9 must provide the
	// joined configuration/process/deny/drain adapter before live admission.
	e := &dropops.Executor{Store: o.service.Store, Jobs: o.jobs, Files: files, StateDir: o.stateDir}
	e.Config = func(ctx context.Context) (dropops.Configuration, error) { return o.configuration(ctx) }
	return e, nil
}
func (o dropOperations) configuration(ctx context.Context) (dropops.Configuration, error) {
	p, err := o.service.Policy.Load(ctx)
	if err != nil {
		return dropops.Configuration{}, err
	}
	d, ok := p.Drops()
	if !ok || !d.Enabled {
		return dropops.Configuration{}, result.New(result.PolicyRefused, nil)
	}
	head, err := o.service.Store.ReadDropGatewayHead(ctx)
	if err != nil {
		return dropops.Configuration{}, err
	}
	// Pinned target identity is read through existing inventory, never caller JSON.
	snapshot, err := o.service.Inventory.Collect(ctx)
	if err != nil {
		return dropops.Configuration{}, err
	}
	identity, err := json.Marshal(snapshot.Identity)
	if err != nil {
		return dropops.Configuration{}, err
	}
	h := sha256.Sum256(identity)
	ns, err := drop.NewNamespace(d.Zone, d.ReservedLabels)
	if err != nil {
		return dropops.Configuration{}, err
	}
	ttl, err := time.ParseDuration(d.TTL)
	if err != nil {
		return dropops.Configuration{}, err
	}
	share, err := time.ParseDuration(d.ShareTTLMax)
	if err != nil {
		return dropops.Configuration{}, err
	}
	floor := p.MinimumFreeDiskBytes()
	if floor > 1<<60 {
		return dropops.Configuration{}, result.New(result.PolicyRefused, nil)
	}
	requesterRaw, err := trustedRead(ctx, RequesterPath, 256)
	if err != nil {
		return dropops.Configuration{}, err
	}
	requester := strings.TrimSpace(string(requesterRaw))
	if !regexpRequester(requester) {
		return dropops.Configuration{}, result.New(result.PolicyRefused, nil)
	}
	return dropops.Configuration{Admission: store.DropAdmission{Requester: requester, TargetHash: "sha256:" + hex.EncodeToString(h[:]), PolicyHash: p.Hash(), GatewayRevision: head.Revision, Limits: store.DropLimits{Names: 100000, Plans: 100000, Uploads: 200, Live: d.MaxLive, Grants: 1024, Bytes: d.MaxTotalBytes, Inodes: d.MaxTotalInodes}}, Namespace: ns, Limits: dropartifact.Limits{InputBytes: d.MaxInputBytes, ExpandedBytes: d.MaxExpandedBytes, FileBytes: d.MaxExpandedBytes, Files: int(d.MaxFiles), Depth: 32, PathBytes: 1024}, TTL: ttl, ShareTTLMax: share, ReserveBytes: max(d.ReserveFreeBytes, int64(floor)), ReserveInodes: d.ReserveFreeInodes}, nil
}
func (o dropOperations) UploadPlan(ctx context.Context, a dispatch.DropUploadPlanArgs) (_ dispatch.DropPlanResult, err error) {
	defer func() { err = dropOperationFailure(err) }()
	e, err := o.executor(ctx)
	if err != nil {
		return dispatch.DropPlanResult{}, err
	}
	defer func() { _ = e.Files.Close() }()
	id, err := e.UploadPlan(ctx, store.DropUploadInput{FileName: a.FileName, Format: a.Format, Name: a.Name, InputBytes: a.InputBytes, InputSHA256: a.InputSHA256, TokenSHA256: a.TokenSHA256, Keep: a.Keep, SPA: a.SPA})
	c, configErr := e.Config(ctx)
	return dispatch.DropPlanResult{PlanID: id, Zone: c.Namespace.Zone()}, errors.Join(err, configErr)
}
func (o dropOperations) UploadApply(ctx context.Context, a dispatch.DropUploadApplyArgs) (_ jobs.Accepted, err error) {
	defer func() { err = dropOperationFailure(err) }()
	return o.jobs.Submit(ctx, ops.Intent{Kind: ops.DropUploadPrepare, SecretRef: a.PlanID}, a.IdempotencyKey)
}
func (o dropOperations) Chunk(ctx context.Context, a dispatch.DropChunkArgs) (_ dispatch.DropChunkResult, err error) {
	defer func() { err = dropOperationFailure(err) }()
	e, err := o.executor(ctx)
	if err != nil {
		return dispatch.DropChunkResult{}, err
	}
	defer func() { _ = e.Files.Close() }()
	raw, err := dispatch.DecodeDropChunkBytes(a.Data)
	if err != nil {
		return dispatch.DropChunkResult{}, err
	}
	length, err := e.Chunk(ctx, a.OperationID, o.jobs.Requester, a.Offset, raw, a.Digest)
	return dispatch.DropChunkResult{OperationID: a.OperationID, Offset: a.Offset, CommittedLength: length, Digest: a.Digest}, err
}
func (o dropOperations) Plan(ctx context.Context, a drop.PlanRequest) (_ dispatch.DropPlanResult, err error) {
	defer func() { err = dropOperationFailure(err) }()
	e, err := o.executor(ctx)
	if err != nil {
		return dispatch.DropPlanResult{}, err
	}
	defer func() { _ = e.Files.Close() }()
	p, err := e.Plan(ctx, a)
	c, configErr := e.Config(ctx)
	return dispatch.DropPlanResult{PlanID: p.ID, Zone: c.Namespace.Zone()}, errors.Join(err, configErr)
}
func (o dropOperations) Apply(ctx context.Context, a dispatch.DropApplyArgs) (_ jobs.Accepted, err error) {
	defer func() { err = dropOperationFailure(err) }()
	return o.jobs.Submit(ctx, ops.Intent{Kind: ops.DropApply, SecretRef: a.PlanID}, a.IdempotencyKey)
}
func (o dropOperations) Resolve(ctx context.Context, a dispatch.DropResolveArgs) (_ jobs.Accepted, err error) {
	defer func() { err = dropOperationFailure(err) }()
	source, err := o.service.Store.GetOperation(ctx, a.OperationID)
	if err != nil {
		return jobs.Accepted{}, err
	}
	return o.jobs.Submit(ctx, ops.Intent{Kind: ops.DropResolve, SecretRef: source.SecretRef, RecoveryOf: a.OperationID}, a.IdempotencyKey)
}
func (o dropOperations) task(ctx context.Context, op ops.Operation) (_ json.RawMessage, err error) {
	defer func() { err = dropOperationFailure(err) }()
	e, err := o.executor(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = e.Files.Close() }()
	attempt, err := o.service.Store.ReadDropAttempt(ctx, op.ID)
	if err != nil {
		return nil, err
	}
	if attempt.IsUpload {
		return e.Prepare(ctx, op)
	}
	return e.Run(ctx, op)
}

func (o dropOperations) UploadStatus(ctx context.Context, a dispatch.DropUploadStatusArgs) (_ dispatch.DropUploadProgress, err error) {
	defer func() { err = dropOperationFailure(err) }()
	op, err := o.service.Store.GetOperation(ctx, a.OperationID)
	if err != nil {
		return dispatch.DropUploadProgress{}, err
	}
	attempt, err := o.service.Store.ReadDropAttempt(ctx, op.ID)
	if err != nil || !attempt.IsUpload {
		return dispatch.DropUploadProgress{}, result.New(result.Conflict, nil)
	}
	p := dispatch.DropUploadProgress{OperationID: op.ID, PlanID: op.SecretRef, State: "starting"}
	terminalFailure := op.State == ops.RecoveryRequired || op.State == ops.Failed
	if terminalFailure {
		p.State = "recovery_required"
	}
	u, err := o.service.Store.ReadDropUpload(ctx, attempt.AttemptOperationID)
	if errors.Is(err, store.ErrNotFound) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.State, p.CommittedLength = u.State, u.CommittedLength
	if !attempt.Admitted || op.State == ops.Queued || op.State == ops.LaunchUnknown {
		p.State = "starting"
	}
	if terminalFailure {
		p.State = "recovery_required"
	}
	if p.State == "awaiting_input" {
		if _, err = o.service.Store.ReadDropUploadEvidence(ctx, attempt.AttemptOperationID, false); err != nil {
			p.State = "starting"
		}
	}
	return p, nil
}

func dropOperationFailure(err error) error {
	if errors.Is(err, store.ErrInvalid) || errors.Is(err, drop.ErrRecord) || errors.Is(err, drop.ErrName) {
		return result.New(result.InvalidUsage, err)
	}
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) || errors.Is(err, drop.ErrLifetime) || errors.Is(err, drop.ErrNameUsed) || errors.Is(err, drop.ErrNamesExhausted) {
		return result.New(result.Conflict, err)
	}
	return err
}
