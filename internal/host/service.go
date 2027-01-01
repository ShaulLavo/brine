// Package host composes the enrolled deployment engine without presentation code.
package host

import (
	"context"
	"errors"
	"slices"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

type PolicyLoader interface {
	Load(context.Context) (policy.Policy, error)
}
type ImageResolver interface {
	Resolve(context.Context, spec.ImageReference, target.Platform) (plan.Image, error)
}
type Service struct {
	Data      PersistentFacts
	Store     *store.Store
	Inventory dispatch.Inventory
	Policy    PolicyLoader
	Images    ImageResolver
	Requester string
}

func (s Service) Authorize(ctx context.Context, class dispatch.Class) error {
	if s.Requester == "" {
		return result.New(result.DispatchOperationRefused, nil)
	}
	if s.Store == nil {
		return result.New(result.DependencyMissing, nil)
	}
	if class == dispatch.Mutating {
		if s.Policy == nil {
			return result.New(result.DependencyMissing, nil)
		}
		if _, err := s.Policy.Load(ctx); err != nil {
			var refused *policy.Refusal
			if errors.As(err, &refused) {
				return err
			}
			return result.New(result.DependencyMissing, err)
		}
	}
	return nil
}

func (s Service) Plan(ctx context.Context, app spec.App) (dispatch.Planned, error) {
	if s.Requester == "" {
		return dispatch.Planned{}, result.New(result.DispatchOperationRefused, nil)
	}
	if s.Store == nil || s.Inventory == nil || s.Policy == nil || s.Images == nil {
		return dispatch.Planned{}, result.New(result.DependencyMissing, nil)
	}
	lock, err := s.Store.AcquireHostLock(ctx)
	if err != nil {
		return dispatch.Planned{}, err
	}
	defer lock.Release()
	facts, err := s.collectFacts(ctx, app, true)
	if err != nil {
		return dispatch.Planned{}, err
	}
	p, err := plan.Build(facts.Input)
	if err != nil {
		return dispatch.Planned{}, err
	}
	id, err := s.Store.SavePlan(ctx, p, facts.Input.Desired)
	summary := dispatch.Planned{PlanID: id, Kind: p.Kind, Diff: p.Diff, Conflicts: p.Conflicts, SchemaArtifacts: p.SchemaArtifacts}
	return summary, err
}

type planCollector interface {
	CollectPlan(context.Context, string) (target.Snapshot, error)
}

func (s Service) collectSnapshot(ctx context.Context, app string, planning bool) (target.Snapshot, error) {
	if planning && app != "" {
		if scoped, ok := s.Inventory.(planCollector); ok {
			return scoped.CollectPlan(ctx, app)
		}
	}
	return s.Inventory.Collect(ctx)
}

func (s Service) facts(ctx context.Context, app spec.App) (apply.Facts, error) {
	return s.collectFacts(ctx, app, false)
}

func (s Service) collectFacts(ctx context.Context, app spec.App, planning bool) (apply.Facts, error) {
	var out apply.Facts
	if s.Store == nil || s.Inventory == nil || s.Policy == nil || s.Images == nil {
		return out, result.New(result.DependencyMissing, nil)
	}
	pol, err := s.Policy.Load(ctx)
	if err != nil {
		var refused *policy.Refusal
		if errors.As(err, &refused) {
			return out, err
		}
		return out, result.New(result.DependencyMissing, err)
	}
	d, err := policy.Normalize(app, pol)
	if err != nil {
		return out, err
	}
	snap, err := s.collectSnapshot(ctx, string(d.Name), planning)
	if err != nil {
		return out, err
	}
	if snap.Generation.Status != target.KnownStatus || snap.Generation.Value == nil {
		return out, result.New(result.Conflict, nil)
	}
	state, err := s.Store.LoadBrineState(ctx, snap.Identity, *snap.Generation.Value)
	if err != nil {
		return out, err
	}
	image, err := s.Images.Resolve(ctx, d.Image, target.Platform{OS: "linux", Arch: snap.Arch})
	if err != nil {
		return out, err
	}
	if len(d.Databases) > 0 {
		observation := target.Observation[[]target.PersistentDatabase]{Status: target.Unknown}
		if s.Data != nil {
			observation, err = s.Data.Collect(ctx, d)
			if err != nil {
				return out, err
			}
		}
		snap.PersistentData = &observation
	}
	out.Input = plan.Input{Desired: d, Snapshot: snap, State: state, Image: image}
	out.PreviousRefused = previousRefused(state, d.Name, pol)
	out.Routing, err = routingFacts(state, snap)
	if err != nil {
		return out, err
	}
	return out, nil
}

type Executor struct {
	Service Service
	Engine  apply.Executor
}

func (e Executor) Run(ctx context.Context, id string, p plan.Plan, d policy.Desired) error {
	if err := plan.ValidateUDPExecution(p, d); err != nil {
		return result.New(result.Conflict, err)
	}
	if p.Lifecycle == plan.PrepareData {
		return e.runDataPreparation(ctx, id, p, d)
	}
	engine := e.Engine
	engine.Facts = operationFacts{service: e.Service, desired: d, removal: p.Lifecycle == plan.RemoveApp, recoveryPlan: p, recoveryOperation: ops.Operation{ID: id}}
	return engine.Run(ctx, id, p, d)
}

// App reconstructs the strict spec input, not a policy authorization.
func App(d policy.Desired) spec.App { return d.App() }

type releases struct{ *store.Store }

func (r releases) CurrentRelease(ctx context.Context, app string) (apply.Release, bool, error) {
	release, err := r.Store.CurrentRelease(ctx, app)
	if errors.Is(err, store.ErrNotFound) {
		return release, false, nil
	}
	return release, err == nil, err
}

func previousRefused(state plan.BrineState, app spec.Name, pol policy.Policy) bool {
	return slices.ContainsFunc(state.Releases, func(release plan.CurrentRelease) bool {
		if release.App != string(app) {
			return false
		}
		_, err := policy.Normalize(release.Desired.App(), pol)
		return err != nil
	})
}

// deploymentSite reads the policy again when the route is published.
func deploymentSite(loader PolicyLoader) func(context.Context, policy.Desired, target.Port, caddy.State) (caddy.Site, error) {
	return func(ctx context.Context, d policy.Desired, port target.Port, committed caddy.State) (caddy.Site, error) {
		if port > 65535 {
			return caddy.Site{}, result.New(result.Conflict, nil)
		}
		p, err := loader.Load(ctx)
		if err != nil {
			return caddy.Site{}, err
		}
		return caddy.DeploymentSite(App(d), p, spec.Port(port), committed)
	}
}

// routingFacts describes routes that are already deployed, so today's policy
// does not decide whether they may stay. The planner compares each recorded file
// hash with the live files, and Caddy publication compares the rendered bytes.
func routingFacts(state plan.BrineState, snapshot target.Snapshot) (caddy.State, error) {
	routing := caddy.State{Files: map[string]string{}, Sites: map[string]caddy.Site{}}
	for _, release := range state.Releases {
		if release.HostPort > 65535 {
			return caddy.State{}, result.New(result.Conflict, nil)
		}
		site, err := caddy.CommittedSite(release.Desired, spec.Port(release.HostPort))
		if err != nil {
			return caddy.State{}, err
		}
		routing.Files[release.CaddyFile.Name] = release.CaddyFile.Hash
		routing.Sites[release.CaddyFile.Name] = site
	}
	if snapshot.CaddyConfig.Status == target.Absent {
		return routing, nil
	}
	if snapshot.CaddyConfig.Status != target.KnownStatus || snapshot.CaddyConfig.Value == nil {
		return caddy.State{}, result.New(result.Conflict, nil)
	}
	routing.Generation = snapshot.CaddyConfig.Value.Generation
	return routing, nil
}
