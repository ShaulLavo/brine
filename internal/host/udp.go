package host

import (
	"context"
	"errors"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/target"
)

func (f operationFacts) udpRebuild(ctx context.Context, factsInput plan.Input) (plan.Input, error) {
	if f.recoveryPlan.UDP == nil {
		return factsInput, nil
	}
	family, err := f.service.Store.UDPOperationFamily(ctx, f.recoveryOperation.ID, f.recoveryPlan)
	if err != nil {
		return factsInput, err
	}
	_, prepared, err := plan.UnapplyUDP(factsInput.State, f.recoveryPlan, family)
	if err != nil || !prepared {
		return factsInput, err
	}
	collector, ok := f.service.Inventory.(interface {
		RebuildUDP(context.Context, plan.Plan, []string) (target.Snapshot, error)
	})
	if !ok {
		return factsInput, errors.New("UDP rebuild collector unavailable")
	}
	snapshot, err := collector.RebuildUDP(ctx, f.recoveryPlan, family)
	if err == nil {
		factsInput.UDPRebuildSnapshot = &snapshot
	}
	return factsInput, err
}
