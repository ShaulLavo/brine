package jobs

import (
	"bytes"
	"context"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
)

// A completion error can mean either a lost reply or a refused transaction.
// Read it back before retaining recovery; neither path repeats a resource effect.
func (r Runner) reconcileDropCompletion(ctx context.Context, original ops.Operation, wanted ops.State, expected ops.TaskOutcome, completionErr error) error {
	store, ok := r.Store.(interface {
		ReadTaskOutcome(context.Context, string) (*ops.TaskOutcome, error)
		CompleteTask(context.Context, string, ops.State, ops.TaskOutcome) error
	})
	if !ok {
		return errors.Join(completionErr, result.New(result.DependencyMissing, nil))
	}
	current, err := r.Store.GetOperation(ctx, original.ID)
	if err != nil {
		return errors.Join(completionErr, err)
	}
	if current.Kind != original.Kind || current.Requester != original.Requester || current.SecretRef != original.SecretRef || current.RecoveryOf != original.RecoveryOf || current.IdempotencyKey != original.IdempotencyKey || current.App != original.App || current.PlanID != original.PlanID {
		return errors.Join(completionErr, result.New(result.Conflict, nil))
	}
	outcome, err := store.ReadTaskOutcome(ctx, original.ID)
	if err != nil {
		return errors.Join(completionErr, err)
	}
	if outcome != nil && current.State == wanted && outcome.Valid(current) && expected.Error == outcome.Error && bytes.Equal(expected.Receipt, outcome.Receipt) {
		return nil
	}
	if current.State != ops.Preflight || outcome != nil {
		return errors.Join(completionErr, result.New(result.Conflict, nil))
	}
	return errors.Join(completionErr, store.CompleteTask(ctx, original.ID, ops.RecoveryRequired, ops.TaskOutcome{Error: result.RecoveryRequired}))
}
