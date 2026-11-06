//go:build linux

package dropops

import (
	"context"
	"encoding/json"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
)

func (e *Executor) Plan(ctx context.Context, r drop.PlanRequest) (drop.Plan, error) {
	// Marshal validates the complete closed union, including programmatic callers.
	if _, err := json.Marshal(r); err != nil {
		return drop.Plan{}, err
	}
	c, err := e.configuration(ctx, e.Jobs.Requester)
	if err != nil {
		return drop.Plan{}, err
	}
	if r.Action == drop.Publish {
		return drop.Plan{}, result.New(result.PolicyRefused, nil)
	}
	if r.Action == drop.GatewayEnable || r.Action == drop.GatewayDisable {
		return drop.Plan{}, result.New(result.DependencyMissing, nil)
	}
	if r.Action != drop.Delete && r.Action != drop.TTLDispose && r.Action != drop.ReapUpload {
		if err = e.confirm(ctx, c.Admission.GatewayRevision); err != nil {
			return drop.Plan{}, err
		}
	}
	class, _ := r.Action.ResourceClass()
	p := drop.Plan{Action: r.Action, Name: r.Name, Incarnation: r.Incarnation, ResourceClass: class, GatewayRevision: c.Admission.GatewayRevision, Requester: c.Admission.Requester, TargetHash: c.Admission.TargetHash, PolicyHash: c.Admission.PolicyHash, Origin: drop.CLI, CreatedAt: c.Admission.Now, ExpiresAt: c.Admission.Now.Add(drop.PlanTTL)}
	if err = e.planPayload(ctx, &p, r, c); err != nil {
		return drop.Plan{}, err
	}
	p, err = drop.NewPlan(p)
	if err != nil {
		return p, err
	}
	_, err = e.Store.SaveDropPlan(ctx, p, c.Admission.Limits)
	return p, err
}
func (e *Executor) planPayload(ctx context.Context, p *drop.Plan, r drop.PlanRequest, c Configuration) error {
	if r.Action == drop.Create {
		receipt, err := e.Store.ReadDropPreparationReceipt(ctx, string(r.UploadID))
		if err != nil {
			return err
		}
		u, err := e.Store.ReadDropUpload(ctx, string(r.UploadID))
		if err != nil || u.Preparation == nil {
			return refuse()
		}
		if r.Name != "" && r.Name != receipt.Name {
			return refuse()
		}
		p.Name, p.Incarnation, p.TreeDigest, p.StateVersion = receipt.Name, receipt.Incarnation, receipt.TreeDigest, 1
		p.Payload.Create = &drop.CreateInput{UploadID: r.UploadID, PreparationDigest: u.PreparationDigest, TokenSHA256: r.TokenSHA256, Keep: r.Keep, SPA: r.SPA}
		return nil
	}
	if r.Action == drop.ReapUpload {
		p.Payload.ReapUpload = &drop.ReapUploadInput{UploadID: r.UploadID}
		return nil
	}
	d, err := e.Store.ReadDropIncarnation(ctx, r.Incarnation)
	if err != nil || d.Name != r.Name {
		return refuse()
	}
	p.StateVersion = d.StateVersion
	if r.Action == drop.Share {
		if r.GrantTTL > c.ShareTTLMax {
			return refuse()
		}
		p.Payload.Share = &drop.ShareInput{TokenSHA256: r.TokenSHA256, GrantTTL: r.GrantTTL}
	}
	if r.Action == drop.RevokeShare {
		p.Payload.RevokeShare = &drop.RevokeShareInput{GrantID: r.GrantID}
	}
	return nil
}
func (e *Executor) Apply(ctx context.Context, id, key string) (jobs.Accepted, error) {
	p, err := e.Store.LoadDropPlan(ctx, id)
	if err != nil {
		return jobs.Accepted{}, err
	}
	if p.Requester != e.Jobs.Requester {
		return jobs.Accepted{}, refuse()
	}
	return e.Jobs.Submit(ctx, ops.Intent{Kind: ops.DropApply, SecretRef: id}, key)
}
func (e *Executor) Resolve(ctx context.Context, id, key string) (jobs.Accepted, error) {
	source, err := e.Store.GetOperation(ctx, id)
	if err != nil {
		return jobs.Accepted{}, err
	}
	if source.Requester != e.Jobs.Requester || source.State != ops.RecoveryRequired || source.Kind != ops.DropApply && source.Kind != ops.DropResolve && source.Kind != ops.DropUploadPrepare {
		return jobs.Accepted{}, refuse()
	}
	return e.Jobs.Submit(ctx, ops.Intent{Kind: ops.DropResolve, SecretRef: source.SecretRef, RecoveryOf: source.ID}, key)
}
