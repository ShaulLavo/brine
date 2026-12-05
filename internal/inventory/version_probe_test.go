package inventory

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/target"
)

const (
	systemctlVersion = "systemctl --version"
	podmanVersion    = "podman version --format json"
	passtVersion     = "passt --version"
	caddyVersion     = "caddy version"
	hung             = time.Hour
)

// delayedRunner answers each command after its delay, as a cold or loaded host
// does when large binaries start. A command without a delay answers at once.
type delayedRunner struct {
	fakeRunner
	delays map[string]time.Duration
}

func (r delayedRunner) CaptureStdout(ctx context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	select {
	case <-time.After(r.delays[strings.Join(append([]string{p}, args...), " ")]):
		return r.fakeRunner.CaptureStdout(ctx, limit, p, args...)
	case <-ctx.Done():
		return localexec.Capture{}, ctx.Err()
	}
}

func versionHost(delays map[string]time.Duration) delayedRunner {
	return delayedRunner{
		fakeRunner: fakeRunner{
			"uname -m": "aarch64\n", "ss -H -ltnpe": "", "ss -H -lunpe": "", "df -B1 --output=avail /home": "Avail\n42\n",
			systemctlVersion: "systemd 257 (257.9-1~deb13u1)\n", podmanVersion: `{"Client":{"Version":"5.4.2"}}`,
			passtVersion: "passt 0.0~git20250503.587980c-2\n", caddyVersion: "v2.6.2 h1:fixture\n",
		},
		delays: delays,
	}
}

// collectVersions runs a full collection on the bubble's fake clock and
// reports the runtime versions and how long collection took.
func collectVersions(t *testing.T, ctx context.Context, delays map[string]time.Duration) (target.Versions, time.Duration) {
	t.Helper()
	start := time.Now()
	s, err := (Collector{FS: baseFixture(), Runner: versionHost(delays), IdentityKey: []byte("fixture-only-key")}).Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return s.Versions, time.Since(start)
}

func statuses(v target.Versions) []target.Status {
	return []target.Status{v.Systemd.Status, v.Podman.Status, v.Passt.Status, v.Caddy.Status}
}

func TestColdPodmanStartStaysKnown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v, _ := collectVersions(t, t.Context(), map[string]time.Duration{podmanVersion: 4 * time.Second})
		if v.Podman.Status != target.KnownStatus || *v.Podman.Value != "5.4.2" {
			t.Fatalf("podman version = %+v, want known 5.4.2", v.Podman)
		}
	})
}

// statusRequestTimeout is the bounded request a status call answers within
// (dispatch.RequestTimeout, which this package cannot import).
const statusRequestTimeout = 15 * time.Second

// A hung version probe on a slow host must not spend the time the sequential
// probes after it need, or status loses its whole snapshot to the deadline.
func TestStatusWithHungVersionProbeKeepsItsSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), statusRequestTimeout)
		defer cancel()
		delays := map[string]time.Duration{podmanVersion: hung, "ip -j addr show": 2 * time.Second, "df -B1 --output=avail /home": 2 * time.Second, "ss -H -ltnpe": 2 * time.Second, "ss -H -lunpe": 2 * time.Second}
		start := time.Now()
		s, err := (Collector{FS: baseFixture(), Runner: versionHost(delays), IdentityKey: []byte("fixture-only-key")}).CollectStatus(ctx, "app-01")
		if err != nil {
			t.Fatalf("status collection failed after %v: %v", time.Since(start), err)
		}
		want := []target.Status{target.KnownStatus, target.Unknown, target.KnownStatus, target.KnownStatus}
		if got := statuses(s.Versions); !slices.Equal(got, want) || s.FreeDiskBytes.Status != target.KnownStatus {
			t.Fatalf("versions %v, free disk %s; want %v and a known free disk", got, s.FreeDiskBytes.Status, want)
		}
		if elapsed, budget := time.Since(start), statusRequestTimeout/3+8*time.Second; elapsed != budget {
			t.Fatalf("status collection took %v, want %v", elapsed, budget)
		}
	})
}

// A collector with a raised per-probe timeout, such as enrollment's, keeps it
// for version probes too.
func TestVersionProbesKeepARaisedProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := Collector{Runner: versionHost(map[string]time.Duration{podmanVersion: 25 * time.Second}), ProbeTimeout: 30 * time.Second}
		if v := c.runtimeVersions(t.Context()); v.Podman.Status != target.KnownStatus {
			t.Fatalf("podman %s after 25s, want known under a 30s probe timeout", v.Podman.Status)
		}
	})
}

func TestHungVersionProbeIsUnknownAtItsCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v, elapsed := collectVersions(t, t.Context(), map[string]time.Duration{podmanVersion: hung})
		want := []target.Status{target.KnownStatus, target.Unknown, target.KnownStatus, target.KnownStatus}
		if got := statuses(v); !slices.Equal(got, want) || elapsed != versionProbeTimeout {
			t.Fatalf("versions %v after %v, want %v after %v", got, elapsed, want, versionProbeTimeout)
		}
	})
}

func TestVersionProbesTakeTheSlowestNotTheSum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delays := map[string]time.Duration{systemctlVersion: 2 * time.Second, podmanVersion: 4 * time.Second, passtVersion: time.Second, caddyVersion: 3 * time.Second}
		v, elapsed := collectVersions(t, t.Context(), delays)
		if got := statuses(v); !slices.Equal(got, []target.Status{target.KnownStatus, target.KnownStatus, target.KnownStatus, target.KnownStatus}) || elapsed != 4*time.Second {
			t.Fatalf("versions %v after %v, want all known after 4s", got, elapsed)
		}
	})
}

// A short caller deadline shrinks the version budget, but never below the
// per-probe timeout.
func TestVersionBudgetShrinksToTheProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		v := (Collector{Runner: versionHost(map[string]time.Duration{podmanVersion: hung})}).runtimeVersions(ctx)
		if elapsed := time.Since(start); v.Podman.Status != target.Unknown || elapsed != defaultProbeTimeout {
			t.Fatalf("podman %s after %v, want unknown after %v", v.Podman.Status, elapsed, defaultProbeTimeout)
		}
	})
}

// A caller deadline shorter than the probe timeout still ends the probes.
func TestVersionProbesKeepTheCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		v := (Collector{Runner: versionHost(map[string]time.Duration{podmanVersion: hung}), ProbeTimeout: 30 * time.Second}).runtimeVersions(ctx)
		if elapsed := time.Since(start); v.Podman.Status != target.Unknown || elapsed != 5*time.Second {
			t.Fatalf("podman %s after %v, want unknown after the caller's 5s", v.Podman.Status, elapsed)
		}
	})
}
