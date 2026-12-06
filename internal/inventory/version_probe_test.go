package inventory

import (
	"context"
	"fmt"
	"math/rand/v2"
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
// When reap is non-zero, a cancelled command waits reap before returning to
// model bounded subprocess teardown.
type delayedRunner struct {
	fakeRunner
	delays map[string]time.Duration
	reap   time.Duration
}

func (r delayedRunner) CaptureStdout(ctx context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	select {
	case <-time.After(r.delays[strings.Join(append([]string{p}, args...), " ")]):
		return r.fakeRunner.CaptureStdout(ctx, limit, p, args...)
	case <-ctx.Done():
		if r.reap > 0 {
			time.Sleep(r.reap)
		}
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

// serialProbes run one after another after the version probes start, in a
// status collection of versionHost.
var serialProbes = []string{"ip -j addr show", "df -B1 --output=avail /home", "ss -H -ltnpe", "ss -H -lunpe", caddyAdminConfig, "caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile"}

const (
	caddyAdminConfig = "curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/"
	dpkgQuery        = "dpkg-query -W -f=${Version} passt"
)

// collectHungStatus runs a status collection of versionHost under the status
// deadline on the bubble's fake clock.
func collectHungStatus(t *testing.T, deadline time.Duration, delays map[string]time.Duration) (target.Snapshot, time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), deadline)
	defer cancel()
	start := time.Now()
	s, err := (Collector{FS: baseFixture(), Runner: versionHost(delays), IdentityKey: []byte("fixture-only-key")}).CollectStatus(ctx, "app-01")
	return s, time.Since(start), err
}

// A hung version probe on a slow host must not spend the time the serial
// probes need, or status loses its whole snapshot to the deadline.
func TestStatusWithHungVersionProbeKeepsItsSnapshot(t *testing.T) {
	for _, delay := range []time.Duration{2 * time.Second, 2600 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) { synctest.Test(t, hungPodmanStatus(delay)) })
	}
}

func hungPodmanStatus(delay time.Duration) func(*testing.T) {
	return func(t *testing.T) {
		delays := map[string]time.Duration{podmanVersion: hung}
		for _, probe := range serialProbes[:4] {
			delays[probe] = delay
		}
		s, elapsed, err := collectHungStatus(t, statusRequestTimeout, delays)
		if err != nil {
			t.Fatalf("status collection failed after %v: %v", elapsed, err)
		}
		want := []target.Status{target.KnownStatus, target.Unknown, target.KnownStatus, target.KnownStatus}
		if got := statuses(s.Versions); !slices.Equal(got, want) || s.FreeDiskBytes.Status != target.KnownStatus {
			t.Fatalf("versions %v, free disk %s; want %v and a known free disk", got, s.FreeDiskBytes.Status, want)
		}
		if serial := 4 * delay; elapsed != max(serial, versionProbeTimeout) {
			t.Fatalf("status collection took %v, want the longer of the serial probes' %v and the version cap", elapsed, serial)
		}
	}
}

// For any probe delays under the per-probe timeout (including prefix probes,
// subprocess teardown, and a passt package fallback hitting its cap), a hung
// podman and any request deadline, status keeps its snapshot whenever probing
// one after another, each capped at the per-probe timeout, would have fit the
// deadline.
func TestStatusKeepsItsSnapshotWheneverSerialProbingFits(t *testing.T) {
	rng := rand.New(rand.NewPCG(283, 15)) //nolint:gosec // A fixed seed keeps the generated hosts reproducible.
	fitting := 0
	for i := range 1000 {
		deadline := time.Duration(5+rng.IntN(16)) * time.Second
		delays, reap, serial := randomStatusDelays(rng)
		if serial >= deadline {
			continue
		}
		fitting++
		t.Run(fmt.Sprint(i), runFittingStatus(deadline, serial, delays, reap))
	}
	if fitting < 100 {
		t.Fatalf("only %d of 1000 generated hosts fit their deadline", fitting)
	}
}

func runFittingStatus(deadline, serial time.Duration, delays map[string]time.Duration, reap time.Duration) func(*testing.T) {
	return func(t *testing.T) { synctest.Test(t, checkFittingStatus(deadline, serial, delays, reap)) }
}

func checkFittingStatus(deadline, serial time.Duration, delays map[string]time.Duration, reap time.Duration) func(*testing.T) {
	return func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), deadline)
		defer cancel()
		runner := versionHost(delays)
		runner.reap = reap
		runner.fakeRunner[dpkgQuery] = "0.0~git20250503.587980c-2\n"
		start := time.Now()
		if _, err := (Collector{FS: baseFixture(), Runner: runner, IdentityKey: []byte("fixture-only-key")}).CollectStatus(ctx, "app-01"); err != nil {
			t.Fatalf("delays %v (reap %v) fit a %v deadline in %v one after another, but status failed after %v: %v", delays, reap, deadline, serial, time.Since(start), err)
		}
	}
}

// randomStatusDelays draws delays under the per-probe timeout for every probe
// (including the uname prefix), a bounded subprocess teardown delay, a hung
// podman version, and sometimes a passt fallback that answers slowly or hits
// its cap. It returns the delays, teardown delay, and serial runtime.
func randomStatusDelays(rng *rand.Rand) (map[string]time.Duration, time.Duration, time.Duration) {
	// Half the probes answer at once, so short deadlines also see fitting hosts.
	under := func() time.Duration { return time.Duration(rng.IntN(2)*rng.IntN(30)) * 100 * time.Millisecond }
	reap := time.Duration(rng.IntN(4)) * 25 * time.Millisecond
	delays := map[string]time.Duration{
		"uname -m":       under(),
		podmanVersion:    hung,
		systemctlVersion: under(),
		caddyVersion:     under(),
		passtVersion:     under(),
	}
	serial := delays["uname -m"] + defaultProbeTimeout + reap + delays[systemctlVersion] + delays[caddyVersion] + delays[passtVersion]
	if rng.IntN(2) == 0 {
		serial += defaultProbeTimeout + reap - delays[passtVersion]
		delays[passtVersion] = hung
		if rng.IntN(2) == 0 {
			delays[dpkgQuery] = hung
			serial += defaultProbeTimeout + reap
		} else {
			delays[dpkgQuery] = under()
			serial += delays[dpkgQuery]
		}
	}
	for _, probe := range serialProbes {
		delays[probe] = under()
		serial += delays[probe]
	}
	return delays, reap, serial
}

// A prefix cost, hung podman with subprocess teardown, and an immediate or
// hung passt fallback must not lose a status snapshot at the 15 s boundary.
func TestStatusDeadlineBoundariesWithPasstFallback(t *testing.T) {
	for _, tc := range []passtFallbackBoundaryCase{
		{
			name:          "unparseable passt with near-cap fallback",
			versionStdout: "unparseable\n",
			passtDelay:    0,
			dpkgDelay:     2990 * time.Millisecond,
			wantPasst:     target.KnownStatus,
		},
		{
			name:          "unparseable passt with hung fallback",
			versionStdout: "unparseable\n",
			passtDelay:    0,
			dpkgDelay:     hung,
			wantPasst:     target.Unknown,
		},
		{
			name:          "hung passt with hung fallback",
			versionStdout: "passt 0.0~git20250503.587980c-2\n",
			passtDelay:    hung,
			dpkgDelay:     hung,
			wantPasst:     target.Unknown,
		},
	} {
		t.Run(tc.name, tc.run)
	}
}

type passtFallbackBoundaryCase struct {
	name          string
	versionStdout string
	passtDelay    time.Duration
	dpkgDelay     time.Duration
	wantPasst     target.Status
}

func (tc passtFallbackBoundaryCase) run(t *testing.T) {
	synctest.Test(t, tc.verify)
}

func (tc passtFallbackBoundaryCase) verify(t *testing.T) {
	delays := map[string]time.Duration{
		"uname -m":    2600 * time.Millisecond,
		podmanVersion: hung,
		passtVersion:  tc.passtDelay,
		dpkgQuery:     tc.dpkgDelay,
	}
	for _, probe := range serialProbes[:4] {
		delays[probe] = time.Second
	}
	runner := versionHost(delays)
	runner.reap = 25 * time.Millisecond
	runner.fakeRunner[passtVersion] = tc.versionStdout
	runner.fakeRunner[dpkgQuery] = "0.0~git20250503.587980c-2\n"
	ctx, cancel := context.WithTimeout(t.Context(), statusRequestTimeout)
	defer cancel()
	start := time.Now()
	s, err := (Collector{FS: baseFixture(), Runner: runner, IdentityKey: []byte("fixture-only-key")}).CollectStatus(ctx, "app-01")
	if err != nil {
		t.Fatalf("status collection failed after %v: %v", time.Since(start), err)
	}
	if s.Versions.Podman.Status != target.Unknown || s.Versions.Passt.Status != tc.wantPasst {
		t.Fatalf("podman=%s passt=%s, want unknown and %s", s.Versions.Podman.Status, s.Versions.Passt.Status, tc.wantPasst)
	}
}

// A collector with a raised per-probe timeout, such as enrollment's, keeps it
// for version probes too.
func TestVersionProbesKeepARaisedProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := Collector{Runner: versionHost(map[string]time.Duration{podmanVersion: 25 * time.Second}), ProbeTimeout: 30 * time.Second}
		if v := c.startRuntimeVersions(t.Context()).wait(); v.Podman.Status != target.KnownStatus {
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
		v := (Collector{Runner: versionHost(map[string]time.Duration{podmanVersion: hung})}).startRuntimeVersions(ctx).wait()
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
		v := (Collector{Runner: versionHost(map[string]time.Duration{podmanVersion: hung}), ProbeTimeout: 30 * time.Second}).startRuntimeVersions(ctx).wait()
		if elapsed := time.Since(start); v.Podman.Status != target.Unknown || elapsed != 5*time.Second {
			t.Fatalf("podman %s after %v, want unknown after the caller's 5s", v.Podman.Status, elapsed)
		}
	})
}
