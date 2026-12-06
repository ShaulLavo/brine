package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestCIRequiresEveryJobAndPinnedActions(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(data)
	scriptData, err := os.ReadFile("../../scripts/check.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(scriptData)
	if !strings.Contains(script, `--new-from-merge-base= --new-from-rev="$base"`) || !strings.Contains(script, `./scripts/lint-base.sh "$GITHUB_EVENT_NAME"`) {
		t.Fatal("lint must select a base consistent with the checked-out synthetic merge")
	}
	parts := strings.SplitN(workflow, "\njobs:\n", 2)
	if len(parts) != 2 {
		t.Fatal("missing CI jobs")
	}
	gate := strings.SplitN(parts[1], "  gate:\n", 2)
	if len(gate) == 2 {
		gate[1] = jobSection(gate[1])
	}
	if len(gate) != 2 || !strings.Contains(gate[1], "if: always()") {
		t.Fatal("the final gate must run even after a skipped or failed job")
	}
	needs := regexp.MustCompile(`(?m)^    needs: \[([^]]+)\]$`).FindStringSubmatch(gate[1])
	if len(needs) != 2 {
		t.Fatal("the final gate must list its required jobs")
	}
	required := make(map[string]bool)
	for _, name := range strings.Split(needs[1], ",") {
		required[strings.TrimSpace(name)] = true
	}
	jobs := regexp.MustCompile(`(?m)^  ([a-zA-Z0-9_-]+):$`).FindAllStringSubmatch(parts[1], -1)
	for _, job := range jobs {
		name := job[1]
		if name == "gate" || postGate(parts[1], name) {
			continue
		}
		if !required[name] {
			t.Errorf("CI job %q is missing from Complete CI gate", name)
		}
		if !strings.Contains(gate[1], "needs."+name+".result") {
			t.Errorf("the gate must check job %q's result", name)
		}
		delete(required, name)
	}
	if len(required) != 0 {
		t.Errorf("the gate names nonexistent jobs: %v", required)
	}
	pin := regexp.MustCompile(`^[^@ ]+@[0-9a-f]{40}$`)
	for _, line := range strings.Split(workflow, "\n") {
		line = strings.TrimSpace(line)
		var rest string
		switch {
		case strings.HasPrefix(line, "- uses: "):
			rest = strings.TrimPrefix(line, "- uses: ")
		case strings.HasPrefix(line, "uses: "):
			rest = strings.TrimPrefix(line, "uses: ")
		default:
			continue
		}
		reference := strings.Fields(rest)[0]
		if !strings.HasPrefix(reference, "./") && !pin.MatchString(reference) {
			t.Errorf("action must use a full commit SHA: %s", reference)
		}
	}
}

func TestCIGateRejectsEveryUnsuccessfulResult(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(data), "  gate:\n", 2)
	if len(parts) != 2 {
		t.Fatal("missing final gate")
	}
	parts = strings.SplitN(parts[1], "      - name: Require every CI job\n", 2)
	if len(parts) != 2 {
		t.Fatal("missing complete result gate after draft admission")
	}
	parts = strings.SplitN(parts[1], "        run: |\n", 2)
	if len(parts) != 2 {
		t.Fatal("missing gate command")
	}
	command := jobSection(parts[1])
	bindings := regexp.MustCompile(`(?m)^          ([A-Z_]+): \$\{\{ needs\.[a-zA-Z0-9_-]+\.result \}\}$`).FindAllStringSubmatch(parts[0], -1)
	if len(bindings) == 0 {
		t.Fatal("missing prerequisite result bindings")
	}
	jobs := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		jobs = append(jobs, binding[1])
	}

	t.Run("all successful", func(t *testing.T) { runCIGate(t, command, jobs, "full", "", "", true) })
	for _, scope := range []string{"docs", "", "unknown"} {
		t.Run("scope/"+scope, func(t *testing.T) { runCIGate(t, command, jobs, scope, "", "", scope == "docs") })
	}
	for _, scope := range []string{"full", "docs"} {
		t.Run(scope+"/smoke-skipped", func(t *testing.T) { runGate(t, command, jobs, scope, "skip", "", "", true) })
		for _, result := range []string{"success", "failure", "cancelled", ""} {
			t.Run(scope+"/smoke-skipped/"+result, func(t *testing.T) { runGate(t, command, jobs, scope, "skip", "SMOKE", result, false) })
		}
		for _, smokeScope := range []string{"", "unknown"} {
			t.Run(scope+"/smoke-scope/"+smokeScope, func(t *testing.T) { runGate(t, command, jobs, scope, smokeScope, "", "", false) })
		}
	}
	for _, job := range jobs {
		checkUnsuccessfulResults(t, command, jobs, job)
		if strings.HasPrefix(job, "RACE") {
			t.Run("docs/"+job+"/unexpected-success", func(t *testing.T) { runCIGate(t, command, jobs, "docs", job, "success", false) })
		}
	}
}

func checkUnsuccessfulResults(t *testing.T, command string, jobs []string, job string) {
	t.Helper()
	for _, result := range []string{"failure", "cancelled", "skipped", "abandoned", ""} {
		t.Run(job+"/"+result, func(t *testing.T) { runCIGate(t, command, jobs, "full", job, result, false) })
		expectedSkip := strings.HasPrefix(job, "RACE") && result == "skipped"
		t.Run("docs/"+job+"/"+result, func(t *testing.T) { runCIGate(t, command, jobs, "docs", job, result, expectedSkip) })
	}
}

func runCIGate(t *testing.T, command string, jobs []string, scope, changed, result string, wantSuccess bool) {
	t.Helper()
	runGate(t, command, jobs, scope, "run", changed, result, wantSuccess)
}

func runGate(t *testing.T, command string, jobs []string, scope, smokeScope, changed, result string, wantSuccess bool) {
	t.Helper()
	// The test binary's -timeout caps a hung gate; a fixed limit here would
	// fail a correct gate on a loaded host.
	cmd := exec.CommandContext(t.Context(), "bash", "-euo", "pipefail", "-c", command) // #nosec G204 -- Executes this checkout's reviewed CI gate, never runtime input.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "SCOPE=" + scope, "SMOKE_SCOPE=" + smokeScope}
	for _, job := range jobs {
		value := "success"
		if scope == "docs" && strings.HasPrefix(job, "RACE") || smokeScope == "skip" && job == "SMOKE" {
			value = "skipped"
		}
		if job == changed {
			value = result
		}
		cmd.Env = append(cmd.Env, job+"="+value)
	}
	err := cmd.Run()
	if wantSuccess && err != nil {
		t.Fatalf("successful prerequisites rejected: %v", err)
	}
	if !wantSuccess {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Fatalf("%s=%q must fail the gate: %v", changed, result, err)
		}
	}
}

func TestLintBaseUsesSyntheticMergeParent(t *testing.T) {
	root := t.TempDir()
	script, err := filepath.Abs("../../scripts/lint-base.sh")
	if err != nil {
		t.Fatal(err)
	}
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), name, args...) // #nosec G204 -- Fixed git and repository-script commands in an isolated test checkout.
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.invalid", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.invalid")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	run("git", "init", "-b", "main")
	run("git", "commit", "--allow-empty", "-m", "event base")
	stale := run("git", "rev-parse", "HEAD")
	run("git", "switch", "-c", "feature")
	run("git", "commit", "--allow-empty", "-m", "feature change")
	run("git", "switch", "main")
	run("git", "commit", "--allow-empty", "-m", "main advanced")
	main := run("git", "rev-parse", "HEAD")
	run("git", "merge", "--no-ff", "feature", "-m", "synthetic merge")
	if got := run("bash", script, "pull_request", stale); got != main {
		t.Fatalf("merge checkout baseline = %s, want current main %s, not event base %s", got, main, stale)
	}
	if got := run("bash", script, "push", stale); got != stale {
		t.Fatalf("main push must compare its previous SHA: %s", got)
	}
}

func TestDeadcodeLoadsUnimportedPackages(t *testing.T) {
	data, err := os.ReadFile("../../scripts/check.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"$bin" -json ./...`) {
		t.Fatal("deadcode must load all packages, not only CLI imports")
	}
}

// jobSection returns text up to the next top-level job line (header or comment), so a later job never joins a parsed section.
func jobSection(text string) string {
	if next := regexp.MustCompile(`(?m)^  [^ \n]`).FindStringIndex(text); next != nil {
		return text[:next[0]]
	}
	return text
}

// postGate reports a job that runs only after the complete gate, such as release publication.
func postGate(jobs, name string) bool {
	section := strings.SplitN(jobs, "\n  "+name+":\n", 2)
	return len(section) == 2 && strings.Contains(jobSection(section[1]), "\n    needs: gate\n")
}
