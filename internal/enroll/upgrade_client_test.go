package enroll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

const upgradeTestBuild = "2222222222222222222222222222222222222222222222222222222222222222"

func TestUpgradeRemoteCommandParses(t *testing.T) {
	for _, fromRelease := range []bool{false, true} {
		command := upgradeRemoteCommand(upgradeTestBuild, fromRelease)
		// #nosec G204 -- Syntax check of the fixed remote command.
		if out, err := exec.CommandContext(t.Context(), "sh", "-n", "-c", command).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		checkRemoteCommandFragments(t, command, fromRelease)
	}
	if strings.Count(upgradeScript, "'") != 0 {
		t.Fatal("the script is single-quoted, so it cannot contain single quotes")
	}
}

func checkRemoteCommandFragments(t *testing.T, command string, fromRelease bool) {
	t.Helper()
	wantArgs := "brine-upgrade " + upgradeTestBuild
	if fromRelease {
		wantArgs += " --from-release"
	}
	for _, want := range []string{"sudo -n sh -c", "sha256sum -c", "host upgrade --json --sha256", wantArgs} {
		if !strings.Contains(command, want) {
			t.Fatalf("remote command (fromRelease=%v) lacks %q: %s", fromRelease, want, command)
		}
	}
	if !fromRelease && strings.Contains(command, "--from-release") {
		t.Fatalf("explicit host-binary command must not pass --from-release: %s", command)
	}
}

func TestReadHostBinaryRefusesUnstampedBuilds(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var domain *result.Error
	if _, err := ReadHostBinary(executable); !errors.As(err, &domain) || domain.Code() != result.InvalidUsage {
		t.Fatal("test binary has no VCS stamp and must be refused", err)
	}
}

func TestDecodeUpgradeResponse(t *testing.T) {
	success, err := json.Marshal(result.Success("brine host upgrade", hostupgrade.Outcome{Source: "0.1.78+abc", Build: upgradeTestBuild, Changed: true}))
	if err != nil {
		t.Fatal(err)
	}
	outcome, hostErr, err := decodeUpgradeResponse(success)
	if err != nil || hostErr != nil || outcome != (hostupgrade.Outcome{Source: "0.1.78+abc", Build: upgradeTestBuild, Changed: true}) {
		t.Fatal(outcome, hostErr, err)
	}
	refused, err := json.Marshal(result.Failure("brine host upgrade", result.UpgradeError(result.UpgradeRefused, nil, result.UpgradeDiagnostics{Step: hostupgrade.StepFence, Operations: []string{"01abc"}})))
	if err != nil {
		t.Fatal(err)
	}
	_, hostErr, err = decodeUpgradeResponse(refused)
	var domain *result.Error
	if err != nil || !errors.As(hostErr, &domain) || domain.Code() != result.UpgradeRefused {
		t.Fatal("refusal code", hostErr, err)
	}
	if details, ok := domain.Details().(*result.UpgradeDiagnostics); !ok || details.Step != hostupgrade.StepFence || len(details.Operations) != 1 {
		t.Fatal("refusal details", domain.Details())
	}
	invalid := []string{
		strings.Replace(string(success), `"brine host upgrade"`, `"brine host serve"`, 1),
		strings.Replace(string(success), upgradeTestBuild, "not-a-hash", 1),
		strings.Replace(string(refused), `"step":"fence"`, `"step":"anything"`, 1),
		strings.Replace(string(refused), `"The host upgrade changed nothing`, `"Something else`, 1),
		strings.Replace(string(refused), `"operations":["01abc"]`, `"operations":["01abc"],"commands":["rm -rf /"]`, 1),
		strings.Replace(string(refused), `"operations":["01abc"]`, `"operations":["../x"]`, 1),
	}
	for _, raw := range invalid {
		if _, hostErr, err := decodeUpgradeResponse([]byte(raw)); hostErr != nil || !errors.As(err, &domain) || domain.Code() != result.TransportInvalidResponse {
			t.Fatal("accepted", raw, hostErr, err)
		}
	}
	checkDecodeUpgradeReasons(t)
}

func checkDecodeUpgradeReasons(t *testing.T) {
	t.Helper()
	validReasons := []string{
		"",
		hostupgrade.ReasonDowngrade,
		hostupgrade.ReasonInstalledVersionUnknown,
		hostupgrade.ReasonSameVersionSourceMismatch,
	}
	for _, reason := range validReasons {
		raw, err := json.Marshal(result.Failure("brine host upgrade", result.UpgradeError(result.UpgradeRefused, nil, result.UpgradeDiagnostics{Step: hostupgrade.StepStage, Reason: reason})))
		if err != nil {
			t.Fatal(err)
		}
		_, hostErr, decodeErr := decodeUpgradeResponse(raw)
		var domain *result.Error
		if decodeErr != nil || !errors.As(hostErr, &domain) || domain.Code() != result.UpgradeRefused {
			t.Fatalf("valid reason %q rejected: hostErr=%v decodeErr=%v", reason, hostErr, decodeErr)
		}
		details, ok := domain.Details().(*result.UpgradeDiagnostics)
		if !ok || details.Step != hostupgrade.StepStage || details.Reason != reason {
			t.Fatalf("valid reason %q lost details: %+v", reason, domain.Details())
		}
	}
	unknown, err := json.Marshal(result.Failure("brine host upgrade", result.UpgradeError(result.UpgradeRefused, nil, result.UpgradeDiagnostics{Step: hostupgrade.StepStage, Reason: "unlisted_reason"})))
	if err != nil {
		t.Fatal(err)
	}
	var domain *result.Error
	if _, hostErr, decodeErr := decodeUpgradeResponse(unknown); hostErr != nil || !errors.As(decodeErr, &domain) || domain.Code() != result.TransportInvalidResponse {
		t.Fatalf("unknown wire reason accepted: hostErr=%v decodeErr=%v", hostErr, decodeErr)
	}
}

func TestUpgradeClientRefusesBeforeSSHWithoutStampedBinary(t *testing.T) {
	target, dir := permissionsClientFixture(t)
	ssh := &permissionsSSH{}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (UpgradeClient{Runner: ssh}).Upgrade(context.Background(), target, dir, "operator@fixture", executable); err == nil || ssh.calls != 0 {
		t.Fatal("unstamped host binary reached SSH", err, ssh.calls)
	}
}

// scriptedSSH answers each admin SSH call with the next scripted output.
type scriptedSSH struct {
	commands []localexec.Command
	replies  []scriptedReply
}

type scriptedReply struct {
	stdout []byte
	err    error
}

func (s *scriptedSSH) RunInput(_ context.Context, command localexec.Command) (localexec.Output, error) {
	s.commands = append(s.commands, command)
	if len(s.replies) == 0 {
		return localexec.Output{}, errors.New("unexpected SSH call")
	}
	reply := s.replies[0]
	s.replies = s.replies[1:]
	return localexec.Output{Stdout: reply.stdout}, reply.err
}

// testHostBinary uses this test executable as an ELF for the local machine.
func testHostBinary(t *testing.T) (HostBinary, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the scripted host needs this test binary to be a Linux ELF")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(executable) // #nosec G304 -- This test's own executable.
	if err != nil {
		t.Fatal(err)
	}
	uname := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	if uname == "" {
		t.Skip("no host architecture for", runtime.GOARCH)
	}
	return HostBinary{Bytes: raw, Build: buildsource.BytesSHA256(raw), Source: "1111111111111111111111111111111111111111"}, uname
}

// The host's updater exits nonzero after printing a failure envelope, and
// SSH passes that status on. The client still reports the host's refusal or
// rollback with its details instead of an unknown outcome.
func TestUpgradeClientKeepsHostFailuresDespiteNonzeroExit(t *testing.T) {
	for _, code := range []result.Code{result.UpgradeRefused, result.UpgradeRolledBack} {
		t.Run(string(code), func(t *testing.T) {
			target, dir := permissionsClientFixture(t)
			binary, uname := testHostBinary(t)
			failure, err := json.Marshal(result.Failure("brine host upgrade", result.UpgradeError(code, nil, result.UpgradeDiagnostics{Step: hostupgrade.StepVerify})))
			if err != nil {
				t.Fatal(err)
			}
			ssh := &scriptedSSH{replies: []scriptedReply{{stdout: []byte(uname + "\n")}, {stdout: failure, err: errors.New("exit status 6")}}}
			_, err = (UpgradeClient{Runner: ssh}).upgrade(t.Context(), target, dir, "operator@fixture", &binary)
			var domain *result.Error
			if !errors.As(err, &domain) || domain.Code() != code {
				t.Fatal("host failure lost", err)
			}
			if details, ok := domain.Details().(*result.UpgradeDiagnostics); !ok || details.Step != hostupgrade.StepVerify {
				t.Fatal("host failure details lost", domain.Details())
			}
			if len(ssh.commands) != 2 || !bytes.Equal(ssh.commands[1].Stdin, binary.Bytes) {
				t.Fatal("upgrade did not upload the binary", len(ssh.commands))
			}
			remote := ssh.commands[1].Args[len(ssh.commands[1].Args)-1]
			if strings.Contains(remote, "--from-release") {
				t.Fatalf("explicit --host-binary passed --from-release: %s", remote)
			}
		})
	}
}

func TestUpgradeClientReportsUnknownOutcomeWithoutAnEnvelope(t *testing.T) {
	target, dir := permissionsClientFixture(t)
	binary, uname := testHostBinary(t)
	ssh := &scriptedSSH{replies: []scriptedReply{{stdout: []byte(uname + "\n")}, {err: errors.New("connection reset")}}}
	_, err := (UpgradeClient{Runner: ssh}).upgrade(t.Context(), target, dir, "operator@fixture", &binary)
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.TransportFailure {
		t.Fatal("dropped connection", err)
	}
}

// localUpgradeScript runs the upload script against root instead of
// /var/lib/brine, without the root ownership the real host sets.
func localUpgradeScript(t *testing.T, root string, stdin []byte, build string, fromRelease bool) ([]byte, error) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the upload script runs on a Linux host's coreutils")
	}
	script := strings.ReplaceAll(upgradeScript, "/var/lib/brine", root)
	script = strings.ReplaceAll(script, " -o root -g root", "")
	args := []string{"-c", script, "brine-upgrade", build}
	if fromRelease {
		args = append(args, "--from-release")
	}
	// #nosec G204 -- Runs the fixed upload script with test paths.
	cmd := exec.CommandContext(t.Context(), "sh", args...)
	cmd.Stdin = bytes.NewReader(stdin)
	return cmd.Output()
}

func TestUpgradeScriptStagesEachAttemptInItsOwnFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "brine")
	updater := []byte("#!/bin/sh\necho \"$0 $*\"\n")
	build := buildsource.BytesSHA256(updater)
	paths := hostupgrade.Paths{Dir: root}
	var staged []string
	for _, fromRelease := range []bool{false, true} {
		out, err := localUpgradeScript(t, root, updater, build, fromRelease)
		if err != nil {
			t.Fatal(err, string(out))
		}
		file, args, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
		wantArgs := "host upgrade --json --sha256 " + build
		if fromRelease {
			wantArgs += " --from-release"
		}
		if !paths.IsStaged(file) || args != wantArgs {
			t.Fatalf("script ran %q, want staged file with %q", string(out), wantArgs)
		}
		staged = append(staged, file)
	}
	if staged[0] == staged[1] {
		t.Fatal("two attempts shared one staging file", staged[0])
	}
	if _, err := localUpgradeScript(t, root, []byte("tampered"), build, false); err == nil {
		t.Fatal("script ran a binary with another hash")
	}
	entries, err := os.ReadDir(paths.StageDir())
	if err != nil || len(entries) != 2 {
		t.Fatal("a refused attempt left its upload behind", entries, err)
	}
}

func TestReconcileInstalledRunsTheInstalledBuildsReconcile(t *testing.T) {
	target, dir := permissionsClientFixture(t)
	// #nosec G204 -- Syntax check of the fixed remote command.
	if out, err := exec.CommandContext(t.Context(), "sh", "-n", "-c", reconcileRemoteCommand()).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	report := []byte(`{"schema_version":1,"command":"brine host reconcile","ok":true,"data":{"settled":["01abc"],"from_a_newer_build":true}}`)
	ssh := &scriptedSSH{replies: []scriptedReply{{stdout: report}}}
	got, err := (UpgradeClient{Runner: ssh}).ReconcileInstalled(t.Context(), target, dir, "operator@fixture")
	if err != nil || string(got) != `{"settled":["01abc"],"from_a_newer_build":true}` {
		t.Fatal("report", string(got), err)
	}
	args := ssh.commands[0].Args
	if args[len(args)-1] != reconcileRemoteCommand() || args[len(args)-2] != "operator@fixture" {
		t.Fatal("remote command", args)
	}
	failure, err := json.Marshal(result.Failure("brine host reconcile", result.New(result.Conflict, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ssh = &scriptedSSH{replies: []scriptedReply{{stdout: failure, err: errors.New("exit status 4")}}}
	_, err = (UpgradeClient{Runner: ssh}).ReconcileInstalled(t.Context(), target, dir, "operator@fixture")
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.Conflict {
		t.Fatal("host failure lost", err)
	}
	ssh = &scriptedSSH{replies: []scriptedReply{{stdout: []byte("not json")}}}
	if _, err := (UpgradeClient{Runner: ssh}).ReconcileInstalled(t.Context(), target, dir, "operator@fixture"); !errors.As(err, &domain) || domain.Code() != result.TransportInvalidResponse {
		t.Fatal("invalid response accepted", err)
	}
}
