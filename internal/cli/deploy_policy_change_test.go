package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
)

func readDeploymentJournal(t *testing.T, configDir string) (string, deploymentJournal) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(configDir, "deploys", "*", "journal.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var journal deploymentJournal
	if err := json.Unmarshal(raw, &journal); err != nil {
		t.Fatal(err)
	}
	return files[0], journal
}

func TestDeployRerunsAfterPolicyChange(t *testing.T) {
	t.Run("completed", func(t *testing.T) {
		host, deps, args, out, stderr := deploymentFixture(t)
		if err := Execute(deps, args); err != nil {
			t.Fatal(err)
		}
		host.policyRevision++
		host.released = false // The policy edit makes the live release out of date.
		submitted := slices.Clone(host.submitted)

		out.Reset()
		stderr.Reset()
		if err := Execute(deps, withoutApproval(args)); err != nil {
			t.Fatal("review refused", err, stderr.String())
		}
		if !slices.Equal(host.submitted, submitted) {
			t.Fatal("work ran without a new approval", host.submitted)
		}
		if err := Execute(deps, args); err != nil {
			t.Fatal("approved rerun refused", err, stderr.String())
		}
		if host.counts["release"] != 2 || host.counts["initialization"] != 1 {
			t.Fatal("wrong rerun", host.counts)
		}
	})

	for _, name := range deploymentStepNames {
		t.Run("failed_"+name, func(t *testing.T) {
			host, deps, args, _, stderr := deploymentFixture(t)
			host.failAt, host.terminalFailure = name, true
			if err := Execute(deps, args); err == nil {
				t.Fatal("terminal failure ignored")
			}
			host.policyRevision++
			stderr.Reset()
			if err := Execute(deps, args); err != nil {
				t.Fatal("settled failure refused", err, stderr.String())
			}
			for step, count := range host.counts {
				if want := map[bool]int{true: 2, false: 1}[step == name]; count != want {
					t.Errorf("%s submitted %d times, want %d", step, count, want)
				}
			}
		})
	}

	t.Run("only_reviewed", func(t *testing.T) {
		host, deps, args, _, stderr := deploymentFixture(t)
		for range 2 {
			if err := Execute(deps, withoutApproval(args)); err != nil {
				t.Fatal("review refused", err, stderr.String())
			}
			host.policyRevision++
		}
		if err := Execute(deps, args); err != nil {
			t.Fatal("approved deploy refused", err, stderr.String())
		}
	})
}

func withoutApproval(args []string) []string {
	return slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return arg == "--yes" })
}

func TestDeployObservesActiveWorkBeforeRetiringItsJournal(t *testing.T) {
	host, deps, args, out, stderr := deploymentFixture(t)
	host.failPoll = "release-op"
	if err := Execute(deps, args); err == nil {
		t.Fatal("interruption ignored")
	}
	status := host.accepted["release-op"]
	status.Operation.State = ops.Checking
	host.accepted["release-op"] = status
	host.released = false
	host.policyRevision++
	observer := &lockedReleaseHost{firstDeployHost: host, locked: true}
	deps.OperationClient = observer
	out.Reset()
	stderr.Reset()
	if err := Execute(deps, args); err != nil {
		t.Fatal(err, stderr.String())
	}
	if observer.locked || host.counts["release"] != 1 {
		t.Fatal("active release was not observed to completion", observer.polls, host.counts)
	}
}

func TestDeployKeepsRefusingUnsettledJournalsAfterPolicyChange(t *testing.T) {
	refuse := func(t *testing.T, host *firstDeployHost, run func() error, want result.Code) {
		t.Helper()
		submitted := slices.Clone(host.submitted)
		if err := run(); !result.HasCode(err, want) {
			t.Fatalf("rerun = %v, want %s", err, want)
		}
		if !slices.Equal(host.submitted, submitted) {
			t.Fatal("refused rerun submitted work", host.submitted)
		}
	}

	// Each request failed without an accepted operation, so its fate is unknown.
	for _, name := range deploymentStepNames {
		t.Run("unknown_acceptance_"+name, func(t *testing.T) {
			host, deps, args, _, _ := deploymentFixture(t)
			host.failAt = name
			if err := Execute(deps, args); err == nil {
				t.Fatal("failure ignored")
			}
			host.policyRevision++
			refuse(t, host, func() error { return Execute(deps, args) }, result.Conflict)
		})
	}

	t.Run("stopped_between_steps", func(t *testing.T) {
		host, deps, args, _, _ := deploymentFixture(t)
		host.failPoll = "preparation-op"
		if err := Execute(deps, args); err == nil {
			t.Fatal("interruption ignored")
		}
		host.policyRevision++
		refuse(t, host, func() error { return Execute(deps, args) }, result.Conflict)
	})

	t.Run("recovery_required", func(t *testing.T) {
		host, deps, args, _, _ := deploymentFixture(t)
		host.failAt, host.terminalFailure, host.recoveryFailure = "release", true, true
		if err := Execute(deps, args); err == nil {
			t.Fatal("failure ignored")
		}
		host.policyRevision++
		refuse(t, host, func() error { return Execute(deps, args) }, result.RecoveryRequired)
	})

	t.Run("held_fence", func(t *testing.T) {
		host, deps, args, _, _ := deploymentFixture(t)
		if err := Execute(deps, args); err != nil {
			t.Fatal(err)
		}
		host.policyRevision++
		host.fenced = true
		refuse(t, host, func() error { return Execute(deps, args) }, result.RecoveryRequired)
	})

	for name, substitute := range map[string]struct {
		plan string
		want result.Code
	}{
		"foreign_plan":         {"sha256:" + strings.Repeat("f", 64), result.Conflict},
		"plan_of_another_step": {"sha256:" + strings.Repeat("a", 64), result.TransportInvalidResponse},
	} {
		t.Run(name, func(t *testing.T) {
			host, deps, args, _, _ := deploymentFixture(t)
			if err := Execute(deps, args); err != nil {
				t.Fatal(err)
			}
			host.policyRevision++
			path, journal := readDeploymentJournal(t, args[5])
			journal.Steps[len(journal.Steps)-1].PlanID = substitute.plan
			raw, err := json.Marshal(journal)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil { // #nosec G703 -- Private test-owned checkpoint.
				t.Fatal(err)
			}
			refuse(t, host, func() error { return Execute(deps, args) }, substitute.want)
		})
	}
}
