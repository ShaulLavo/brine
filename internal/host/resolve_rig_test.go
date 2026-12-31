//go:build linux

package host

import (
	"testing"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
)

// useEngine makes deployments and recovery share engine, as on a server.
func (r *deployRig) useEngine(engine apply.Executor) {
	reconciler := newReconciler(r.service, engine, engine.Systemd)
	r.runner.Executor = Executor{Service: r.service, Engine: engine}
	r.runner.Reconciler = runnerReconciler{reconciler}
	r.runner.Recovery = recoveryJob(reconciler)
	r.server.Reconciler = reconciler
}

// finish runs an accepted operation and returns its final receipt.
func (r *deployRig) finish(t *testing.T, accepted jobs.Accepted) ops.Operation {
	t.Helper()
	runErr := r.runner.Run(t.Context(), accepted.OperationID)
	op := r.call(t, "operation", dispatch.OperationArgs{OperationID: accepted.OperationID}).Data.(jobs.Status).Operation
	if (runErr == nil) != (op.State == ops.Succeeded) {
		t.Fatalf("operation ended %s with %v", op.State, runErr)
	}
	return op
}

func (r *deployRig) resolve(t *testing.T, source ops.Operation) ops.Operation {
	t.Helper()
	return r.finish(t, r.call(t, "resolve", dispatch.ResolveArgs{OperationID: source.ID, IdempotencyKey: "resolve-" + source.ID}).Data.(jobs.Accepted))
}

// review reports the code of the review that the next deployment starts with.
func (r *deployRig) review(t *testing.T) result.Code {
	t.Helper()
	app, err := spec.Parse([]byte(r.spec))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.service.DeploymentState(t.Context(), app); err != nil {
		return result.Classify(err).Code()
	}
	return ""
}
