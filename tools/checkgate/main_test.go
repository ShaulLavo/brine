package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/standards/go/baseline"
)

func TestRules(t *testing.T) {
	for _, tc := range []struct {
		name, file, source, rule string
	}{
		{"cobra domain", "internal/plan/a.go", `package p; import "github.com/spf13/cobra"`, "presentation-import"},
		{"charm domain", "internal/plan/a.go", `package p; import "charm.land/bubbletea/v2"`, "presentation-import"},
		{"charm old module", "internal/plan/a.go", `package p; import "github.com/charmbracelet/lipgloss"`, "presentation-import"},
		{"ui allowed", "internal/ui/a.go", `package p; import "charm.land/lipgloss/v2"`, ""},
		{"cli allowed", "internal/cli/a.go", `package p; import "github.com/spf13/cobra"`, ""},
		{"cmd allowed", "cmd/brine/a.go", `package p; import "github.com/spf13/cobra"`, ""},
		{"exec alias", "internal/plan/a.go", `package p; import e "os/exec"`, "exec-import"},
		{"exec use with old import", "internal/plan/a.go", `package p; import e "os/exec"; func f(){ e.Command("sh") }`, "exec-use"},
		{"exec dot", "internal/plan/a.go", `package p; import . "os/exec"`, "exec-import"},
		{"exec runner", "internal/localexec/a.go", `package p; import "os/exec"`, ""},
		{"exec tests", "internal/plan/a_test.go", `package p; import "os/exec"`, ""},
		{"rand", "internal/plan/a.go", `package p; import "math/rand"`, "weak-random"},
		{"rand v2", "internal/plan/a.go", `package p; import "math/rand/v2"`, "weak-random"},
		{"TLS literal", "internal/plan/a.go", `package p; var x = struct{ InsecureSkipVerify bool }{InsecureSkipVerify:true}`, "insecure-tls"},
		{"TLS assignment", "internal/plan/a.go", `package p; func f(){ c.InsecureSkipVerify = true }`, "insecure-tls"},
		{"sleep alias", "internal/plan/a.go", `package p; import clock "time"; func f(){ clock.Sleep(1) }`, "blocking-sleep"},
		{"sleep value", "internal/plan/a.go", `package p; import "time"; var sleeper = time.Sleep`, "blocking-sleep"},
		{"sleep dot", "internal/plan/a.go", `package p; import . "time"; func f(){ Sleep(1) }`, "dot-import"},
		{"sleep test", "internal/plan/a_test.go", `package p; import "time"; func f(){ time.Sleep(1) }`, ""},
		{"shadowed package", "internal/plan/a.go", `package p; import "time"; func f(){ time := custom{}; time.Sleep(1) }`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := scanFile(tc.file, []byte(tc.source))
			if err != nil {
				t.Fatal(err)
			}
			if tc.rule == "" {
				if len(got) != 0 {
					t.Fatalf("unexpected findings: %v", got)
				}
				return
			}
			for _, f := range got {
				if strings.HasPrefix(f.Key, tc.rule+"|") {
					return
				}
			}
			t.Fatalf("want %s, got %v", tc.rule, got)
		})
	}
}

func TestRatchetCountsAndMissingBaseline(t *testing.T) {
	scan, diags := baseline.ValidateScan(baseline.ScanResult{
		Inputs:   1,
		Coverage: baseline.CoverageFull,
		Records: []baseline.ScanRecord{
			{Key: "new", Measure: 1},
			{Key: "old", Measure: 2},
		},
	})
	if len(diags) != 0 {
		t.Fatalf("unexpected scan diagnostics: %v", diags)
	}
	baseJSON := []byte(`{"entries":[{"key":"old","allowance":1,"reason":"existing finding"}]}`)
	cmp := baseline.Compare(scan, baseJSON, baseJSON)
	if cmp.Verdict != "findings" {
		t.Fatalf("ratchet permitted growth or new key: %+v", cmp)
	}
	cleanRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(cleanRoot, "clean.go"), []byte("package example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"rules", "--root", cleanRoot, "--baseline", filepath.Join(t.TempDir(), "missing.json")}, &stdout, &stderr); code != baseline.ExitError {
		t.Fatalf("missing baseline on clean scan exit = %d, want %d (%s)", code, baseline.ExitError, stderr.String())
	}
	if !strings.Contains(stderr.String(), "missing.json") {
		t.Fatalf("expected missing baseline diagnostic, got: %s", stderr.String())
	}
}

func TestRuleKeysIgnoreLineOffsetsButNotNewFunctions(t *testing.T) {
	source := `package p; import "time"; func f(){ time.Sleep(1) }`
	a, err := scanFile("internal/plan/a.go", []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	b, err := scanFile("internal/plan/a.go", []byte("\n\n"+source))
	if err != nil {
		t.Fatal(err)
	}
	if a[0].Key != b[0].Key {
		t.Fatal("moving a finding changed the baseline key")
	}
	c, err := scanFile("internal/plan/a.go", []byte(strings.ReplaceAll(source, "func f", "func g")))
	if err != nil {
		t.Fatal(err)
	}
	if a[0].Key == c[0].Key {
		t.Fatal("copying a finding into a new function reused the exemption")
	}
}

func TestDuplicatesRatchetUsesContentNotLines(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.go")
	if err := os.WriteFile(path, []byte("package p\nfunc a(){ println(1) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	input := []byte(`{"Issues":[{"FromLinter":"dupl","Text":"2-2 lines are duplicate of ` + "`b.go:3-3`" + `","Pos":{"Filename":"a.go","Line":2},"LineRange":{"From":2,"To":2}}]}`)
	first, err := duplicateFindings(root, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("package p\n\nfunc a(){ println(1) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	shifted := strings.ReplaceAll(strings.ReplaceAll(string(input), "2-2", "3-3"), `"Line":2`, `"Line":3`)
	shifted = strings.ReplaceAll(strings.ReplaceAll(shifted, `"From":2`, `"From":3`), `"To":2`, `"To":3`)
	second, err := duplicateFindings(root, []byte(shifted))
	if err != nil {
		t.Fatal(err)
	}
	if first[0].Key != second[0].Key {
		t.Fatal("line movement should not require rebaselining")
	}
	if err := os.WriteFile(path, []byte("package p\n\nfunc a(){ println(2) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	changed, err := duplicateFindings(root, []byte(shifted))
	if err != nil {
		t.Fatal(err)
	}
	scan, diags := baseline.ValidateScan(baseline.ScanResult{
		Inputs:   1,
		Coverage: baseline.CoverageFull,
		Records:  []baseline.ScanRecord{{Key: changed[0].Key, Measure: 1}},
	})
	if len(diags) != 0 {
		t.Fatalf("unexpected scan diagnostics: %v", diags)
	}
	baseJSON, err := json.Marshal(map[string]any{
		"entries": []map[string]any{{"key": first[0].Key, "allowance": 1, "reason": "existing clone"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmp := baseline.Compare(scan, baseJSON, baseJSON); cmp.Verdict != "findings" {
		t.Fatalf("changed clone escaped the gate: %+v", cmp)
	}
	if _, err := duplicateFindings(root, []byte(`{}`)); err == nil {
		t.Fatal("missing Issues is not a clean report")
	}
}

func TestDeadcodeUsesQualifiedSymbols(t *testing.T) {
	input := []byte(`[{"Path":"example/p","Funcs":[{"Name":"T.F","Position":{"File":"p/f.go","Line":12}}]}]`)
	got, err := deadcodeFindings(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Key != "example/p.T.F" {
		t.Fatalf("unexpected symbols: %v", got)
	}
	var allow map[string]string
	if err := json.Unmarshal([]byte(`{"example/p.T.F":"test adapter"}`), &allow); err != nil {
		t.Fatal(err)
	}
	if len(filterAllowed(got, allow)) != 0 {
		t.Fatal("deliberate entry point was not exempted")
	}
}

func TestRuleWalkIncludesOtherOSAndIgnoresScratch(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "internal", "example"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "example", "random_windows.go"), []byte("//go:build windows\n\npackage example\nimport \"math/rand\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".tmp", "invalid.go"), []byte("not Go"), 0600); err != nil {
		t.Fatal(err)
	}
	got, fileCount, err := ruleFindings(root)
	if err != nil {
		t.Fatal(err)
	}
	if fileCount != 1 {
		t.Fatalf("scanned file count = %d, want 1", fileCount)
	}
	if len(got) != 1 || !strings.HasPrefix(got[0].Key, "weak-random|") {
		t.Fatalf("platform-specific production file escaped checks: %v", got)
	}
}

func initTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...) // #nosec G204 -- Fixed git command in isolated test repository.
		cmd.Dir = root
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-b", "main")
	git("add", ".")
	git("commit", "-m", "base")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	return root
}

func TestRunRejectsNewRuleAcceptsCommittedBaselineAndShrinksStale(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("GITHUB_EVENT_NAME", "")
	unsafeSource := "package example\nimport \"math/rand\"\n"
	found, err := scanFile("unsafe.go", []byte(unsafeSource))
	if err != nil || len(found) != 1 {
		t.Fatalf("scanFile(unsafe.go) = %v, %v", found, err)
	}
	baseJSON, err := json.Marshal(map[string]any{
		"entries": []map[string]any{{"key": found[0].Key, "allowance": 1, "reason": "seeded legacy finding"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := initTestRepo(t, map[string]string{
		"unsafe.go":             unsafeSource,
		".baselines/rules.json": string(baseJSON) + "\n",
	})
	baselineFile := filepath.Join(root, ".baselines/rules.json")
	args := []string{"rules", "--root", root, "--baseline", baselineFile}

	var stdout, stderr bytes.Buffer
	if code := run(args, &stdout, &stderr); code != baseline.ExitPass {
		t.Fatalf("committed baseline should pass: exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// Introducing a second violation must fail.
	extra := filepath.Join(root, "extra.go")
	if err := os.WriteFile(extra, []byte(unsafeSource), 0600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(args, &stdout, &stderr); code != baseline.ExitFindings {
		t.Fatalf("new finding must fail with exit 1: exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}

	// Removing the seeded violation makes the baseline stale; --shrink removes the stale entry.
	if err := os.WriteFile(filepath.Join(root, "unsafe.go"), []byte("package example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(args, &stdout, &stderr); code != baseline.ExitFindings {
		t.Fatalf("stale baseline must fail with exit 1: exit=%d", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(append(args, "--shrink"), &stdout, &stderr); code != baseline.ExitPass {
		t.Fatalf("--shrink must clean stale entry: exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	shrunk, err := os.ReadFile(baselineFile) // #nosec G304 -- Isolated temporary test baseline file.
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(shrunk), found[0].Key) {
		t.Fatalf("--shrink did not remove stale entry: %s", shrunk)
	}
}

func TestRunResolvesRelativeBaselineFromParentDirectory(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("GITHUB_EVENT_NAME", "")
	unsafeSource := "package example\nimport \"math/rand\"\n"
	found, err := scanFile("unsafe.go", []byte(unsafeSource))
	if err != nil || len(found) != 1 {
		t.Fatalf("scanFile(unsafe.go) = %v, %v", found, err)
	}
	baseJSON, err := json.Marshal(map[string]any{
		"entries": []map[string]any{{"key": found[0].Key, "allowance": 1, "reason": "seeded legacy finding"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := initTestRepo(t, map[string]string{
		"unsafe.go":             unsafeSource,
		".baselines/rules.json": string(baseJSON) + "\n",
	})
	parent := filepath.Dir(root)
	repoName := filepath.Base(root)
	t.Chdir(parent)
	var stdout, stderr bytes.Buffer
	code := run([]string{"rules", "--root", repoName, "--baseline", filepath.Join(repoName, ".baselines", "rules.json")}, &stdout, &stderr)
	if code != baseline.ExitPass {
		t.Fatalf("relative --root + --baseline from parent exit = %d, want 0 (stdout=%s stderr=%s)", code, stdout.String(), stderr.String())
	}
}

func TestDeadcodeFailsClosedOnIncompleteRecords(t *testing.T) {
	for _, input := range []string{"null", "{}", "[{}]", `[{"Path":"p"}]`, `[{"Path":"p","Funcs":[{"Name":"F"}]}]`} {
		if _, err := deadcodeFindings([]byte(input)); err == nil {
			t.Fatalf("incomplete report accepted: %s", input)
		}
	}
	if got, err := deadcodeFindings([]byte("[]")); err != nil || len(got) != 0 {
		t.Fatalf("empty valid report rejected: %v, %v", got, err)
	}
}

func TestSharedBaselineRejectsInvalidEntries(t *testing.T) {
	scan, diags := baseline.ValidateScan(baseline.ScanResult{
		Inputs:   1,
		Coverage: baseline.CoverageFull,
		Records:  []baseline.ScanRecord{{Key: "k", Measure: 1}},
	})
	if len(diags) != 0 {
		t.Fatalf("unexpected scan diagnostics: %v", diags)
	}
	for _, bad := range []string{
		`{"k":1}`,
		`{"entries":[{"key":"k","allowance":1,"reason":"   "}]}`,
		`{"entries":[{"key":"k","allowance":0,"reason":"zero"}]}`,
		`{"entries":[{"key":"","allowance":1,"reason":"empty key"}]}`,
	} {
		cmp := baseline.Compare(scan, []byte(bad), []byte(bad))
		if cmp.Verdict != "invalid" {
			t.Fatalf("invalid baseline accepted (%s): %+v", bad, cmp)
		}
	}
}

func TestDuplicatesRefusesAllowlistAndUnknownFlags(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "dupl.json")
	baselineFile := filepath.Join(dir, "duplicates.json")
	allow := filepath.Join(dir, "allow.json")
	if err := os.WriteFile(report, []byte(`{"Issues":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baselineFile, []byte(`{"entries":[]}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allow, []byte(`{"k":"reason"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"duplicates", "--input", report, "--baseline", baselineFile, "--write-baseline"}, &stdout, &stderr); code != baseline.ExitError {
		t.Fatalf("--write-baseline must be rejected: exit=%d", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"duplicates", "--input", report, "--baseline", baselineFile, "--allow", allow}, &stdout, &stderr); code != baseline.ExitError {
		t.Fatalf("duplicates --allow must be refused: exit=%d", code)
	}
}
