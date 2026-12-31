package cli

import (
	"context"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
)

// journalReview is what the host still recognizes of an earlier invocation.
type journalReview struct {
	plans map[string]*dispatch.Planned
	// retired means the journal is settled history from another policy.
	retired bool
	// observed is the step whose operation observation failed, or -1.
	observed int
}

// reviewDeploymentJournal binds every journaled plan and operation to this app,
// target and step. After a policy change it retires a settled journal and
// refuses one that still has work to continue.
func (f operationFlags) reviewDeploymentJournal(ctx context.Context, deps Dependencies, request dispatch.PlanArgs, steps []deploymentStep, app string) (journalReview, error) {
	review := journalReview{plans: map[string]*dispatch.Planned{}, observed: -1}
	failed := make([]bool, len(steps))
	policyChanged := false
	for i, step := range steps {
		if step.PlanID == "" {
			continue
		}
		checked, err := f.readDeploymentCheckpoint(ctx, deps, request, step)
		if err != nil {
			return review, err
		}
		policyChanged = policyChanged || checked.PolicyChanged
		if checked.Planned != nil {
			review.plans[step.Name] = checked.Planned
		}
		if step.OperationID == "" {
			continue
		}
		failed[i], err = f.settledDeploymentFailure(ctx, deps, step, app)
		if err != nil {
			review.observed = i
			return review, err
		}
		if step.Complete && failed[i] {
			return review, result.New(result.Conflict, nil)
		}
	}
	if !policyChanged {
		return review, nil
	}
	if !journalSettled(steps, failed) {
		return review, result.New(result.Conflict, nil)
	}
	return journalReview{plans: map[string]*dispatch.Planned{}, retired: true, observed: -1}, nil
}

// journalSettled reports whether the workflow ended: it completed, a step
// failed, or it was only reviewed and nothing was submitted. A sequence stopped
// between steps, or a request whose acceptance is unknown, is not settled.
func journalSettled(steps []deploymentStep, failed []bool) bool {
	complete, anyFailed, submitted := true, false, false
	for i, step := range steps {
		complete = complete && step.Complete
		anyFailed = anyFailed || failed[i]
		submitted = submitted || step.OperationID != "" || step.Key != ""
		if step.PlanID != "" && !step.Complete && !failed[i] && !neverSubmitted(step) {
			return false
		}
	}
	return complete || anyFailed || !submitted
}

// neverSubmitted relies on apply saving its key before the request. Credential
// and initialization requests carry no key, so their plan alone proves nothing.
func neverSubmitted(step deploymentStep) bool {
	keyed := step.Name == "preparation" || step.Name == "release"
	return keyed && step.Key == "" && step.OperationID == ""
}
