package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/spec"
)

// deployReviewBudgetRunner serves each SSH call with the real dispatcher and a
// planner that records the deadline its review work receives.
type deployReviewBudgetRunner struct {
	clientDeadline, hostDeadline time.Time
}

func (r *deployReviewBudgetRunner) RunInput(ctx context.Context, c localexec.Command) (localexec.Output, error) {
	r.clientDeadline, _ = ctx.Deadline()
	// data_prepare_plan is a metadata plan, so the fixture host authorizes it like an enrolled runner.
	server := dispatch.NewServer("fixture", nil).WithJobs(nil, func(context.Context, dispatch.Class) error { return nil })
	server.Planner = r
	response, err := server.Handle(ctx, bytes.NewReader(c.Stdin))
	raw, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return localexec.Output{}, marshalErr
	}
	return localexec.Output{Stdout: raw}, err
}

func (r *deployReviewBudgetRunner) Plan(context.Context, spec.App) (dispatch.Planned, error) {
	return dispatch.Planned{}, os.ErrInvalid
}

func (r *deployReviewBudgetRunner) PlanDataPreparation(ctx context.Context, _ spec.App) (dispatch.Planned, error) {
	r.hostDeadline, _ = ctx.Deadline()
	return dispatch.Planned{PlanID: "sha256:" + strings.Repeat("d", 64), Kind: "create", Conflicts: []plan.Diagnostic{}, SchemaArtifacts: []data.SchemaArtifact{}}, nil
}

func (r *deployReviewBudgetRunner) DeploymentState(ctx context.Context, _ spec.App) (dispatch.DeploymentState, error) {
	r.hostDeadline, _ = ctx.Deadline()
	return dispatch.DeploymentState{ReviewHash: "sha256:" + strings.Repeat("a", 64), Databases: []dispatch.DeploymentDatabase{}}, nil
}

func (r *deployReviewBudgetRunner) DeploymentCheckpoint(ctx context.Context, _ spec.App, args dispatch.DeploymentCheckpointArgs) (dispatch.DeploymentCheckpoint, error) {
	r.hostDeadline, _ = ctx.Deadline()
	return dispatch.DeploymentCheckpoint{PlanID: args.PlanID, ReviewHash: "sha256:" + strings.Repeat("b", 64)}, nil
}

// Deployment review, resume checkpoints and data preparation planning collect
// inventory, resolve the image and read data facts like planning, so both ends
// must grant the planning budget.
func TestDeploymentPlanningUsesPlanningBudgetOnClientAndDispatch(t *testing.T) {
	text, err := os.ReadFile("../spec/testdata/valid-minimal.toml")
	if err != nil {
		t.Fatal(err)
	}
	planID := "sha256:" + strings.Repeat("c", 64)
	for op, args := range map[string]any{
		"deploy_state":      dispatch.PlanArgs{Spec: string(text)},
		"deploy_checkpoint": dispatch.DeploymentCheckpointArgs{Spec: string(text), PlanID: planID, Step: "release"},
		"data_prepare_plan": dispatch.PlanArgs{Spec: string(text)},
	} {
		t.Run(op, func(t *testing.T) { deployReviewBudgetCase(t, op, args) })
	}
}

func deployReviewBudgetCase(t *testing.T, op string, args any) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil { // #nosec G302 -- Private fixture directory requires traversal.
		t.Fatal(err)
	}
	runner := &deployReviewBudgetRunner{}
	client := Client{KnownHostsDir: dir, Runner: runner, LookPath: func(string) (string, error) { return "/fixture/ssh", nil }}
	started := time.Now()
	response, err := client.Call(t.Context(), validTarget(), dispatch.Request{SchemaVersion: 1, Op: op, RequestID: "budget", Args: raw})
	if err != nil || !response.OK {
		t.Fatal(op, err, response.Error)
	}
	if runner.hostDeadline.Before(started.Add(dispatch.PlanWorkTimeout)) || runner.hostDeadline.After(started.Add(dispatch.PlanWorkTimeout+time.Second)) {
		t.Fatal("review dispatch uses the standard request deadline", op)
	}
	if runner.clientDeadline.Before(started.Add(dispatch.CallTimeout(op))) || runner.clientDeadline.After(started.Add(dispatch.CallTimeout(op)+time.Second)) {
		t.Fatal("client omitted the planning call budget", op)
	}
	if dispatch.CallTimeout(op) <= dispatch.PlanWorkTimeout+dispatch.SSHConnectTimeout {
		t.Fatal("client budget leaves no room to connect and receive the host's answer", op)
	}
}
