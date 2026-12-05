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
	want := "brine upgrade --target " + c.target + " --admin DEST"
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
	g.mustRoot(t, fmt.Sprintf(`grep -Eq '"open": *true' %s
test ! -e /var/lib/brine/upgrade.json
test ! -e /var/lib/brine/rollback
test -z "$(ls -A /var/lib/brine/stage)"`, admissionState))
	probe(t, g, want)
	refuseOtherBuild(t, c)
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

// upgradeWhileFenced holds a shared admission lease on the guest, like a
// running worker, so the upgrade waits with admission closed. The app keeps
// serving through the pause and after the upgrade.
func upgradeWhileFenced(t *testing.T, c client, source string, want fixtureReply) {
	g := c.guest
	g.mustRoot(t, fmt.Sprintf(`rm -f %[1]s %[2]s
setsid flock -s %[3]s sh -c 'touch %[1]s; while [ ! -e %[2]s ]; do sleep 0.2; done' > /dev/null 2>&1 < /dev/null &`, leaseHeld, leaseRelease, admissionLock))
	t.Cleanup(func() { _, _ = g.root(t, time.Minute, "touch "+leaseRelease) })
	awaitGuest(t, g, "test -e "+leaseHeld, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := c.command(ctx, "upgrade", "--admin", c.admin, "--host-binary", c.binary, "--target", c.target, "--json", "--no-input")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	failed := func(err error) {
		t.Fatalf("brine upgrade: %v\nstdout: %s\nstderr: %s\n%s", err, stdout.Bytes(), stderr.Bytes(), c.diagnose(t, stderr.String()))
	}

	awaitGuest(t, g, `grep -Eq '"open": *false' `+admissionState, done)
	probe(t, g, want)
	g.mustRoot(t, "test ! -e /var/lib/brine/upgrade.json")
	g.mustRoot(t, "touch "+leaseRelease)
	select {
	case err := <-done:
		if err != nil {
			failed(err)
		}
	case <-time.After(10 * time.Minute):
		failed(fmt.Errorf("still running after the lease was released"))
	}
	var envelope struct {
		OK   bool `json:"ok"`
		Data struct {
			Source  string `json:"source"`
			Build   string `json:"build"`
			Changed bool   `json:"changed"`
		} `json:"data"`
	}
	if json.Unmarshal(stdout.Bytes(), &envelope) != nil || !envelope.OK || !envelope.Data.Changed || envelope.Data.Source != source {
		failed(fmt.Errorf("unexpected outcome"))
	}
	probe(t, g, want)
	g.mustRoot(t, fmt.Sprintf(`grep -Eq '"open": *true' %s
test ! -e /var/lib/brine/upgrade.json
test ! -e /var/lib/brine/rollback
printf '%%s  /usr/local/bin/brine\n' %s | sha256sum -c --status`, admissionState, envelope.Data.Build))
}

// upgradeAgain reruns the same upgrade, which finds the host current.
func upgradeAgain(t *testing.T, c client, source string) {
	data := c.json(t, 10*time.Minute, "upgrade", "--admin", c.admin, "--host-binary", c.binary)
	if data["changed"] != false || data["source"] != source {
		t.Fatalf("rerun changed the host: %v", data)
	}
}

// awaitGuest polls a root command on the guest until it succeeds. A
// command that exits first fails the wait.
func awaitGuest(t *testing.T, g *vm, check string, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		if _, err := g.root(t, time.Minute, check); err == nil {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("command ended before %q held: %v", check, err)
		default:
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
