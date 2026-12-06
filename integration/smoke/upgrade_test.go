//go:build linux && smoke

package smoke

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const (
	admissionLock  = "/var/lib/brine-admission/lock"
	admissionState = "/var/lib/brine-admission/state.json"
	leaseHeld      = "/run/brine-smoke-lease-held"
	leaseRelease   = "/run/brine-smoke-lease-release"
)

// buildSource returns the source a binary claims. The upgrade leg needs one,
// so the binary under test must come from a clean checkout.
func buildSource(t *testing.T, binary string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// #nosec G204 -- Runs the Brine binary under test with fixed arguments.
	out, err := exec.CommandContext(ctx, binary, "version", "--json").Output()
	var envelope struct {
		Data struct {
			Source *string `json:"source"`
		} `json:"data"`
	}
	if err != nil || json.Unmarshal(out, &envelope) != nil || envelope.Data.Source == nil {
		t.Fatalf("%s claims no source; build it from a clean checkout (%v): %s", binary, err, out)
	}
	return *envelope.Data.Source
}

// refuseOtherBuild checks that a connected command from the binary under test
// refuses the baseline host and names the upgrade command.
func refuseOtherBuild(t *testing.T, c client) {
	failure := c.failure(t, time.Minute, "status")
	details, _ := failure["details"].(map[string]any)
	want := "brine upgrade --admin DEST --target " + c.target
	if failure["code"] != "host_version_mismatch" || details["command"] != want || details["host_source"] != nil {
		t.Fatalf("baseline host was not refused with the upgrade command: %v", failure)
	}
}

// reconcileInstalled runs the baseline host's own reconcile through the
// binary under test, the recovery a refused upgrade names. The host keeps its
// build.
func reconcileInstalled(t *testing.T, c client) {
	before := installedBuild(t, c.guest)
	data := c.json(t, 10*time.Minute, "upgrade", "--admin", c.admin, "--reconcile")
	if data["target"] != c.target || data["report"] == nil {
		t.Fatalf("installed reconcile: %v", data)
	}
	if after := installedBuild(t, c.guest); after != before {
		t.Fatalf("installed reconcile changed the host binary: %s -> %s", before, after)
	}
}

// rollBackToBaseline upgrades to a build whose verify step always fails. The
// host restores the baseline binary and store, accepts the baseline's
// version-only ping through the real forced-command dispatcher, and reports
// upgrade_rolled_back to the client despite the updater's nonzero exit.
func rollBackToBaseline(t *testing.T, c client, fault string, want fixtureReply) {
	g := c.guest
	before := installedBuild(t, g)
	failure := c.failure(t, 15*time.Minute, "upgrade", "--admin", c.admin, "--host-binary", fault)
	details, _ := failure["details"].(map[string]any)
	if failure["code"] != "upgrade_rolled_back" || details["step"] != "verify" {
		t.Fatalf("fault build was not rolled back at verify: %v", failure)
	}
	if after := installedBuild(t, g); after != before {
		t.Fatalf("rollback left %s installed, want the baseline %s", after, before)
	}
	assertUpgradeSettled(t, g)
	probe(t, g, want)
	refuseOtherBuild(t, c)
}

// assertUpgradeSettled checks that admission is open and the upgrade left no
// record, backups or uploads behind. Under set -e every check, including the
// listing of the stage directory, fails the command on its own.
func assertUpgradeSettled(t *testing.T, g *vm) {
	t.Helper()
	g.mustRoot(t, fmt.Sprintf(`set -eu
grep -Eq '"open": *true' %s
test ! -e /var/lib/brine/upgrade.json
test ! -e /var/lib/brine/rollback
uploads=$(ls -A /var/lib/brine/stage)
test -z "$uploads"`, admissionState))
}

// installedBuild is the SHA-256 of the guest's installed Brine binary.
func installedBuild(t *testing.T, g *vm) string {
	t.Helper()
	out, err := g.root(t, time.Minute, "sha256sum /usr/local/bin/brine")
	if err != nil {
		t.Fatal(err)
	}
	build, _, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	return build
}

// holdAdmissionLease acquires a shared lock on the host admission file in a
// detached guest process so an upgrade closes admission and pauses until
// leaseRelease is created.
func holdAdmissionLease(t *testing.T, g *vm) {
	t.Helper()
	g.mustRoot(t, fmt.Sprintf(`rm -f %[1]s %[2]s
setsid flock -s %[3]s sh -c 'touch %[1]s; while [ ! -e %[2]s ]; do sleep 0.2; done' > /dev/null 2>&1 < /dev/null &`, leaseHeld, leaseRelease, admissionLock))
	t.Cleanup(func() { _, _ = g.root(t, time.Minute, "touch "+leaseRelease) })
	awaitGuest(t, g, "test -e "+leaseHeld, nil)
}

// upgradeWhileFenced holds a shared admission lease on the guest, like a
// running worker, so the upgrade waits with admission closed while the
// stateless app keeps serving through the pause.
func upgradeWhileFenced(t *testing.T, c client, source string, want fixtureReply) {
	g := c.guest
	holdAdmissionLease(t, g)

	upgrade := startCommand(t, c.command, 15*time.Minute, "upgrade", "--admin", c.admin, "--host-binary", c.binary, "--target", c.target, "--json", "--no-input")
	failed := func(err error) {
		stdout, stderr := upgrade.output()
		t.Fatalf("brine upgrade: %v\nstdout: %s\nstderr: %s\n%s", err, stdout, stderr, c.diagnose(t, string(stderr)))
	}

	awaitGuest(t, g, `grep -Eq '"open": *false' `+admissionState, upgrade)
	probe(t, g, want)
	g.mustRoot(t, "test ! -e /var/lib/brine/upgrade.json")
	g.mustRoot(t, "touch "+leaseRelease)
	select {
	case <-upgrade.done:
	case <-time.After(10 * time.Minute):
		failed(fmt.Errorf("still running after the lease was released: %w", upgrade.stop()))
	}
	if upgrade.err != nil {
		failed(upgrade.err)
	}
	stdout, _ := upgrade.output()
	var envelope struct {
		OK   bool `json:"ok"`
		Data struct {
			Source  string `json:"source"`
			Build   string `json:"build"`
			Changed bool   `json:"changed"`
		} `json:"data"`
	}
	if json.Unmarshal(stdout, &envelope) != nil || !envelope.OK || !envelope.Data.Changed || envelope.Data.Source != source {
		failed(fmt.Errorf("unexpected outcome"))
	}
	probe(t, g, want)
	assertUpgradeSettled(t, g)
	g.mustRoot(t, fmt.Sprintf(`printf '%%s  /usr/local/bin/brine\n' %s | sha256sum -c --status`, envelope.Data.Build))
}

// fencePersistentDuringUpgrade exercises the installed binary's own
// ExecStartPre writer-permit gate during a live upgrade fence. Holding a
// shared admission lease pauses a fault-binary upgrade with admission closed:
// the stateless app keeps serving, restarting the persistent systemd unit
// fails closed into the failed state, releasing the lease rolls the fault
// build back to the installed binary and reopens admission, and an explicit
// Brine start brings the persistent app back online.
func fencePersistentDuringUpgrade(t *testing.T, c client, fault string, wantStateless, wantPersistent fixtureReply) {
	g := c.guest
	before := installedBuild(t, g)
	holdAdmissionLease(t, g)

	upgrade := startCommand(t, c.command, 15*time.Minute, "upgrade", "--admin", c.admin, "--host-binary", fault, "--target", c.target, "--json", "--no-input")
	awaitGuest(t, g, `grep -Eq '"open": *false' `+admissionState, upgrade)
	probe(t, g, wantStateless)
	assertPersistentRestartRefused(t, g, upgrade)
	g.mustRoot(t, "touch "+leaseRelease)
	select {
	case <-upgrade.done:
	case <-time.After(10 * time.Minute):
		stdout, stderr := upgrade.output()
		t.Fatalf("fault upgrade still running after lease release: %v\nstdout: %s\nstderr: %s", upgrade.stop(), stdout, stderr)
	}
	stdout, stderr := upgrade.output()
	var envelope struct {
		OK    bool           `json:"ok"`
		Error map[string]any `json:"error"`
	}
	if upgrade.err == nil || json.Unmarshal(stdout, &envelope) != nil || envelope.OK || envelope.Error == nil {
		t.Fatalf("fault upgrade did not roll back with an error envelope: %v\nstdout: %s\nstderr: %s", upgrade.err, stdout, stderr)
	}
	details, _ := envelope.Error["details"].(map[string]any)
	if envelope.Error["code"] != "upgrade_rolled_back" || details["step"] != "verify" {
		t.Fatalf("fault upgrade did not roll back at verify: %v", envelope.Error)
	}
	if after := installedBuild(t, g); after != before {
		t.Fatalf("rollback left %s installed, want %s", after, before)
	}
	assertUpgradeSettled(t, g)
	probe(t, g, wantStateless)
	if out, err := runnerSystemctl(t, g, "is-active", persistentApp+".service"); err == nil {
		t.Fatalf("persistent app became active before explicit start:\n%s", out)
	}
	startPersistent(t, c, wantPersistent)
	probe(t, g, wantStateless)
}

// assertPersistentRestartRefused restarts the persistent app's systemd unit
// while the upgrade fence is closed and checks that ExecStartPre writer-permit
// specifically exits nonzero before writer-attempt runs, settling in failed.
func assertPersistentRestartRefused(t *testing.T, g *vm, upgrade *running) {
	t.Helper()
	if out, err := runnerSystemctl(t, g, "restart", persistentApp+".service"); err == nil {
		t.Fatalf("persistent app restarted while the upgrade fence was closed:\n%s", out)
	}
	checkFailed := fmt.Sprintf(`uid=$(id -u brine) && [ "$(runuser -u brine -- env XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" systemctl --user show -p ActiveState --value %s.service)" = "failed" ]`, persistentApp)
	awaitGuest(t, g, checkFailed, upgrade)
	out, err := runnerSystemctl(t, g, "show", "-p", "ExecStartPre", persistentApp+".service")
	if err != nil {
		t.Fatalf("inspect ExecStartPre for %s.service: %v\n%s", persistentApp, err, out)
	}
	assertWriterPermitFailedBeforeAttempt(t, string(out))
}

func assertWriterPermitFailedBeforeAttempt(t *testing.T, output string) {
	t.Helper()
	var permit, attempt map[string]string
	for _, line := range strings.Split(output, "\n") {
		fields, ok := parseExecStartPre(line)
		if !ok || fields["path"] != "/usr/local/bin/brine" {
			continue
		}
		argv := fields["argv[]"]
		if strings.Contains(argv, "host writer-permit") {
			permit = fields
		}
		if strings.Contains(argv, "host writer-attempt") {
			attempt = fields
		}
	}
	if permit == nil {
		t.Fatalf("ExecStartPre missing writer-permit entry:\n%s", output)
	}
	if permit["pid"] == "" || permit["pid"] == "0" || permit["code"] != "exited" || permit["status"] == "" || permit["status"] == "0" || permit["status"] == "0/0" {
		t.Fatalf("writer-permit did not exit nonzero (pid=%q code=%q status=%q):\n%s", permit["pid"], permit["code"], permit["status"], output)
	}
	if attempt == nil {
		t.Fatalf("ExecStartPre missing writer-attempt entry:\n%s", output)
	}
	if attempt["pid"] != "0" || attempt["code"] != "(null)" {
		t.Fatalf("writer-attempt unexpectedly ran (pid=%q code=%q status=%q):\n%s", attempt["pid"], attempt["code"], attempt["status"], output)
	}
}

func parseExecStartPre(line string) (map[string]string, bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStartPre={")
	if !ok {
		return nil, false
	}
	body, ok = strings.CutSuffix(body, "}")
	if !ok {
		return nil, false
	}
	fields := map[string]string{}
	for _, part := range strings.Split(body, ";") {
		key, value, hasEq := strings.Cut(strings.TrimSpace(part), "=")
		if !hasEq {
			continue
		}
		fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return fields, true
}

// running is a started command. Its output is read only after it exited,
// and the test's cleanup cancels and waits for it on every path.
type running struct {
	cancel         context.CancelFunc
	done           chan struct{}
	err            error
	stdout, stderr bytes.Buffer
}

func startCommand(t *testing.T, command func(context.Context, ...string) *exec.Cmd, timeout time.Duration, args ...string) *running {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	r := &running{cancel: cancel, done: make(chan struct{})}
	cmd := command(ctx, args...)
	cmd.Stdout, cmd.Stderr = &r.stdout, &r.stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		r.err = cmd.Wait()
		close(r.done)
	}()
	t.Cleanup(func() { _ = r.stop() })
	return r
}

// exited reports whether the command has exited.
func (r *running) exited() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// stop cancels the command and waits for it to exit.
func (r *running) stop() error {
	r.cancel()
	<-r.done
	return r.err
}

// output stops the command if it still runs and returns what it wrote.
func (r *running) output() (stdout, stderr []byte) {
	_ = r.stop()
	return r.stdout.Bytes(), r.stderr.Bytes()
}

// upgradeAgain reruns the same upgrade, which finds the host current.
func upgradeAgain(t *testing.T, c client, source string) {
	data := c.json(t, 10*time.Minute, "upgrade", "--admin", c.admin, "--host-binary", c.binary)
	if data["changed"] != false || data["source"] != source {
		t.Fatalf("rerun changed the host: %v", data)
	}
}

// awaitGuest polls a root command on the guest until it succeeds. When
// command is set, its exiting first fails the wait.
func awaitGuest(t *testing.T, g *vm, check string, command *running) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		if _, err := g.root(t, time.Minute, check); err == nil {
			return
		}
		if command != nil && command.exited() {
			stdout, stderr := command.output()
			t.Fatalf("command ended before %q held: %v\nstdout: %s\nstderr: %s", check, command.err, stdout, stderr)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%q never held", check)
		}
		time.Sleep(time.Second)
	}
}

// failure runs a machine-mode command that must fail and returns its error.
func (c client) failure(t *testing.T, timeout time.Duration, args ...string) map[string]any {
	t.Helper()
	args = append(args, "--target", c.target, "--json", "--no-input")
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := c.command(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var envelope struct {
		OK    bool           `json:"ok"`
		Error map[string]any `json:"error"`
	}
	if err == nil || json.Unmarshal(stdout.Bytes(), &envelope) != nil || envelope.OK || envelope.Error == nil {
		t.Fatalf("brine %s did not fail with an envelope: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, stdout.Bytes(), stderr.Bytes())
	}
	return envelope.Error
}
