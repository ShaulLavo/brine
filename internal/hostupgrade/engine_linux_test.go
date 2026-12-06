//go:build linux

package hostupgrade

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	_ "modernc.org/sqlite"
)

const (
	newSource    = "0.1.78+1111111111111111111111111111111111111111"
	legacyBinary = "brine test binary\nversion-only ping\n"
	brokenBinary = "brine test binary\nbroken\n"
	// stagedMark is written into the staged store's header so a test can
	// tell the migrated store from the original without changing rows.
	stagedMark = 7
)

var newBinary = "brine test binary\nsource=" + newSource + "\n"

var errStageUnfenced = errors.New("staging needs closed admission and the exclusive lease")

// testHost plays root and the runner with the current user. Ping answers as
// the installed file's content says, so a test can install a binary that
// predates the source and build fields, or one that cannot answer.
type testHost struct {
	root            string
	stageErr        error
	checkStoreCalls int
	followUpCalls   int
}

func (h *testHost) path(name string) string { return filepath.Join(h.root, name) }

func (h *testHost) LockEnrollment(context.Context) (io.Closer, error) {
	f, err := os.OpenFile(h.path("enrollment.lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func (h *testHost) AdmissionOpen(context.Context) (bool, error) {
	raw, err := os.ReadFile(h.path("admission.json"))
	if err != nil {
		return false, err
	}
	var state struct{ Open bool }
	if err := json.Unmarshal(raw, &state); err != nil {
		return false, err
	}
	return state.Open, nil
}

func (h *testHost) SetAdmission(_ context.Context, open bool) error {
	raw, err := json.Marshal(map[string]any{"version": 1, "open": open})
	if err != nil {
		return err
	}
	return writeFileSynced(h.path("admission.json"), raw, 0644)
}

func (h *testHost) admissionOpen(t *testing.T) bool {
	t.Helper()
	raw, err := os.ReadFile(h.path("admission.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state struct{ Open bool }
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state.Open
}

type fileLease struct{ f *os.File }

func (l fileLease) Close() error   { return l.f.Close() }
func (l fileLease) File() *os.File { return l.f }

func (h *testHost) Drain(ctx context.Context) (Lease, error) {
	f, err := os.OpenFile(h.path("admission.lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return fileLease{f}, nil
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// lease mimics an admitted request: a shared flock plus an open marker.
func (h *testHost) lease() (*os.File, error) {
	f, err := os.OpenFile(h.path("admission.lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(errors.New("admission closed"), f.Close())
	}
	raw, err := os.ReadFile(h.path("admission.json"))
	if err != nil || !bytes.Contains(raw, []byte(`"open":true`)) {
		return nil, errors.Join(errors.New("admission closed"), err, f.Close())
	}
	return f, nil
}

// StageStore refuses unless the handed lease holds the exclusive flock and
// admission is closed, as host upgrade-store does.
func (h *testHost) StageStore(ctx context.Context, _ string, lease *os.File) error {
	if h.stageErr != nil {
		return h.stageErr
	}
	if err := h.holdsExclusive(lease); err != nil {
		return errors.Join(errStageUnfenced, err)
	}
	raw, err := os.ReadFile(h.path("admission.json"))
	if err != nil || !bytes.Contains(raw, []byte(`"open":false`)) {
		return errors.Join(errStageUnfenced, err)
	}
	if err := store.StageUpgrade(ctx, h.path("state")); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: h.path("state/" + store.UpgradeStageName)}).String())
	if err != nil {
		return err
	}
	_, err = db.Exec("PRAGMA application_id = 7")
	return errors.Join(err, db.Close())
}

// holdsExclusive mirrors admission.Directory.HoldsExclusive for the test
// host's lock file.
func (h *testHost) holdsExclusive(lease *os.File) error {
	probe, err := os.Open(h.path("admission.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = probe.Close() }()
	if !os.SameFile(mustStat(probe), mustStat(lease)) {
		return errors.New("not the admission lock")
	}
	if syscall.Flock(int(probe.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil {
		return errors.New("nothing holds the exclusive lease")
	}
	return syscall.Flock(int(lease.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func mustStat(f *os.File) os.FileInfo {
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	return info
}

func (h *testHost) CheckStore(ctx context.Context) error {
	h.checkStoreCalls++
	return store.CheckInitialized(ctx, h.path("state"))
}

func (h *testHost) Ping(context.Context) (dispatch.PingData, error) {
	installed := h.path("bin/brine")
	raw, err := os.ReadFile(installed) // #nosec G304 -- Fake installed binary in this test's temp host.
	if err != nil {
		return dispatch.PingData{}, err
	}
	text := string(raw)
	if strings.Contains(text, "broken") {
		return dispatch.PingData{}, errors.New("installed binary did not answer")
	}
	ping := dispatch.PingData{ServerVersion: "0.1.77", ProtocolVersions: []int{1}}
	if version, ok := binaryField(text, "version="); ok {
		ping.ServerVersion = version
	}
	if strings.Contains(text, "version-only") {
		return ping, nil
	}
	source, ok := binaryField(text, "source=")
	if !ok {
		return ping, nil
	}
	if _, hasExplicitVersion := binaryField(text, "version="); !hasExplicitVersion {
		ping.ServerVersion, _, _ = strings.Cut(source, "+")
	}
	build, err := buildsource.FileSHA256(installed)
	if err != nil {
		return dispatch.PingData{}, err
	}
	ping.Source, ping.Build = &source, &build
	return ping, nil
}

func binaryField(text, prefix string) (string, bool) {
	for _, line := range strings.Split(text, "\n") {
		if value, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// FollowUp needs a shared lease and an open marker, as a restricted read does.
func (h *testHost) FollowUp(ctx context.Context, source string) error {
	h.followUpCalls++
	if source != newSource {
		return errors.New("follow-up bound to another source")
	}
	lease, err := h.lease()
	if err != nil {
		return err
	}
	defer func() { _ = lease.Close() }()
	s, err := store.OpenReadOnly(ctx, h.path("state"))
	if err != nil {
		return err
	}
	return s.Close()
}

func (*testHost) Runner() (int, int, error) { return os.Getuid(), os.Getgid(), nil }
func (*testHost) Owner() (int, int)         { return os.Getuid(), os.Getgid() }

type fixture struct {
	host   *testHost
	engine *Engine
	req    Request
}

func setup(t testing.TB, root, staged string) *fixture {
	t.Helper()
	host := &testHost{root: root}
	paths := Paths{Binary: host.path("bin/brine"), Dir: host.path("var"), StateDir: host.path("state")}
	for _, dir := range []string{"bin", "var/stage", "state"} {
		if err := os.MkdirAll(host.path(dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(paths.Binary, []byte(legacyBinary), 0755); err != nil { // #nosec G306 -- Fake executable in this test's temp host.
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedPath(paths), []byte(staged), 0755); err != nil { // #nosec G306 -- Fake executable in this test's temp host.
		t.Fatal(err)
	}
	for _, name := range []string{"control.db", "control.db-wal"} {
		raw, err := os.ReadFile(filepath.Join("../store/testdata/v38-populated", name)) // #nosec G304 -- Fixed committed fixture file.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.StateDir, name), raw, 0600); err != nil { // #nosec G703 -- Fixed file name in this test's temp host.
			t.Fatal(err)
		}
	}
	for _, name := range []string{"mutation.lock", "launch.lock"} {
		if err := os.WriteFile(filepath.Join(paths.StateDir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := host.SetAdmission(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	return fixtureFor(t, host, paths, stagedPath(paths))
}

// stagedPath is the fixture's upload attempt.
func stagedPath(paths Paths) string { return filepath.Join(paths.StageDir(), "brine.attempt1") }

func fixtureFor(t testing.TB, host *testHost, paths Paths, staged string) *fixture {
	t.Helper()
	build, err := buildsource.FileSHA256(staged)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{host: host, engine: &Engine{Paths: paths, Host: host, DrainTimeout: 5 * time.Second}, req: Request{Staged: staged, Build: build, Source: newSource}}
}

// reload rebuilds the fixture over an existing root for a rerun.
func reload(t testing.TB, root string) *fixture { t.Helper(); return reloadAs(t, root, stagedPath) }

// reloadAs rebuilds the fixture for the attempt that runs upload's file.
func reloadAs(t testing.TB, root string, upload func(Paths) string) *fixture {
	t.Helper()
	host := &testHost{root: root}
	paths := Paths{Binary: host.path("bin/brine"), Dir: host.path("var"), StateDir: host.path("state")}
	return fixtureFor(t, host, paths, upload(paths))
}

func liveRows(t *testing.T, dir string) string {
	t.Helper()
	s, err := store.OpenReadOnly(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	apps, err := s.AppNames(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, app := range apps {
		current, err := s.CurrentRelease(t.Context(), app)
		if err != nil {
			t.Fatal(err)
		}
		previous, err := s.PreviousRelease(t.Context(), app)
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString(app + ":" + current.ID + ":" + previous.ID + "\n")
	}
	unfinished, err := s.ListUnfinished(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b.WriteString(strings.Repeat("u", len(unfinished)))
	return b.String()
}

func applicationID(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- File in this test's temp host.
	if err != nil || len(raw) < 72 {
		t.Fatal("store header", err)
	}
	return int(raw[68])<<24 | int(raw[69])<<16 | int(raw[70])<<8 | int(raw[71])
}

// assertPair checks that the binary and store moved together and that
// nothing of the upgrade is left behind.
func assertPair(t *testing.T, f *fixture, upgraded bool) {
	t.Helper()
	installed, err := os.ReadFile(f.engine.Paths.Binary)
	if err != nil {
		t.Fatal(err)
	}
	mark := applicationID(t, f.engine.Paths.liveStore())
	if upgraded != (string(installed) == newBinary) || upgraded != (mark == stagedMark) {
		t.Fatalf("incoherent pair: binary %q store mark %d, want upgraded=%v", installed, mark, upgraded)
	}
	if !f.host.admissionOpen(t) {
		t.Fatal("admission left closed")
	}
	for _, leftover := range []string{f.engine.Paths.record(), f.engine.Paths.rollback(), f.engine.Paths.stagedStore()} {
		if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("upgrade left", leftover, err)
		}
	}
	if uploads, err := os.ReadDir(f.engine.Paths.StageDir()); err != nil || len(uploads) != 0 {
		t.Fatal("upgrade left uploads", uploads, err)
	}
	if upgraded {
		assertUpgradedStore(t, f.engine.Paths.StateDir)
		return
	}
	assertLegacyV38Store(t, f.engine.Paths.StateDir)
}

const wantReleaseHistory = "hello:01a245a9ba35b336f5017001b438deb982b3e706ccaa:01a245a9ba0d268192dfd7c434537c0b1e4114d07944"

func assertUpgradedStore(t *testing.T, stateDir string) {
	t.Helper()
	if err := store.CheckInitialized(t.Context(), stateDir); err != nil {
		t.Fatal(err)
	}
	if rows := liveRows(t, stateDir); !strings.Contains(rows, wantReleaseHistory) {
		t.Fatal("release history lost", rows)
	}
}

func assertLegacyV38Store(t *testing.T, stateDir string) {
	t.Helper()
	var schemaErr *store.SchemaError
	if err := store.CheckInitialized(t.Context(), stateDir); !errors.As(err, &schemaErr) || schemaErr.Version != 38 {
		t.Fatalf("expected v39 CheckInitialized to fence restored v38 store, got %v", err)
	}
	if rows := liveV38Rows(t, stateDir); !strings.Contains(rows, wantReleaseHistory) {
		t.Fatal("v38 release history lost", rows)
	}
}

func liveV38Rows(t *testing.T, dir string) string {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "control.db")}
	q := u.Query()
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(ON)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 38 {
		t.Fatalf("legacy store user_version=%d err=%v", version, err)
	}
	var check string
	if err := db.QueryRowContext(t.Context(), "PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		t.Fatalf("legacy store quick_check=%q err=%v", check, err)
	}
	rows, err := db.QueryContext(t.Context(), `SELECT a.name, r.id, COALESCE(r.previous_id, '')
		FROM apps a JOIN releases r ON r.id = a.current_release_id ORDER BY a.name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var b strings.Builder
	for rows.Next() {
		var app, cur, prev string
		if err := rows.Scan(&app, &cur, &prev); err != nil {
			t.Fatal(err)
		}
		b.WriteString(app + ":" + cur + ":" + prev + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func upgradeCode(t *testing.T, err error) (result.Code, *result.UpgradeDiagnostics) {
	t.Helper()
	var domain *result.Error
	if !errors.As(err, &domain) {
		t.Fatalf("not a domain error: %v", err)
	}
	diagnostics, _ := domain.Details().(*result.UpgradeDiagnostics)
	return domain.Code(), diagnostics
}

func TestUpgradePublishesBinaryAndStoreTogether(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	outcome, err := f.engine.Run(t.Context(), f.req)
	if err != nil || !outcome.Changed || outcome.Source != newSource || outcome.Build != f.req.Build {
		t.Fatal(outcome, err)
	}
	assertPair(t, f, true)
	if _, err := os.Lstat(f.req.Staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staged binary left", err)
	}
	again := reloadStaged(t, f, newBinary)
	outcome, err = again.engine.Run(t.Context(), again.req)
	if err != nil || outcome.Changed {
		t.Fatal("rerun of a finished upgrade changed something", outcome, err)
	}
	assertPair(t, again, true)
}

func reloadStaged(t *testing.T, f *fixture, staged string) *fixture {
	t.Helper()
	if err := os.WriteFile(f.req.Staged, []byte(staged), 0755); err != nil { // #nosec G306 -- Fake executable in this test's temp host.
		t.Fatal(err)
	}
	return reload(t, f.host.root)
}

func TestUpgradeVerifyFailureRollsBackToVersionOnlyBinary(t *testing.T) {
	f := setup(t, t.TempDir(), brokenBinary+"source="+newSource+"\n")
	_, err := f.engine.Run(t.Context(), f.req)
	code, details := upgradeCode(t, err)
	if code != result.UpgradeRolledBack || details == nil || details.Step != StepVerify {
		t.Fatal("verify failure", err)
	}
	assertPair(t, f, false)
}

func TestUpgradeMigrationErrorChangesNothing(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	f.host.stageErr = errors.New("migration failed")
	_, err := f.engine.Run(t.Context(), f.req)
	code, details := upgradeCode(t, err)
	if code != result.UpgradeRefused || details == nil || details.Step != StepStage {
		t.Fatal("migration error", err)
	}
	assertPair(t, f, false)
}

func TestUpgradeRefusesLaunchAcceptedBeforeFence(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	acceptedID := "op-accepted-before-fence"
	insertV38Operation(t, f.engine.Paths.StateDir, acceptedID, "accepted-before-fence")
	_, err := f.engine.Run(t.Context(), f.req)
	code, details := upgradeCode(t, err)
	if code != result.UpgradeRefused || details == nil || details.Step != StepFence || !slices.Equal(details.Operations, []string{acceptedID}) {
		t.Fatal("accepted launch", err)
	}
	if !f.host.admissionOpen(t) {
		t.Fatal("refusal left admission closed")
	}
	installed, err := os.ReadFile(f.engine.Paths.Binary)
	if err != nil || string(installed) != legacyBinary {
		t.Fatal("refusal replaced the binary", err)
	}
}

func TestUpgradeDrainDeadlineReopens(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	lease, err := f.host.lease()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	f.engine.DrainTimeout = 100 * time.Millisecond
	_, err = f.engine.Run(t.Context(), f.req)
	code, details := upgradeCode(t, err)
	if code != result.UpgradeRefused || details == nil || details.Step != StepFence {
		t.Fatal("drain deadline", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	assertPair(t, f, false)
}

// A stage still running for a killed updater holds the exclusive lease. The
// retry waits for it at the fence and never replaces its staging files.
func TestUpgradeRetryWaitsForAnOrphanedStage(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	orphan, err := os.OpenFile(f.host.path("admission.lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = orphan.Close() }()
	if err := syscall.Flock(int(orphan.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	stage := f.host.path("state/" + store.UpgradeStageName)
	if err := os.WriteFile(stage, []byte("orphaned stage"), 0600); err != nil {
		t.Fatal(err)
	}
	f.engine.DrainTimeout = 100 * time.Millisecond
	_, err = f.engine.Run(t.Context(), f.req)
	if code, details := upgradeCode(t, err); code != result.UpgradeRefused || details == nil || details.Step != StepFence {
		t.Fatal("retry ran beside an orphaned stage", err)
	}
	raw, err := os.ReadFile(stage) // #nosec G304 -- File in this test's temp host.
	if err != nil || string(raw) != "orphaned stage" {
		t.Fatal("retry touched the orphaned stage", string(raw), err)
	}
	if err := orphan.Close(); err != nil {
		t.Fatal(err)
	}
	retry := reloadStaged(t, f, newBinary)
	if _, err := retry.engine.Run(t.Context(), retry.req); err != nil {
		t.Fatal("retry after the orphan finished", err)
	}
	assertPair(t, retry, true)
}

const (
	helperEnv     = "BRINE_UPGRADE_HELPER_ROOT"
	helperPoint   = "BRINE_UPGRADE_HELPER_POINT"
	helperTimeout = time.Minute
)

// TestUpgradeHelperProcess is the updater a crash test kills. It runs only
// as a child of those tests.
func TestUpgradeHelperProcess(t *testing.T) {
	root := os.Getenv(helperEnv)
	if root == "" {
		t.Skip("helper process")
	}
	f := reloadAs(t, root, killedPath)
	point := os.Getenv(helperPoint)
	f.engine.Crash = killSelfAt(point)
	outcome, err := f.engine.Run(context.Background(), f.req)
	t.Fatal("helper finished without reaching", point, outcome, err, errors.Unwrap(err))
}

func killSelfAt(point string) func(string) {
	return func(at string) {
		if at != point {
			return
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
}

// killedPath is the upload of the attempt a crash test kills. The rerun
// uploads its own afterwards, as a real retry does, so it must collect this
// one.
func killedPath(paths Paths) string { return filepath.Join(paths.StageDir(), "brine.attempt0") }

// killAt runs the fixture's upload as the attempt killed at point, then
// uploads the same binary again for the rerun.
func killAt(t *testing.T, root, point string) {
	t.Helper()
	paths := reload(t, root).engine.Paths
	raw, err := os.ReadFile(stagedPath(paths))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stagedPath(paths), killedPath(paths)); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.WriteFile(stagedPath(paths), raw, 0755); err != nil { // #nosec G306 G703 -- Fake executable in this test's temp host.
			t.Fatal(err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), helperTimeout)
	defer cancel()
	// #nosec G204 G702 -- Re-executes this test binary with a fixed helper selection.
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUpgradeHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), helperEnv+"="+root, helperPoint+"="+point)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("helper did not die at %s: %v\n%s", point, err, out)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("helper exited instead of being killed at %s: %v\n%s", point, err, out)
	}
}

func TestUpgradeKilledAtEachStepEndsCoherent(t *testing.T) {
	tests := []struct {
		point    string
		staged   string
		upgraded bool
		code     result.Code
	}{
		{"fenced", newBinary, true, ""},
		{"staged", newBinary, true, ""},
		{"publishing", newBinary, false, result.UpgradeRolledBack},
		{"binary_published", newBinary, false, result.UpgradeRolledBack},
		{"store_published", newBinary, false, result.UpgradeRolledBack},
		{"verified", newBinary, false, result.UpgradeRolledBack},
		{"committed", newBinary, true, ""},
		{"reopened", newBinary, true, ""},
		{"binary_restored", brokenBinary + "source=" + newSource + "\n", false, result.UpgradeRolledBack},
		{"store_restored", brokenBinary + "source=" + newSource + "\n", false, result.UpgradeRolledBack},
		{"rolled_back", brokenBinary + "source=" + newSource + "\n", false, result.UpgradeRolledBack},
		{"rollback_reopened", brokenBinary + "source=" + newSource + "\n", false, result.UpgradeRolledBack},
	}
	for _, tt := range tests {
		t.Run(tt.point, func(t *testing.T) {
			root := t.TempDir()
			setup(t, root, tt.staged)
			killAt(t, root, tt.point)
			rerun := reload(t, root)
			_, err := rerun.engine.Run(t.Context(), rerun.req)
			assertRerun(t, err, tt.code)
			assertPair(t, rerun, tt.upgraded)
		})
	}
}

// assertRerun checks a rerun's result: success when want is empty, else the
// upgrade error code want.
func assertRerun(t *testing.T, err error, want result.Code) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatal("rerun", err)
		}
		return
	}
	if code, _ := upgradeCode(t, err); code != want {
		t.Fatal("rerun", err)
	}
}

// A retry after a rollback reopened admission must not restore the store
// again: a write made after the reopen survives.
func TestUpgradeRetryAfterRollbackReopenKeepsLaterWrites(t *testing.T) {
	root := t.TempDir()
	setup(t, root, brokenBinary+"source="+newSource+"\n")
	killAt(t, root, "rollback_reopened")
	f := reload(t, root)
	sentinel := writeV38Sentinel(t, f, "op-written-after-reopen", "written-after-reopen")
	_, err := f.engine.Run(t.Context(), f.req)
	if code, _ := upgradeCode(t, err); code != result.UpgradeRolledBack {
		t.Fatal("retry", err)
	}
	assertV38Sentinel(t, f, sentinel)
}

// A record write whose directory sync fails may or may not have reached the
// disk. The updater keeps admission closed and every backup, and the rerun
// reconciles from the record on disk: publishing rolls both files back,
// committed finishes.
func TestUpgradeRecordWriteFailureLeavesStateForTheRerun(t *testing.T) {
	tests := []struct {
		state    State
		step     string
		upgraded bool
		code     result.Code
	}{
		{Publishing, StepBackup, false, result.UpgradeRolledBack},
		{Committed, StepVerify, true, ""},
	}
	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			f := failRecordSync(t, tt.state, tt.step)
			rerun := reloadStaged(t, f, newBinary)
			_, err := rerun.engine.Run(t.Context(), rerun.req)
			assertRerun(t, err, tt.code)
			assertPair(t, rerun, tt.upgraded)
		})
	}
}

// failRecordSync runs an upgrade whose directory sync fails right after the
// record moves to state, and checks it stopped at step with admission closed
// and both backups kept.
func failRecordSync(t *testing.T, state State, step string) *fixture {
	t.Helper()
	f := setup(t, t.TempDir(), newBinary)
	f.engine.Fault = faultAt("journal_renamed:" + string(state))
	_, err := f.engine.Run(t.Context(), f.req)
	code, details := upgradeCode(t, err)
	if code != result.RecoveryRequired || details == nil || details.Step != step {
		t.Fatal("record write failure", err)
	}
	assertFencedWithBackups(t, f, state)
	return f
}

func faultAt(point string) func(string) error {
	return func(at string) error {
		if at == point {
			return errors.New("directory sync failed")
		}
		return nil
	}
}

// A retry first makes the record it found durable, so a second crash at any
// later step still finds that record and not an older one. The retry is
// killed after each step and the next run ends coherent.
func TestUpgradeRetryMakesTheRecordDurableBeforeActingOnIt(t *testing.T) {
	tests := []struct {
		state    State
		step     string
		point    string
		upgraded bool
		code     result.Code
	}{
		{Committed, StepVerify, "settled", true, ""},
		{Committed, StepVerify, "reopened", true, ""},
		{Publishing, StepBackup, "settled", false, result.UpgradeRolledBack},
		{Publishing, StepBackup, "binary_restored", false, result.UpgradeRolledBack},
		{Publishing, StepBackup, "rolled_back", false, result.UpgradeRolledBack},
		{Publishing, StepBackup, "rollback_reopened", false, result.UpgradeRolledBack},
	}
	for _, tt := range tests {
		t.Run(string(tt.state)+"/"+tt.point, func(t *testing.T) {
			f := failRecordSync(t, tt.state, tt.step)
			reloadStaged(t, f, newBinary)
			killAt(t, f.host.root, tt.point)
			rerun := reload(t, f.host.root)
			_, err := rerun.engine.Run(t.Context(), rerun.req)
			assertRerun(t, err, tt.code)
			assertPair(t, rerun, tt.upgraded)
		})
	}
}

// The retry rewrites the record before it reopens admission: when that sync
// fails too, admission stays closed and the backups stay.
func TestUpgradeRetryKeepsAdmissionClosedUntilTheRecordIsDurable(t *testing.T) {
	f := failRecordSync(t, Committed, StepVerify)
	rerun := reloadStaged(t, f, newBinary)
	rerun.engine.Fault = faultAt("journal_renamed:" + string(Committed))
	_, err := rerun.engine.Run(t.Context(), rerun.req)
	if code, details := upgradeCode(t, err); code != result.RecoveryRequired || details == nil || details.Step != StepFence {
		t.Fatal("retry acted on a record it could not make durable", err)
	}
	assertFencedWithBackups(t, rerun, Committed)
}

// A committed record found with admission still closed is verified again
// before anything is admitted to the published pair.
func TestUpgradeRetryVerifiesACommittedPairBeforeReopening(t *testing.T) {
	f := failRecordSync(t, Committed, StepVerify)
	if err := os.WriteFile(f.engine.Paths.Binary, []byte(brokenBinary), 0755); err != nil { // #nosec G306 -- Fake executable in this test's temp host.
		t.Fatal(err)
	}
	rerun := reloadStaged(t, f, newBinary)
	_, err := rerun.engine.Run(t.Context(), rerun.req)
	if code, details := upgradeCode(t, err); code != result.UpgradeUnverified || details == nil || details.Step != StepVerify {
		t.Fatal("retry reopened an unverified pair", err)
	}
	assertFencedWithBackups(t, rerun, Committed)
}

// Once admission has already reopened after a commit, a retry must not run
// the offline CheckStore check against a live store that deploys may write to.
func TestUpgradeRetryAfterReopenSkipsOfflineStoreCheck(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	killAt(t, f.host.root, "reopened")
	rerun := reloadStaged(t, f, newBinary)
	if !rerun.host.admissionOpen(t) {
		t.Fatal("reopened kill point left admission closed")
	}
	if _, err := rerun.engine.Run(t.Context(), rerun.req); err != nil {
		t.Fatal("post-reopen committed retry failed:", err)
	}
	if rerun.host.checkStoreCalls != 0 {
		t.Fatalf("post-reopen retry called CheckStore %d times, want 0", rerun.host.checkStoreCalls)
	}
	if rerun.host.followUpCalls != 1 {
		t.Fatalf("post-reopen retry called FollowUp %d times, want 1", rerun.host.followUpCalls)
	}
	assertPair(t, rerun, true)
}

// assertFencedWithBackups checks that a failed record write left admission
// closed, both backups in place and the record in state.
func assertFencedWithBackups(t *testing.T, f *fixture, state State) {
	t.Helper()
	if f.host.admissionOpen(t) {
		t.Fatal("record write failure reopened admission")
	}
	for _, backup := range []string{f.engine.Paths.prevBinary(), f.engine.Paths.prevStore()} {
		if _, err := os.Lstat(backup); err != nil {
			t.Fatal("record write failure removed a backup", backup, err)
		}
	}
	record, found, err := readRecord(f.engine.Paths.record())
	if err != nil || !found || record.State != state {
		t.Fatal("record on disk", record, found, err)
	}
}

// A second upload attempt, such as a retry after a dropped SSH connection,
// stages its own file. Losing the enrollment lock, it removes only that file
// and the running upgrade keeps its own.
func TestConcurrentAttemptKeepsTheRunningUpload(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	second := filepath.Join(f.engine.Paths.StageDir(), "brine.attempt2")
	var secondErr error
	f.engine.Crash = func(point string) {
		if point != "fenced" {
			return
		}
		if err := os.WriteFile(second, []byte(newBinary), 0755); err != nil { // #nosec G306 -- Fake executable in this test's temp host.
			t.Fatal(err)
		}
		retry := fixtureFor(t, &testHost{root: f.host.root}, f.engine.Paths, second)
		_, secondErr = retry.engine.Run(t.Context(), retry.req)
		if _, err := os.Lstat(f.req.Staged); err != nil {
			t.Error("the losing attempt removed the running upload", err)
		}
	}
	if _, err := f.engine.Run(t.Context(), f.req); err != nil {
		t.Fatal("running upgrade", err)
	}
	if code, _ := upgradeCode(t, secondErr); code != result.Conflict {
		t.Fatal("concurrent attempt", secondErr)
	}
	if _, err := os.Lstat(second); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the losing attempt left its upload", err)
	}
	assertPair(t, f, true)
}

// An upgrade never moves a host back to an older release: the refusal comes
// before the fence, so nothing changes and admission stays open.
func TestUpgradeRefusesAnOlderRelease(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	f.req.Source = "0.1.76+1111111111111111111111111111111111111111"
	_, err := f.engine.Run(t.Context(), f.req)
	if code, details := upgradeCode(t, err); code != result.UpgradeRefused || details == nil || details.Step != StepStage || details.Reason != ReasonDowngrade {
		t.Fatalf("downgrade: got %v (%+v)", err, details)
	}
	assertPair(t, f, false)
}

func TestCompareRelease(t *testing.T) {
	for _, tt := range []struct {
		a, b  string
		older bool
	}{
		{"0.1.76", "0.1.77", true},
		{"0.1.76-dev", "0.1.76", true},
		{"0.1.76-dev", "0.1.78", true},
		{"0.1.78-dev", "0.1.78", true},
		{"0.1.78", "0.1.76-dev", false},
		{"0.1.78", "0.1.78-dev", false},
		{"0.1.77", "0.1.77", false},
		{"0.2.0", "0.1.77", false},
		{"0.1.9", "0.1.10", true},
		{"1.0.0", "0.99.99", false},
		{"0.1.76", "dev", false},
		{"0.1.076", "0.1.77", false},
		{"0.1", "0.1.77", false},
		{"-1.0.0", "0.1.77", false},
	} {
		x, xOK := parseRelease(tt.a)
		y, yOK := parseRelease(tt.b)
		if (xOK && yOK && compareRelease(x, y) < 0) != tt.older {
			t.Fatal(tt.a, tt.b)
		}
	}
}

func TestUpgradeFromReleaseRefusals(t *testing.T) {
	cases := []struct {
		name      string
		installed string
		source    string
		reason    string
	}{
		{"failed pre-upgrade ping", brokenBinary, newSource, ReasonInstalledVersionUnknown},
		{"empty installed version", "brine test binary\nversion=\nversion-only\n", newSource, ReasonInstalledVersionUnknown},
		{"unparseable installed version", "brine test binary\nversion=dev\nversion-only\n", newSource, ReasonInstalledVersionUnknown},
		{"older staged release", "brine test binary\nversion=0.1.79\nversion-only\n", newSource, ReasonDowngrade},
		{"equal version with different source", "brine test binary\nsource=0.1.78+2222222222222222222222222222222222222222\n", newSource, ReasonSameVersionSourceMismatch},
		{"equal version with missing source", "brine test binary\nversion=0.1.78\nversion-only\n", newSource, ReasonSameVersionSourceMismatch},
		{"downgrade release to dev", "brine test binary\nversion=0.1.78\nversion-only\n", "0.1.78-dev+1111111111111111111111111111111111111111", ReasonDowngrade},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkFromReleaseRefusal(t, tc.installed, tc.source, tc.reason)
		})
	}
}

func checkFromReleaseRefusal(t *testing.T, installed, stagedSource, wantReason string) {
	t.Helper()
	staged := "brine test binary\nsource=" + stagedSource + "\n"
	f := setup(t, t.TempDir(), staged)
	if err := os.WriteFile(f.engine.Paths.Binary, []byte(installed), 0755); err != nil { // #nosec G306 -- Fake executable in this test's temp host.
		t.Fatal(err)
	}
	f.req.Source = stagedSource
	f.req.FromRelease = true
	_, err := f.engine.Run(t.Context(), f.req)
	code, details := upgradeCode(t, err)
	if code != result.UpgradeRefused || details == nil || details.Step != StepStage || details.Reason != wantReason {
		t.Fatalf("from-release refusal: got code=%q details=%+v (err=%v), want reason=%q", code, details, err, wantReason)
	}
	got, err := os.ReadFile(f.engine.Paths.Binary)
	if err != nil || string(got) != installed {
		t.Fatalf("refusal replaced the installed binary: %q (%v)", got, err)
	}
	if !f.host.admissionOpen(t) {
		t.Fatal("refusal left admission closed")
	}
}

func TestUpgradeFromReleaseAllowsDevPreReleaseForward(t *testing.T) {
	for _, installedVersion := range []string{"0.1.76-dev", "0.1.78-dev"} {
		t.Run(installedVersion, func(t *testing.T) {
			checkFromReleaseForward(t, installedVersion)
		})
	}
}

func checkFromReleaseForward(t *testing.T, installedVersion string) {
	t.Helper()
	f := setup(t, t.TempDir(), newBinary)
	installed := "brine test binary\nversion=" + installedVersion + "\nversion-only\n"
	if err := os.WriteFile(f.engine.Paths.Binary, []byte(installed), 0755); err != nil { // #nosec G306 -- Fake executable in this test's temp host.
		t.Fatal(err)
	}
	f.req.FromRelease = true
	outcome, err := f.engine.Run(t.Context(), f.req)
	if err != nil || !outcome.Changed || outcome.Source != newSource {
		t.Fatalf("forward upgrade from %s failed: %+v %v", installedVersion, outcome, err)
	}
	assertPair(t, f, true)
	again := reloadStaged(t, f, newBinary)
	again.req.FromRelease = true
	outcome, err = again.engine.Run(t.Context(), again.req)
	if err != nil || outcome.Changed {
		t.Fatalf("rerun of current release changed host: %+v %v", outcome, err)
	}
}

func TestUpgradeExplicitHostBinaryRepairsBrokenAndReplacesSameVersion(t *testing.T) {
	cases := []struct {
		name      string
		installed string
	}{
		{"broken binary", brokenBinary},
		{"equal version different source", "brine test binary\nsource=0.1.78+2222222222222222222222222222222222222222\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkExplicitHostBinaryUpgrade(t, tc.installed)
		})
	}
}

func checkExplicitHostBinaryUpgrade(t *testing.T, installed string) {
	t.Helper()
	f := setup(t, t.TempDir(), newBinary)
	if err := os.WriteFile(f.engine.Paths.Binary, []byte(installed), 0755); err != nil { // #nosec G306 -- Fake executable in this test's temp host.
		t.Fatal(err)
	}
	f.req.FromRelease = false
	outcome, err := f.engine.Run(t.Context(), f.req)
	if err != nil || !outcome.Changed || outcome.Source != newSource {
		t.Fatalf("explicit host-binary upgrade failed: %+v %v", outcome, err)
	}
	assertPair(t, f, true)
}

func TestUpgradeRefusesABinaryOutsideTheStageDirectory(t *testing.T) {
	f := setup(t, t.TempDir(), newBinary)
	f.req.Staged = f.engine.Paths.Binary
	_, err := f.engine.Run(t.Context(), f.req)
	if code, _ := upgradeCode(t, err); code != result.UpgradeRefused {
		t.Fatal("ran from outside the stage directory", err)
	}
	if _, err := os.Lstat(f.engine.Paths.Binary); err != nil {
		t.Fatal("refusal removed the installed binary", err)
	}
}

// A retry after a commit reopened admission finishes without restoring
// anything, so a write made after the reopen survives.
func TestUpgradeRetryAfterCommitKeepsLaterWrites(t *testing.T) {
	root := t.TempDir()
	setup(t, root, newBinary)
	killAt(t, root, "reopened")
	f := reload(t, root)
	sentinel := writeSentinel(t, f, "written-after-commit")
	if _, err := f.engine.Run(t.Context(), f.req); err != nil {
		t.Fatal("retry", err)
	}
	assertPair(t, f, true)
	assertSentinel(t, f, sentinel)
}

func writeSentinel(t *testing.T, f *fixture, key string) string {
	t.Helper()
	if !f.host.admissionOpen(t) {
		t.Fatal("admission closed before the sentinel write")
	}
	s, err := store.OpenReadWrite(t.Context(), f.engine.Paths.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	sentinel, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Reconcile}, "deploy", key)
	if err := errors.Join(err, s.Close()); err != nil {
		t.Fatal(err)
	}
	return sentinel.ID
}

func assertSentinel(t *testing.T, f *fixture, id string) {
	t.Helper()
	s, err := store.OpenReadOnly(t.Context(), f.engine.Paths.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.GetOperation(t.Context(), id); err != nil {
		t.Fatal("retry lost a write made after the reopen", err)
	}
}

func insertV38Operation(t *testing.T, stateDir, id, key string) {
	t.Helper()
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(stateDir, "control.db")}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO operations (id, requester, idempotency_key, state, created_at, updated_at, kind, app, secret_ref)
		 VALUES (?, 'deploy', ?, 'queued', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z', 'reconcile', '', '')`,
		id, key)
	if err != nil {
		t.Fatal(err)
	}
}

func writeV38Sentinel(t *testing.T, f *fixture, id, key string) string {
	t.Helper()
	if !f.host.admissionOpen(t) {
		t.Fatal("admission closed before the sentinel write")
	}
	insertV38Operation(t, f.engine.Paths.StateDir, id, key)
	return id
}

func assertV38Sentinel(t *testing.T, f *fixture, id string) {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(f.engine.Paths.StateDir, "control.db")}
	q := u.Query()
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(ON)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var got string
	if err := db.QueryRowContext(t.Context(), `SELECT id FROM operations WHERE id = ?`, id).Scan(&got); err != nil || got != id {
		t.Fatalf("retry lost a v38 write made after the reopen: got=%q err=%v", got, err)
	}
}
