package inventory

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/target"
)

// slowRunner answers one command only after delay, as a cold or loaded host
// does when a large binary such as podman starts for the first time.
type slowRunner struct {
	fakeRunner
	command string
	delay   time.Duration
}

func (r slowRunner) CaptureStdout(ctx context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	if strings.Join(append([]string{p}, args...), " ") != r.command {
		return r.fakeRunner.CaptureStdout(ctx, limit, p, args...)
	}
	select {
	case <-time.After(r.delay):
		return r.fakeRunner.CaptureStdout(ctx, limit, p, args...)
	case <-ctx.Done():
		return localexec.Capture{}, ctx.Err()
	}
}

func TestProbeTimeoutBoundsEachProbe(t *testing.T) {
	for _, tt := range []probeTimeoutCase{
		{"default budget", 0, target.Unknown},
		{"raised budget", 30 * time.Second, target.KnownStatus},
	} {
		t.Run(tt.name, tt.run)
	}
}

type probeTimeoutCase struct {
	name    string
	timeout time.Duration
	want    target.Status
}

// run collects on a fake clock inside its own synctest bubble.
func (tt probeTimeoutCase) run(t *testing.T) {
	synctest.Test(t, tt.verify)
}

func (tt probeTimeoutCase) verify(t *testing.T) {
	podman := collectPodmanVersion(t, tt.timeout, 4*time.Second)
	if podman.Status != tt.want {
		t.Fatalf("podman version = %+v, want %s", podman, tt.want)
	}
}

func collectPodmanVersion(t *testing.T, timeout, delay time.Duration) target.Observation[string] {
	t.Helper()
	runner := slowRunner{
		fakeRunner: fakeRunner{"uname -m": "aarch64\n", "ss -H -ltnpe": "", "ss -H -lunpe": "", "df -B1 --output=avail /home": "Avail\n42\n", "podman version --format json": `{"Client":{"Version":"5.4.2"}}`},
		command:    "podman version --format json",
		delay:      delay,
	}
	collector := Collector{FS: baseFixture(), Runner: runner, IdentityKey: []byte("fixture-only-key"), ProbeTimeout: timeout}
	snapshot, err := collector.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.Versions.Podman
}
