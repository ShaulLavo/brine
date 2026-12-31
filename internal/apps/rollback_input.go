package apps

import (
	"context"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
)

// rollbackInput authorizes a recorded release under the current policy. The
// recorded app, image and secret versions stay exact, and so does a recorded
// UDP endpoint. Apply rebuilds the plan under the same policy.
func (s Service) rollbackInput(ctx context.Context, in plan.Input, selected plan.Plan) (plan.Input, error) {
	if s.LoadPolicy == nil {
		return in, result.New(result.DependencyMissing, nil)
	}
	pol, err := s.LoadPolicy(ctx)
	if err != nil {
		return in, err
	}
	in.Desired, err = policy.Normalize(in.Desired.App(), pol)
	if err != nil {
		return in, err
	}
	if selected.UDP != nil && selected.UDP.Next != nil {
		endpoint := selected.UDP.Next.Endpoint
		in.UDPExact = &endpoint
	}
	return in, nil
}
