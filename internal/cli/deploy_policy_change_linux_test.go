package cli

import (
	"bytes"
	"testing"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
)

// editPolicyForAnotherApp changes the policy hash without touching hello.
func (f *deploymentEngineFixture) editPolicyForAnotherApp() {
	f.t.Helper()
	raw := bytes.ReplaceAll(deploymentEngineBytes(f.t, "../policy/testdata/operator.toml"), []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	edited, err := policy.Parse(append(raw, []byte("\nunrelated = [\"unrelated-token\"]\n")...))
	if err != nil {
		f.t.Fatal(err)
	}
	f.pol = edited
}

// The host, store and release engine are real here, so the checkpoint compares
// actual retained plans with the edited policy.
func TestDeployEngineRerunsAfterAnUnrelatedPolicyEdit(t *testing.T) {
	t.Run("completed", func(t *testing.T) {
		f := newDeploymentEngineFixture(t, false, false)
		close(f.gate)
		envelope, err := f.machine("deploy", f.path, "--yes")
		first := deploymentEngineData[deploymentReport](t, envelope, err)
		f.finish()
		f.editPolicyForAnotherApp()
		for range 2 {
			envelope, err := f.machine("deploy", f.path)
			report := deploymentEngineData[deploymentReport](t, envelope, err)
			release := report.Steps[len(report.Steps)-1]
			if report.Review.Release == nil || report.Review.Release.Kind == plan.Conflict || release.PlanID == first.Steps[len(first.Steps)-1].PlanID {
				t.Fatalf("rerun did not review again: %+v", report)
			}
		}
		if len(f.launches) != 1 {
			t.Fatal("a review launched work", f.launches)
		}
	})

	t.Run("failed_pull", func(t *testing.T) {
		f := newDeploymentEngineFixture(t, true, false)
		close(f.gate)
		if _, err := f.machine("deploy", f.path, "--yes"); !result.HasCode(err, result.DeployStepFailed) {
			t.Fatalf("first deploy = %v, want %s", err, result.DeployStepFailed)
		}
		f.allowAnotherRun()
		f.editPolicyForAnotherApp()
		envelope, err := f.machine("deploy", f.path, "--yes")
		report := deploymentEngineData[deploymentReport](t, envelope, err)
		f.finish()
		release, err := f.state.CurrentRelease(f.ctx, "hello")
		if err != nil || release.PlanID != report.Review.Release.PlanID {
			t.Fatalf("release = %+v, %v; want reviewed plan %s", release, err, report.Review.Release.PlanID)
		}
	})
}
