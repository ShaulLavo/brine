package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

const (
	clientRevision = "1111111111111111111111111111111111111111"
	clientSource   = "fixture+" + clientRevision
	upgradeBuild   = "2222222222222222222222222222222222222222222222222222222222222222"
)

var clientBuild = []debug.BuildSetting{{Key: "vcs.revision", Value: clientRevision}}

func stringPointer(s string) *string { return &s }

// pingHost answers ping with a fixed identity and records every operation.
type pingHost struct {
	ping dispatch.PingData
	ops  []string
}

func (h *pingHost) Call(_ context.Context, _ transport.Target, r dispatch.Request) (result.Envelope, error) {
	h.ops = append(h.ops, r.Op)
	if r.Op == "ping" {
		return result.Success("brine host ping", h.ping), nil
	}
	return result.Success("brine host "+r.Op, map[string]any{}), nil
}

func TestSourceCheckRefusesAnotherBuild(t *testing.T) {
	tests := []struct {
		name     string
		settings []debug.BuildSetting
		ping     dispatch.PingData
		client   *string
	}{
		{"other source", clientBuild, dispatch.PingData{ServerVersion: "fixture", Source: stringPointer("fixture+3333333333333333333333333333333333333333")}, stringPointer(clientSource)},
		{"version-only host", clientBuild, dispatch.PingData{ServerVersion: "0.1.76"}, stringPointer(clientSource)},
		{"unstamped client", nil, dispatch.PingData{ServerVersion: "fixture", Source: stringPointer(clientSource)}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &pingHost{ping: tt.ping}
			client := checkHostSource(Dependencies{Version: "fixture", BuildSettings: tt.settings}, "", host)
			_, err := client.Call(t.Context(), transport.Target{Name: "box"}, dispatch.Request{Op: "status"})
			var domain *result.Error
			if !errors.As(err, &domain) || domain.Code() != result.HostVersionMismatch {
				t.Fatal("mismatch was not refused", err)
			}
			details, ok := domain.Details().(*result.VersionDiagnostics)
			if !ok || details.HostVersion != tt.ping.ServerVersion || details.Command != "brine upgrade --admin DEST --target box" {
				t.Fatalf("details %+v", domain.Details())
			}
			if (details.ClientSource == nil) != (tt.client == nil) || (details.HostSource == nil) != (tt.ping.Source == nil) {
				t.Fatalf("sources %+v", details)
			}
			if strings.Join(host.ops, ",") != "ping" {
				t.Fatal("request reached a mismatched host", host.ops)
			}
		})
	}
}

func TestSourceCheckPingsOncePerClient(t *testing.T) {
	host := &pingHost{ping: dispatch.PingData{ServerVersion: "fixture", Source: stringPointer(clientSource)}}
	client := checkHostSource(Dependencies{Version: "fixture", BuildSettings: clientBuild}, "", host)
	for _, op := range []string{"status", "plan", "ping"} {
		if _, err := client.Call(t.Context(), transport.Target{Name: "box"}, dispatch.Request{Op: op}); err != nil {
			t.Fatal(op, err)
		}
	}
	if strings.Join(host.ops, ",") != "ping,status,plan,ping" {
		t.Fatal("source check calls", host.ops)
	}
}

type upgradeCallFunc func(context.Context, transport.Target, string, string, string) (hostupgrade.Outcome, error)

func (f upgradeCallFunc) Upgrade(ctx context.Context, t transport.Target, dir, admin, binary string) (hostupgrade.Outcome, error) {
	return f(ctx, t, dir, admin, binary)
}

func (upgradeCallFunc) ReconcileInstalled(context.Context, transport.Target, string, string) (json.RawMessage, error) {
	return nil, errors.New("unexpected reconcile")
}

// recordingUpgrade records each call with its target, config dir and admin.
type recordingUpgrade struct {
	calls  []string
	refuse bool
}

func (r *recordingUpgrade) Upgrade(_ context.Context, t transport.Target, dir, admin, binary string) (hostupgrade.Outcome, error) {
	r.calls = append(r.calls, strings.Join([]string{"upgrade", t.Name, dir, admin, binary}, " "))
	if r.refuse {
		return hostupgrade.Outcome{}, result.UpgradeError(result.UpgradeRefused, nil, result.UpgradeDiagnostics{Step: hostupgrade.StepFence, Operations: []string{"01abc"}})
	}
	return hostupgrade.Outcome{Source: clientSource, Build: upgradeBuild, Changed: true}, nil
}

func (r *recordingUpgrade) ReconcileInstalled(_ context.Context, t transport.Target, dir, admin string) (json.RawMessage, error) {
	r.calls = append(r.calls, strings.Join([]string{"reconcile", t.Name, dir, admin}, " "))
	return json.RawMessage(`{"settled":1}`), nil
}

func upgradeDeps(out *bytes.Buffer, upgrade UpgradeClient, host OperationClient) Dependencies {
	return Dependencies{
		Context: context.Background(), Stdin: strings.NewReader(""), Stdout: out, Stderr: &bytes.Buffer{},
		Version: "fixture", BuildSettings: clientBuild, UpgradeClient: upgrade, OperationClient: host,
		LoadOperationTarget: func(string, string) (transport.Target, error) { return transport.Target{Name: "box"}, nil },
	}
}

func TestUpgradeCommandConfirmsRestrictedLogin(t *testing.T) {
	var got []string
	upgrade := upgradeCallFunc(func(_ context.Context, target transport.Target, _ string, admin, binary string) (hostupgrade.Outcome, error) {
		got = []string{target.Name, admin, binary}
		return hostupgrade.Outcome{Source: clientSource, Build: upgradeBuild, Changed: true}, nil
	})
	host := &pingHost{ping: dispatch.PingData{ServerVersion: "fixture", Source: stringPointer(clientSource), Build: stringPointer(upgradeBuild)}}
	var out bytes.Buffer
	err := Execute(upgradeDeps(&out, upgrade, host), []string{"upgrade", "--target", "box", "--admin", "root@box", "--host-binary", "/tmp/brine", "--config-dir", t.TempDir(), "--json"})
	if err != nil {
		t.Fatal(err, out.String())
	}
	var envelope struct {
		OK   bool
		Data UpgradeResult
	}
	if json.Unmarshal(out.Bytes(), &envelope) != nil || !envelope.OK || envelope.Data != (UpgradeResult{Target: "box", Source: clientSource, Build: upgradeBuild, Changed: true}) {
		t.Fatal(out.String())
	}
	if strings.Join(got, " ") != "box root@box /tmp/brine" || strings.Join(host.ops, ",") != "ping" {
		t.Fatal("upgrade calls", got, host.ops)
	}
}

func TestUpgradeCommandReportsLoginToAnotherBuild(t *testing.T) {
	upgrade := upgradeCallFunc(func(context.Context, transport.Target, string, string, string) (hostupgrade.Outcome, error) {
		return hostupgrade.Outcome{Source: clientSource, Build: upgradeBuild, Changed: true}, nil
	})
	host := &pingHost{ping: dispatch.PingData{ServerVersion: "0.1.76"}}
	var out bytes.Buffer
	err := Execute(upgradeDeps(&out, upgrade, host), []string{"upgrade", "--target", "box", "--admin", "root@box", "--host-binary", "/tmp/brine", "--config-dir", t.TempDir(), "--json"})
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.UpgradeUnverified {
		t.Fatal("login to another build", err)
	}
}

// A refused upgrade names commands the operator can run as printed against
// the host's installed build: they keep --config-dir and the admin
// destination, and the reconcile reaches the installed build over admin SSH
// instead of a source-checked request.
func TestUpgradeRefusalNamesRunnableRecoveryCommands(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my targets")
	refusing := &recordingUpgrade{refuse: true}
	var out bytes.Buffer
	err := Execute(upgradeDeps(&out, refusing, &pingHost{}), []string{"upgrade", "--target", "box", "--admin", "root@box", "--host-binary", "/tmp/brine", "--config-dir", dir, "--json"})
	var envelope struct {
		Error struct {
			Details struct{ Commands []string }
		}
	}
	if err == nil || json.Unmarshal(out.Bytes(), &envelope) != nil || len(envelope.Error.Details.Commands) != 2 {
		t.Fatal("refusal", err, out.String())
	}
	commands := envelope.Error.Details.Commands
	quotedDir := "'" + dir + "'"
	want := []string{
		"brine upgrade --admin root@box --reconcile --target box --config-dir " + quotedDir,
		"brine upgrade --admin root@box --host-binary /tmp/brine --target box --config-dir " + quotedDir,
	}
	if !slices.Equal(commands, want) {
		t.Fatal("recovery commands", commands)
	}
	following := &recordingUpgrade{}
	// A host that still runs another build: only the upgrade's own login
	// ping may reach it.
	host := &pingHost{ping: dispatch.PingData{ServerVersion: "fixture", Source: stringPointer(clientSource), Build: stringPointer(upgradeBuild)}}
	for _, command := range commands {
		args := shellWords(t, command)
		if err := Execute(upgradeDeps(&bytes.Buffer{}, following, host), append(args[1:], "--json")); err != nil {
			t.Fatal(command, err)
		}
	}
	if strings.Join(following.calls, "\n") != "reconcile box "+dir+" root@box\nupgrade box "+dir+" root@box /tmp/brine" {
		t.Fatal("recovery commands ran", following.calls)
	}
}

// Without --json the error line points at error.details, so the terminal
// shows the same step, operations and recovery commands under it.
func TestUpgradeRefusalPrintsRecoveryCommandsWithoutJSON(t *testing.T) {
	deps := upgradeDeps(&bytes.Buffer{}, &recordingUpgrade{refuse: true}, &pingHost{})
	var stderr bytes.Buffer
	deps.Stderr = &stderr
	err := Execute(deps, []string{"upgrade", "--target", "box", "--admin", "root@box", "--host-binary", "/tmp/brine"})
	if err == nil {
		t.Fatal("refusal succeeded")
	}
	for _, want := range []string{
		"  step: fence\n",
		"  unsettled operations: 01abc\n",
		"  run: brine upgrade --admin root@box --reconcile --target box\n",
		"  run: brine upgrade --admin root@box --host-binary /tmp/brine --target box\n",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, stderr.String())
		}
	}
}

// A release that cannot be downloaded or verified, for example without gh,
// names the release step and offers --host-binary in both output modes.
func TestUpgradeReleaseFailureOffersAHostBinary(t *testing.T) {
	missing := upgradeCallFunc(func(context.Context, transport.Target, string, string, string) (hostupgrade.Outcome, error) {
		return hostupgrade.Outcome{}, result.UpgradeError(result.DependencyMissing, errors.New("no gh"), result.UpgradeDiagnostics{Step: hostupgrade.StepRelease})
	})
	var out bytes.Buffer
	_ = Execute(upgradeDeps(&out, missing, &pingHost{}), []string{"upgrade", "--target", "box", "--admin", "root@box", "--json"})
	var envelope struct {
		Error struct {
			Code    string
			Details struct {
				Step     string
				Commands []string
			}
		}
	}
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatal(err, out.String())
	}
	want := "brine upgrade --admin root@box --host-binary PATH --target box"
	if envelope.Error.Code != string(result.DependencyMissing) || envelope.Error.Details.Step != hostupgrade.StepRelease || !slices.Equal(envelope.Error.Details.Commands, []string{want}) {
		t.Fatalf("%+v", envelope.Error)
	}
	deps := upgradeDeps(&bytes.Buffer{}, missing, &pingHost{})
	var stderr bytes.Buffer
	deps.Stderr = &stderr
	_ = Execute(deps, []string{"upgrade", "--target", "box", "--admin", "root@box"})
	if !strings.Contains(stderr.String(), "  run: "+want+"\n") {
		t.Fatal("terminal output", stderr.String())
	}
}

func TestUpgradeRefusalReasonHostBinaryRemedy(t *testing.T) {
	cases := []struct {
		reason         string
		wantHostBinary bool
	}{
		{hostupgrade.ReasonSameVersionSourceMismatch, true},
		{hostupgrade.ReasonInstalledVersionUnknown, true},
		{hostupgrade.ReasonDowngrade, false},
	}
	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			checkUpgradeRefusalReasonOutput(t, tc.reason, tc.wantHostBinary)
		})
	}
}

func checkUpgradeRefusalReasonOutput(t *testing.T, reason string, wantHostBinary bool) {
	t.Helper()
	refusing := upgradeCallFunc(func(context.Context, transport.Target, string, string, string) (hostupgrade.Outcome, error) {
		return hostupgrade.Outcome{}, result.UpgradeError(result.UpgradeRefused, nil, result.UpgradeDiagnostics{Step: hostupgrade.StepStage, Reason: reason})
	})
	wantCmd := "brine upgrade --admin root@box --host-binary PATH --target box"
	var wantCommands []string
	if wantHostBinary {
		wantCommands = []string{wantCmd}
	}

	var out bytes.Buffer
	err := Execute(upgradeDeps(&out, refusing, &pingHost{}), []string{"upgrade", "--target", "box", "--admin", "root@box", "--json"})
	if err == nil {
		t.Fatal("refusal succeeded in --json mode")
	}
	var envelope struct {
		Error struct {
			Code    string
			Details struct {
				Step     string
				Reason   string
				Commands []string
			}
		}
	}
	if unmarshalErr := json.Unmarshal(out.Bytes(), &envelope); unmarshalErr != nil {
		t.Fatal(unmarshalErr, out.String())
	}
	if envelope.Error.Code != string(result.UpgradeRefused) || envelope.Error.Details.Step != hostupgrade.StepStage || envelope.Error.Details.Reason != reason || !slices.Equal(envelope.Error.Details.Commands, wantCommands) {
		t.Fatalf("json output = %+v, want reason=%q commands=%v", envelope.Error, reason, wantCommands)
	}

	deps := upgradeDeps(&bytes.Buffer{}, refusing, &pingHost{})
	var stderr bytes.Buffer
	deps.Stderr = &stderr
	if err := Execute(deps, []string{"upgrade", "--target", "box", "--admin", "root@box"}); err == nil {
		t.Fatal("refusal succeeded in human mode")
	}
	gotStderr := stderr.String()
	for _, want := range []string{"  step: stage\n", "  reason: " + reason + "\n"} {
		if !strings.Contains(gotStderr, want) {
			t.Fatalf("missing %q in:\n%s", want, gotStderr)
		}
	}
	hasCmd := strings.Contains(gotStderr, "  run: "+wantCmd+"\n")
	if hasCmd != wantHostBinary {
		t.Fatalf("human output has --host-binary=%v, want %v:\n%s", hasCmd, wantHostBinary, gotStderr)
	}
}

// shellWords splits a command printed by shellCommand.
func shellWords(t *testing.T, command string) []string {
	t.Helper()
	// #nosec G204 -- Splits a fixed test command through the shell's own parser.
	out, err := exec.CommandContext(t.Context(), "sh", "-c", `for word in `+command+`; do printf '%s\0' "$word"; done`).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func TestSourceMismatchCommandKeepsConfigDir(t *testing.T) {
	host := &pingHost{ping: dispatch.PingData{ServerVersion: "0.1.76"}}
	client := checkHostSource(Dependencies{Version: "fixture", BuildSettings: clientBuild}, "/srv/brine targets", host)
	_, err := client.Call(t.Context(), transport.Target{Name: "box"}, dispatch.Request{Op: "status"})
	var domain *result.Error
	if !errors.As(err, &domain) {
		t.Fatal(err)
	}
	details, ok := domain.Details().(*result.VersionDiagnostics)
	if !ok || details.Command != "brine upgrade --admin DEST --target box --config-dir '/srv/brine targets'" {
		t.Fatalf("details %+v", domain.Details())
	}
}

func TestUpgradeReconcileRefusesAHostBinary(t *testing.T) {
	var out bytes.Buffer
	err := Execute(upgradeDeps(&out, &recordingUpgrade{}, &pingHost{}), []string{"upgrade", "--target", "box", "--admin", "root@box", "--reconcile", "--host-binary", "/tmp/brine", "--json"})
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.InvalidUsage {
		t.Fatal("reconcile with a host binary", err)
	}
}

func TestUpgradeRequiresAdmin(t *testing.T) {
	var out bytes.Buffer
	err := Execute(upgradeDeps(&out, nil, &pingHost{}), []string{"upgrade", "--target", "box", "--host-binary", "/tmp/brine", "--json"})
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.InvalidUsage {
		t.Fatal(err)
	}
}

func TestUpgradeDefaultsToTheClientRelease(t *testing.T) {
	var binary *string
	upgrade := upgradeCallFunc(func(_ context.Context, _ transport.Target, _ string, _ string, hostBinary string) (hostupgrade.Outcome, error) {
		binary = &hostBinary
		return hostupgrade.Outcome{Source: clientSource, Build: upgradeBuild}, nil
	})
	host := &pingHost{ping: dispatch.PingData{ServerVersion: "fixture", Source: stringPointer(clientSource), Build: stringPointer(upgradeBuild)}}
	var out bytes.Buffer
	if err := Execute(upgradeDeps(&out, upgrade, host), []string{"upgrade", "--target", "box", "--admin", "root@box", "--config-dir", t.TempDir(), "--json"}); err != nil {
		t.Fatal(err, out.String())
	}
	if binary == nil || *binary != "" {
		t.Fatal("upgrade without --host-binary did not select the release", binary)
	}
}

func TestHostUpgradeCommandWiresFromReleaseFlag(t *testing.T) {
	for _, wantFromRelease := range []bool{false, true} {
		var gotBuild, gotSource string
		var gotFromRelease bool
		deps := upgradeDeps(&bytes.Buffer{}, nil, &pingHost{})
		deps.HostUpgrade = func(_ context.Context, build, source string, fromRelease bool) (hostupgrade.Outcome, error) {
			gotBuild, gotSource, gotFromRelease = build, source, fromRelease
			return hostupgrade.Outcome{Source: source, Build: build, Changed: true}, nil
		}
		args := []string{"host", "upgrade", "--sha256", upgradeBuild, "--json"}
		if wantFromRelease {
			args = append(args, "--from-release")
		}
		if err := Execute(deps, args); err != nil {
			t.Fatalf("fromRelease=%v: %v", wantFromRelease, err)
		}
		if gotBuild != upgradeBuild || gotSource != clientSource || gotFromRelease != wantFromRelease {
			t.Fatalf("got (%q, %q, %v), want (%q, %q, %v)", gotBuild, gotSource, gotFromRelease, upgradeBuild, clientSource, wantFromRelease)
		}
	}
}
