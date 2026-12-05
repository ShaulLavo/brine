package enroll

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/result"
)

const upgradeTestBuild = "2222222222222222222222222222222222222222222222222222222222222222"

func TestUpgradeRemoteCommandParses(t *testing.T) {
	command := upgradeRemoteCommand(upgradeTestBuild)
	// #nosec G204 -- Syntax check of the fixed remote command.
	if out, err := exec.CommandContext(t.Context(), "sh", "-n", "-c", command).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	for _, want := range []string{"sudo -n sh -c", "sha256sum -c", "host upgrade --json --sha256", "brine-upgrade " + upgradeTestBuild} {
		if !strings.Contains(command, want) {
			t.Fatal("remote command lacks", want)
		}
	}
	if strings.Count(upgradeScript, "'") != 0 {
		t.Fatal("the script is single-quoted, so it cannot contain single quotes")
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
	outcome, err := decodeUpgradeResponse(success)
	if err != nil || outcome != (hostupgrade.Outcome{Source: "0.1.78+abc", Build: upgradeTestBuild, Changed: true}) {
		t.Fatal(outcome, err)
	}
	refused, err := json.Marshal(result.Failure("brine host upgrade", result.UpgradeError(result.UpgradeRefused, nil, result.UpgradeDiagnostics{Step: hostupgrade.StepFence, Operations: []string{"01abc"}})))
	if err != nil {
		t.Fatal(err)
	}
	_, err = decodeUpgradeResponse(refused)
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.UpgradeRefused {
		t.Fatal("refusal code", err)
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
		if _, err := decodeUpgradeResponse([]byte(raw)); !errors.As(err, &domain) || domain.Code() != result.TransportInvalidResponse {
			t.Fatal("accepted", raw, err)
		}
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
