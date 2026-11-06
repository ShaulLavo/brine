//go:build linux

package dropops

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

func (e *Executor) Run(ctx context.Context, op ops.Operation) (json.RawMessage, error) {
	if op.Kind != ops.DropApply && op.Kind != ops.DropResolve || op.State != ops.Preflight {
		return nil, refuse()
	}
	c, err := e.configuration(ctx, op.Requester)
	if err != nil {
		return nil, err
	}
	p, err := e.Store.LoadDropPlan(ctx, op.SecretRef)
	if err != nil {
		return nil, err
	}
	if p.TargetHash != c.Admission.TargetHash || p.PolicyHash != c.Admission.PolicyHash || p.Requester != op.Requester || p.GatewayRevision != c.Admission.GatewayRevision {
		return nil, refuse()
	}
	if p.ResourceClass == drop.GlobalGateway {
		return nil, result.New(result.DependencyMissing, nil)
	}
	resourceID := string(p.Incarnation)
	if p.Action == drop.ReapUpload {
		resourceID = string(p.Payload.ReapUpload.UploadID)
	}
	resource, err := lease(ctx, e.StateDir, resourceID, "resource", true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resource.Close() }()
	if p.Action != drop.Delete && p.Action != drop.TTLDispose && p.Action != drop.ReapUpload {
		if err = e.confirm(ctx, p.GatewayRevision); err != nil {
			return nil, err
		}
	}
	guard, err := e.Store.AcquireHostLock(ctx)
	if err != nil {
		return nil, err
	}
	a, err := e.Store.AdmitDropPlan(ctx, op.ID, c.Admission)
	err = errors.Join(err, guard.Release())
	if err != nil {
		return nil, err
	}
	// The immutable claim/family replaces initial expiry/version admission. Do not
	// re-admit an old plan after its own effect, and never replay a stored mutation.
	if err = e.effect(ctx, op, p, a, c); err != nil {
		return nil, err
	}
	if p.Action == drop.ReapUpload {
		return json.Marshal(drop.Receipt{OperationID: drop.OperationID(op.ID), PlanID: p.ID, Action: p.Action, AttemptOperationID: drop.OperationID(a.AttemptOperationID), RecoveryOf: drop.OperationID(a.RecoveryOf)})
	}
	h, err := e.publish(ctx, op, p)
	if err != nil {
		return nil, err
	}
	if h.OperationID != op.ID || h.Revision != p.GatewayRevision || h.State != "enabled" || h.BootID == "" {
		return nil, refuse()
	}
	r, err := e.Store.ReadDropMutationResult(ctx, op.ID)
	if err != nil {
		return nil, err
	}
	receipt := drop.Receipt{OperationID: drop.OperationID(op.ID), PlanID: p.ID, RecoveryOf: drop.OperationID(a.RecoveryOf), AttemptOperationID: drop.OperationID(a.AttemptOperationID), Action: p.Action, Name: p.Name, Incarnation: p.Incarnation, State: r.State, Visibility: r.Visibility, ExpiresAt: r.ExpiresAt, ManifestGeneration: h.Generation}
	if p.Action == drop.Share {
		receipt.GrantID, err = e.Store.ReadDropGrantResult(ctx, op.ID)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(receipt)
}
func (e *Executor) step(ctx context.Context, op ops.Operation, p drop.Plan, a store.DropAttempt, name, stage string) error {
	return e.Store.AppendDropStep(ctx, op.ID, ops.DropStepPayload{PlanID: p.ID, AttemptOperationID: a.AttemptOperationID, Action: p.Action, Incarnation: string(p.Incarnation), Step: name, Stage: stage})
}
func (e *Executor) effect(ctx context.Context, op ops.Operation, p drop.Plan, a store.DropAttempt, c Configuration) error {
	_, err := e.Store.ReadDropMutationResult(ctx, op.ID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	switch p.Action {
	case drop.Create:
		return e.create(ctx, op, p, a)
	case drop.Keep, drop.Expire:
		return e.lifetime(ctx, op, p, a)
	case drop.Share, drop.RevokeShare:
		return e.grant(ctx, op, p, a, c)
	case drop.Delete, drop.TTLDispose:
		return e.dispose(ctx, op, p, a)
	case drop.ReapUpload:
		return e.reap(ctx, op, p, a, c)
	default:
		return result.New(result.DependencyMissing, nil)
	}
}
func (e *Executor) lifetime(ctx context.Context, op ops.Operation, p drop.Plan, a store.DropAttempt) error {
	if err := e.step(ctx, op, p, a, "lifetime", "intent"); err != nil {
		return err
	}
	if err := e.Store.CommitDropLifetime(ctx, op.ID, p.StateVersion, e.now()); err != nil {
		return err
	}
	return e.step(ctx, op, p, a, "lifetime", "settled")
}
func (e *Executor) grant(ctx context.Context, op ops.Operation, p drop.Plan, a store.DropAttempt, c Configuration) error {
	if err := e.step(ctx, op, p, a, "grant", "intent"); err != nil {
		return err
	}
	if p.Action == drop.Share {
		if _, err := e.Store.CreateDropViewGrant(ctx, op.ID, p.StateVersion, e.now(), c.Admission.Limits); err != nil {
			return err
		}
	} else if err := e.Store.RevokeDropGrant(ctx, op.ID, p.StateVersion, e.now()); err != nil {
		return err
	}
	return e.step(ctx, op, p, a, "grant", "settled")
}
func (e *Executor) create(ctx context.Context, op ops.Operation, p drop.Plan, a store.DropAttempt) error {
	if err := e.step(ctx, op, p, a, "content", "intent"); err != nil {
		return err
	}
	upload := string(p.Payload.Create.UploadID)
	raw, err := e.Store.ReadDropUploadEvidence(ctx, upload, true)
	if err != nil {
		return err
	}
	var seal Seal
	if err = json.Unmarshal(raw, &seal); err != nil {
		return err
	}
	if err = e.Files.materialize(ctx, upload, string(p.Incarnation), seal); err != nil {
		return err
	}
	proof, _ := json.Marshal(struct{ UploadID, SealDigest string }{upload, hash(raw)})
	if err = e.Store.RecordDropEffect(ctx, op.ID, "content", proof); err != nil {
		return err
	}
	if err = e.step(ctx, op, p, a, "content", "settled"); err != nil {
		return err
	}
	return e.Store.CommitDropCreate(ctx, op.ID, e.now())
}
func (e *Executor) dispose(ctx context.Context, op ops.Operation, p drop.Plan, a store.DropAttempt) error {
	if err := e.step(ctx, op, p, a, "deny", "intent"); err != nil {
		return err
	}
	if err := e.Store.BeginDropDisposal(ctx, op.ID, p.StateVersion, e.now()); err != nil {
		return err
	}
	if err := e.step(ctx, op, p, a, "deny", "settled"); err != nil {
		return err
	}

	if err := e.step(ctx, op, p, a, "drain", "intent"); err != nil {
		return err
	}
	drained, err := e.drain(ctx, op, p)
	if err != nil {
		return err
	}
	if drained.OperationID != op.ID || drained.AttemptOperationID != a.AttemptOperationID || drained.Incarnation != p.Incarnation || drained.Generation == 0 || drained.BootID == "" || !jobs.ValidPlanID(drained.Digest) {
		return refuse()
	}
	raw, err := json.Marshal(drained)
	if err != nil {
		return err
	}
	if err = e.Store.RecordDropEffect(ctx, op.ID, "drain", raw); err != nil {
		return err
	}
	if err = e.step(ctx, op, p, a, "drain", "settled"); err != nil {
		return err
	}
	if err = e.step(ctx, op, p, a, "trash", "intent"); err != nil {
		return err
	}
	d, err := e.Store.ReadDropIncarnation(ctx, p.Incarnation)
	if err != nil {
		return err
	}
	sealBytes, err := e.Store.ReadDropUploadEvidence(ctx, d.UploadID, true)
	if err != nil {
		return err
	}
	var seal Seal
	if err = json.Unmarshal(sealBytes, &seal); err != nil {
		return err
	}
	if err = e.Files.dispose(ctx, d.UploadID, string(p.Incarnation), seal); err != nil {
		return err
	}
	absence, _ := json.Marshal(struct {
		SealDigest  string             `json:"seal_digest"`
		Incarnation drop.IncarnationID `json:"incarnation"`
	}{hash(sealBytes), p.Incarnation})
	if err = e.Store.RecordDropEffect(ctx, op.ID, "absence", absence); err != nil {
		return err
	}
	if err = e.step(ctx, op, p, a, "absence", "settled"); err != nil {
		return err
	}
	return e.Store.CompleteDropDisposal(ctx, op.ID)
}

func (e *Executor) publish(ctx context.Context, op ops.Operation, p drop.Plan) (store.DropGatewayHead, error) {
	if e.Gateway == nil {
		return store.DropGatewayHead{}, result.New(result.DependencyMissing, nil)
	}
	lock, err := e.Store.AcquireHostLock(ctx)
	if err != nil {
		return store.DropGatewayHead{}, err
	}
	defer func() { _ = lock.Release() }()
	return e.Gateway.Publish(ctx, op, p)
}
func (e *Executor) drain(ctx context.Context, op ops.Operation, p drop.Plan) (DrainReceipt, error) {
	if e.Gateway == nil {
		return DrainReceipt{}, result.New(result.DependencyMissing, nil)
	}
	lock, err := e.Store.AcquireHostLock(ctx)
	if err != nil {
		return DrainReceipt{}, err
	}
	defer func() { _ = lock.Release() }()
	return e.Gateway.Drain(ctx, op, p)
}
