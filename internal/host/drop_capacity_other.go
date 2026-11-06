//go:build !linux

package host

import (
	"context"

	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

func (Service) adjustDropCapacity(_ context.Context, p policy.Policy, _ *target.Snapshot) error {
	if d, ok := p.Drops(); ok && d.Enabled {
		return result.New(result.DependencyMissing, nil)
	}
	return nil
}
