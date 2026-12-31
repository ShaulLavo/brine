package apply

import (
	"context"
	"errors"

	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
)

// GenerationRoutes delegates complete-candidate validation and reload-only
// publication to Caddy. Site must use the current verified operator policy.
type GenerationRoutes struct {
	Manager *caddy.Manager
	Main    caddy.MainConfig
	Site    func(policy.Desired, target.Port) (caddy.Site, error)
}

func (r GenerationRoutes) Publish(ctx context.Context, before caddy.State, p plan.Plan, d policy.Desired) (caddy.Result, error) {
	if r.Manager == nil || r.Main == nil || r.Site == nil {
		return caddy.Result{}, errors.New("apply: Caddy adapters required")
	}
	site, err := r.Site(d, p.HostPort)
	if err != nil {
		return caddy.Result{}, err
	}
	return r.Manager.Apply(ctx, r.Main, before, caddy.Put(site))
}
func (r GenerationRoutes) Restore(ctx context.Context, installed, previous caddy.State) error {
	if r.Manager == nil || r.Main == nil {
		return errors.New("apply: Caddy adapters required")
	}
	return r.Manager.Restore(ctx, r.Main, installed, previous)
}

func (r GenerationRoutes) Interrupted(ctx context.Context, committed caddy.State, p plan.Plan, d policy.Desired) (installed, previous caddy.State, err error) {
	if r.Manager == nil || r.Main == nil || r.Site == nil {
		return installed, previous, errors.New("apply: Caddy adapters required")
	}
	site, err := r.Site(d, p.HostPort)
	if err != nil {
		return installed, previous, err
	}
	return r.Manager.Interrupted(ctx, r.Main, committed, site)
}

func (r GenerationRoutes) Withdraw(ctx context.Context, before caddy.State, app string) (caddy.Result, error) {
	if r.Manager == nil || r.Main == nil {
		return caddy.Result{}, errors.New("apply: Caddy adapters required")
	}
	return r.Manager.Apply(ctx, r.Main, before, caddy.Remove(spec.Name(app)))
}
func (r GenerationRoutes) SettleWithdrawal(ctx context.Context, before, observed caddy.State, app string) error {
	if r.Manager == nil || r.Main == nil {
		return errors.New("apply: Caddy adapters required")
	}
	return r.Manager.SettleWithdrawal(ctx, r.Main, before, observed, spec.Name(app))
}
