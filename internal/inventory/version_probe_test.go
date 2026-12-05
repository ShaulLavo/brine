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

// A caller deadline shorter than the version cap still ends the probes.
func TestVersionProbesKeepTheCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		v := (Collector{Runner: versionHost(map[string]time.Duration{podmanVersion: hung})}).runtimeVersions(ctx)
		if elapsed := time.Since(start); v.Podman.Status != target.Unknown || elapsed != 5*time.Second {
			t.Fatalf("podman %s after %v, want unknown after the caller's 5s", v.Podman.Status, elapsed)
		}
	})
}
