package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/logs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
	"github.com/ShaulLavo/brine/internal/transport"
)

const cliSSHDFixtureRequester = "cli-sshd-fixture"

// sshdTestBuild stamps the fixture host and its clients with one source, so
// the connected commands' source check passes.
var sshdTestBuild = []debug.BuildSetting{{Key: "vcs.revision", Value: "5555555555555555555555555555555555555555"}}

func TestMain(m *testing.M) {
	if os.Getenv("BRINE_CLI_SSHD_HELPER") == "1" {
		os.Exit(runCLISSHDHelper(os.Getenv("BRINE_CLI_TEST_STATE")))
	}
	os.Exit(m.Run())
}

type noopJobLauncher struct{}

func (noopJobLauncher) Launch(_ context.Context, _ systemd.OperationID) error { return nil }

type droppingJobOps struct {
	stateDir string
	store    *store.Store
	inner    dispatch.JobOperations
}

func (d droppingJobOps) Apply(ctx context.Context, planID, idempotencyKey string) (jobs.Accepted, error) {
	accepted, err := d.inner.Apply(ctx, planID, idempotencyKey)
	if err != nil {
		return accepted, err
	}
	appendCountLine(filepath.Join(d.stateDir, "apply-attempts.log"))
	settleOperationSucceeded(ctx, d.store, accepted.OperationID)
	if os.Remove(filepath.Join(d.stateDir, "drop-first-apply")) == nil {
		_ = syscall.Kill(os.Getppid(), syscall.SIGKILL)
		os.Exit(255)
	}
	return accepted, nil
}

func settleOperationSucceeded(ctx context.Context, st *store.Store, opID string) {
	op, err := st.GetOperation(ctx, opID)
	if err != nil || op.State.IsTerminal() {
		return
	}
	for _, next := range []ops.State{ops.Preflight, ops.Succeeded} {
		if err := st.TransitionOperation(ctx, op.ID, op.State, next); err != nil {
			return
		}
		op.State = next
	}
}

func (d droppingJobOps) Operation(ctx context.Context, id string, cursor uint64) (jobs.Status, error) {
	return d.inner.Operation(ctx, id, cursor)
}

type sshdFixturePlanner struct {
	stateDir   string
	store      *store.Store
	planID     string
	reviewHash string
}

func (p sshdFixturePlanner) Plan(_ context.Context, _ spec.App) (dispatch.Planned, error) {
	kind := plan.Create
	if countLogLines(filepath.Join(p.stateDir, "apply-attempts.log")) > 0 {
		kind = plan.NoOp
	}
	return dispatch.Planned{
		PlanID:          p.planID,
		Kind:            kind,
		SchemaArtifacts: []data.SchemaArtifact{},
		Conflicts:       []plan.Diagnostic{},
	}, nil
}

func (p sshdFixturePlanner) DeploymentState(_ context.Context, _ spec.App) (dispatch.DeploymentState, error) {
	return dispatch.DeploymentState{
		ReviewHash: p.reviewHash,
		Databases:  []dispatch.DeploymentDatabase{},
	}, nil
}

func (p sshdFixturePlanner) DeploymentOperation(ctx context.Context, query dispatch.DeploymentOperationQuery) (dispatch.DeploymentOperation, error) {
	opID, err := p.store.FindDeploymentOperation(ctx, cliSSHDFixtureRequester, query.Kind, query.PlanID, query.Key)
	if err != nil {
		return dispatch.DeploymentOperation{}, err
	}
	return dispatch.DeploymentOperation{OperationID: opID}, nil
}

func (p sshdFixturePlanner) DeploymentCheckpoint(_ context.Context, _ spec.App, req dispatch.DeploymentCheckpointArgs) (dispatch.DeploymentCheckpoint, error) {
	kind := plan.Create
	if countLogLines(filepath.Join(p.stateDir, "apply-attempts.log")) > 0 {
		kind = plan.NoOp
	}
	return dispatch.DeploymentCheckpoint{
		PlanID:     req.PlanID,
		ReviewHash: p.reviewHash,
		Planned: &dispatch.Planned{
			PlanID:          req.PlanID,
			Kind:            kind,
			SchemaArtifacts: []data.SchemaArtifact{},
			Conflicts:       []plan.Diagnostic{},
		},
	}, nil
}

type sshdFixtureApps struct {
	store  *store.Store
	opID   string
	planID string
}

func (a sshdFixtureApps) Status(ctx context.Context, app string) (apps.Report, error) {
	op, err := a.store.GetOperation(ctx, a.opID)
	if err != nil {
		return apps.Report{}, err
	}
	entry := apps.Status{
		App: "hello",
		Current: &apps.Release{
			ID:          "rel-0001",
			PlanID:      a.planID,
			ImageDigest: "sha256:" + strings.Repeat("a", 64),
			Port:        20001,
			Domains:     []spec.Domain{"hello.example.com"},
		},
		LastOperation: &op,
		Health:        apps.Health{UnitActive: target.Known(true), Direct: "healthy"},
		Drift:         apps.Drift{State: "in_sync", Fields: []string{}},
	}
	if app != "" && app != "hello" {
		return apps.Report{}, result.New(result.AppNotFound, nil)
	}
	return apps.Report{Apps: []apps.Status{entry}}, nil
}

func (sshdFixtureApps) Rollback(_ context.Context, _, _ string) (apps.RollbackPlan, error) {
	return apps.RollbackPlan{}, result.New(result.DispatchOperationRefused, nil)
}

type sshdFixtureLogs struct{}

func (sshdFixtureLogs) Read(_ context.Context, req logs.Request) ([]logs.Line, error) {
	return []logs.Line{
		{Timestamp: "2026-12-01T00:00:00Z", Priority: 6, Message: "ready-from-sshd " + req.App},
	}, nil
}

func appendCountLine(path string) {
	// #nosec G304 G703 -- Test helper log path inside temporary test state directory.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	_, _ = f.WriteString("1\n")
	_ = f.Close()
}

func countLogLines(path string) int {
	// #nosec G304 G703 -- Test helper log path inside temporary test state directory.
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			count++
		}
	}
	return count
}

func runCLISSHDHelper(stateDir string) int {
	appendCountLine(filepath.Join(stateDir, "subprocesses.log"))
	ctx := context.Background()
	st, err := store.OpenReadWrite(ctx, stateDir)
	if err != nil {
		return result.ExitCode(err)
	}
	defer func() { _ = st.Close() }()

	// #nosec G304 G703 -- Test helper fixture metadata inside temporary test state directory.
	metaRaw, err := os.ReadFile(filepath.Join(stateDir, "fixture-meta.json"))
	if err != nil {
		return result.ExitCode(err)
	}
	var meta struct {
		PlanID     string `json:"plan_id"`
		OpID       string `json:"op_id"`
		ReviewHash string `json:"review_hash"`
	}
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return result.ExitCode(err)
	}

	jobSvc := jobs.Service{Store: st, Launcher: noopJobLauncher{}, Requester: cliSSHDFixtureRequester}
	planner := sshdFixturePlanner{
		stateDir:   stateDir,
		store:      st,
		planID:     meta.PlanID,
		reviewHash: meta.ReviewHash,
	}
	deps := Dependencies{
		Context:           ctx,
		Stdin:             os.Stdin,
		Stdout:            os.Stdout,
		Stderr:            os.Stderr,
		Version:           "cli-sshd-test",
		BuildSettings:     sshdTestBuild,
		HostUID:           func() int { return 1234 },
		HostPlanner:       planner,
		HostJobs:          droppingJobOps{stateDir: stateDir, store: st, inner: jobSvc},
		HostApps:          sshdFixtureApps{store: st, opID: meta.OpID, planID: meta.PlanID},
		HostLogs:          sshdFixtureLogs{},
		HostAuthorization: func(context.Context, dispatch.Class) error { return nil },
	}
	return result.ExitCode(Execute(deps, []string{"host", "serve"}))
}

type cliSSHDServer struct {
	dir           string
	stateDir      string
	configDir     string
	sockParent    string
	specPath      string
	port          int
	hostKeyPub    string
	clientKey     string
	sshWrapper    string
	sshLogPath    string
	logPath       string
	planID        string
	seededOpID    string
	applyAttempts string
}

func requireCLIOpenSSHOrFail(t *testing.T, msg string) {
	t.Helper()
	if os.Getenv("CI") == "true" || os.Getenv("BRINE_REQUIRE_SSHD") == "1" {
		t.Fatal(msg)
	}
	t.Skip(msg)
}

func cliSSHDSupportsOption(sshdBin, hostKeyPath, option string) bool {
	// #nosec G204 -- Test probes local sshd option support with typed arguments.
	cmd := exec.Command(sshdBin, "-T", "-f", os.DevNull, "-h", hostKeyPath, "-o", "UsePAM=no", "-o", "StrictModes=no", "-o", option)
	return cmd.Run() == nil
}

func findCLIOpenSSHBinaries(t *testing.T) (string, string, string, string) {
	t.Helper()
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		requireCLIOpenSSHOrFail(t, "ssh unavailable")
	}
	sshdBin, err := findSSHDBinary()
	if err != nil {
		requireCLIOpenSSHOrFail(t, "sshd unavailable")
	}
	keygenBin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		requireCLIOpenSSHOrFail(t, "ssh-keygen unavailable")
	}
	u, err := user.Current()
	if err != nil || u.Username == "" {
		requireCLIOpenSSHOrFail(t, "current user unavailable")
	}
	return sshBin, sshdBin, keygenBin, u.Username
}

func findSSHDBinary() (string, error) {
	if path, err := exec.LookPath("sshd"); err == nil {
		return path, nil
	}
	for _, candidate := range []string{"/usr/sbin/sshd", "/usr/bin/sshd"} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", os.ErrNotExist
}

func generateCLITestKey(t *testing.T, keygenBin, path string) string {
	t.Helper()
	// #nosec G204 -- Test invokes system ssh-keygen with typed arguments.
	out, err := exec.Command(keygenBin, "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh-keygen failed: %v %s", err, out)
	}
	// #nosec G304 -- Read freshly generated test public key inside temporary test directory.
	pub, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(pub))
	return fields[0] + " " + fields[1]
}

func startCLIRestrictedSSHD(t *testing.T) *cliSSHDServer {
	t.Helper()
	sshBin, sshdBin, keygenBin, username := findCLIOpenSSHBinaries(t)
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	dir, err := os.MkdirTemp("/tmp", "bcli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	stateDir := filepath.Join(dir, "state")
	if err := os.Mkdir(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	sockParent := filepath.Join(dir, "sm")
	if err := os.Mkdir(sockParent, 0700); err != nil {
		t.Fatal(err)
	}
	specPath, planID, opID := seedRealV38Store(t, dir, stateDir)

	hostKeyPath := filepath.Join(dir, "host_key")
	hostKeyPub := generateCLITestKey(t, keygenBin, hostKeyPath)
	clientKeyPath := filepath.Join(dir, "client_key")
	clientKeyPub := generateCLITestKey(t, keygenBin, clientKeyPath)

	forcedCmd := fmt.Sprintf("/usr/bin/env BRINE_CLI_SSHD_HELPER=1 BRINE_CLI_TEST_STATE=%s %s", stateDir, testBin)
	authPath := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authPath, []byte(fmt.Sprintf(`restrict,command="%s" %s`+"\n", forcedCmd, clientKeyPub)), 0600); err != nil {
		t.Fatal(err)
	}

	port := reserveCLILoopbackPort(t)
	cfgPath := writeCLISSHDConfig(t, dir, sshdBin, port, hostKeyPath, authPath, username, forcedCmd)
	logPath := startCLISSHDProcess(t, dir, sshdBin, cfgPath)

	sshCfg := filepath.Join(dir, "ssh_config")
	if err := os.WriteFile(sshCfg, []byte(fmt.Sprintf("Host brine-cli-fixture\n  HostName 127.0.0.1\n  Port %d\n  User %s\n", port, username)), 0600); err != nil {
		t.Fatal(err)
	}
	sshLogPath := filepath.Join(dir, "ssh-invocations.log")
	wrapper := filepath.Join(dir, "ssh-wrapper.sh")
	wrapperBody := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' \"$$\" \"$*\" >> %s\nexec %s -F %s \"$@\"\n", sshLogPath, sshBin, sshCfg)
	// #nosec G306 -- Private executable ssh test wrapper inside temporary test directory.
	if err := os.WriteFile(wrapper, []byte(wrapperBody), 0700); err != nil {
		t.Fatal(err)
	}
	configDir := writeCLITargetConfig(t, dir, clientKeyPath, hostKeyPub)
	return &cliSSHDServer{
		dir:           dir,
		stateDir:      stateDir,
		configDir:     configDir,
		sockParent:    sockParent,
		specPath:      specPath,
		port:          port,
		hostKeyPub:    hostKeyPub,
		clientKey:     clientKeyPath,
		sshWrapper:    wrapper,
		sshLogPath:    sshLogPath,
		logPath:       logPath,
		planID:        planID,
		seededOpID:    opID,
		applyAttempts: filepath.Join(stateDir, "apply-attempts.log"),
	}
}

func reserveCLILoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func writeCLISSHDConfig(t *testing.T, dir, sshdBin string, port int, hostKeyPath, authPath, username, forcedCmd string) string {
	t.Helper()
	cfgLines := []string{
		fmt.Sprintf("Port %d", port),
		"ListenAddress 127.0.0.1",
		"HostKey " + hostKeyPath,
		"PidFile " + filepath.Join(dir, "sshd.pid"),
		"AuthorizedKeysFile " + authPath,
		"PubkeyAuthentication yes",
		"PasswordAuthentication no",
		"KbdInteractiveAuthentication no",
		"UsePAM no",
		"StrictModes no",
		"AllowUsers " + username,
		"LogLevel VERBOSE",
		"Subsystem sftp /bin/false",
	}
	if cliSSHDSupportsOption(sshdBin, hostKeyPath, "PerSourcePenalties=no") {
		cfgLines = append(cfgLines, "PerSourcePenalties no")
	}
	cfgLines = append(cfgLines,
		"Match User "+username,
		"  ForceCommand "+forcedCmd,
		"  AllowTcpForwarding no",
		"  AllowAgentForwarding no",
		"  X11Forwarding no",
		"  PermitTTY no",
		"  PermitTunnel no",
		"  GatewayPorts no",
	)
	cfgPath := filepath.Join(dir, "sshd_config")
	if err := os.WriteFile(cfgPath, []byte(strings.Join(cfgLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func startCLISSHDProcess(t *testing.T, dir, sshdBin, cfgPath string) string {
	t.Helper()
	logPath := filepath.Join(dir, "sshd.log")
	// #nosec G304 -- Test log file inside temporary test directory.
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- Test starts local disposable sshd with typed arguments.
	cmd := exec.Command(sshdBin, "-D", "-e", "-f", cfgPath)
	cmd.Stderr = logFile
	cmd.Stdout = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start sshd: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
		_ = logFile.Close()
	})
	waitForCLISSHDReady(t, logPath, exited)
	return logPath
}

// cliSSHDStartCap bounds sshd startup far above any healthy start on a loaded
// host. It fails through t.Fatal, so cleanup still kills the sshd.
const cliSSHDStartCap = 2 * time.Minute

// waitForCLISSHDReady fails as soon as sshd exits, or at cliSSHDStartCap if
// sshd neither listens nor exits.
func waitForCLISSHDReady(t *testing.T, logPath string, exited <-chan struct{}) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	limit := time.NewTimer(cliSSHDStartCap)
	defer limit.Stop()
	for !strings.Contains(readCLISSHDLog(logPath), "Server listening on") {
		select {
		case <-exited:
			t.Fatalf("sshd exited before listening:\n%s", readCLISSHDLog(logPath))
		case <-limit.C:
			t.Fatalf("sshd did not listen within %v:\n%s", cliSSHDStartCap, readCLISSHDLog(logPath))
		case <-ticker.C:
		}
	}
}

func readCLISSHDLog(logPath string) string {
	// #nosec G304 -- Read test sshd log inside temporary test directory.
	raw, _ := os.ReadFile(logPath)
	return string(raw)
}

func writeCLITargetConfig(t *testing.T, dir, clientKeyPath, hostKeyPub string) string {
	t.Helper()
	configDir := filepath.Join(dir, "targets")
	if err := os.Mkdir(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	targetRaw, err := json.Marshal(transport.Target{
		Name:          "fixture",
		Destination:   "brine-cli-fixture",
		IdentityPath:  clientKeyPath,
		PinnedHostKey: hostKeyPub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "fixture.json"), targetRaw, 0600); err != nil {
		t.Fatal(err)
	}
	return configDir
}

func seedRealV38Store(t *testing.T, dir, stateDir string) (string, string, string) {
	t.Helper()
	ctx := context.Background()
	if err := store.Initialize(ctx, stateDir); err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenReadWrite(ctx, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	snap, err := target.Decode(deploymentEngineBytes(t, "../target/testdata/ready-arm64.json"))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Parse(bytes.ReplaceAll(deploymentEngineBytes(t, "../policy/testdata/operator.toml"), []byte("Registry.Example.com:5000"), []byte("ghcr.io")))
	if err != nil {
		t.Fatal(err)
	}
	rawSpec := bytes.ReplaceAll(deploymentEngineBytes(t, "../spec/testdata/valid-minimal.toml"), []byte("example/hello"), []byte("team/hello"))
	specPath := filepath.Join(dir, "brine.toml")
	if err := os.WriteFile(specPath, rawSpec, 0600); err != nil {
		t.Fatal(err)
	}
	appSpec, err := spec.Parse(rawSpec)
	if err != nil {
		t.Fatal(err)
	}
	desired, err := policy.Normalize(appSpec, pol)
	if err != nil {
		t.Fatal(err)
	}
	img := plan.Image{
		Digest:         "sha256:" + strings.Repeat("a", 64),
		Platform:       target.Platform{OS: "linux", Arch: "arm64"},
		ManifestDigest: target.Known("sha256:" + strings.Repeat("c", 64)),
	}
	built, err := plan.Build(plan.Input{
		Desired:  desired,
		Snapshot: snap,
		Image:    img,
		State:    plan.BrineState{Target: snap.Identity, Generation: 0, Releases: []plan.CurrentRelease{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	planID, err := st.SavePlan(ctx, built, desired)
	if err != nil {
		t.Fatal(err)
	}
	seededOp, _, err := st.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: planID}, cliSSHDFixtureRequester, strings.Repeat("1", 32))
	if err != nil {
		t.Fatal(err)
	}
	settleOperationSucceeded(ctx, st, seededOp.ID)

	metaRaw, err := json.Marshal(struct {
		PlanID     string `json:"plan_id"`
		OpID       string `json:"op_id"`
		ReviewHash string `json:"review_hash"`
	}{
		PlanID:     planID,
		OpID:       seededOp.ID,
		ReviewHash: "sha256:" + strings.Repeat("9", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "fixture-meta.json"), metaRaw, 0600); err != nil {
		t.Fatal(err)
	}
	return specPath, planID, seededOp.ID
}

func (s *cliSSHDServer) counts(t *testing.T) (handshakes, channels, subprocesses int) {
	t.Helper()
	raw, err := os.ReadFile(s.logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "Accepted publickey for ") {
			handshakes++
		}
		if strings.Contains(line, "Starting session: forced-command ") {
			channels++
		}
	}
	subprocesses = countLogLines(filepath.Join(s.stateDir, "subprocesses.log"))
	return handshakes, channels, subprocesses
}

type sshInvocation struct {
	pid  int
	argv string
}

func (s *cliSSHDServer) sshInvocations(t *testing.T) []sshInvocation {
	t.Helper()
	raw, err := os.ReadFile(s.sshLogPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []sshInvocation
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		pidText, argv, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		pid, convErr := strconv.Atoi(pidText)
		if convErr != nil {
			t.Fatalf("invalid pid in ssh invocation log %q: %v", line, convErr)
		}
		out = append(out, sshInvocation{pid: pid, argv: argv})
	}
	return out
}

func assertMastersAndSocketsGone(t *testing.T, srv *cliSSHDServer, invocations []sshInvocation) {
	t.Helper()
	masters := 0
	for _, inv := range invocations {
		if !strings.Contains(inv.argv, " -M ") && !strings.HasPrefix(inv.argv, "-N -M ") {
			continue
		}
		masters++
		if err := syscall.Kill(inv.pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("ControlMaster pid %d still alive after Execute returned: err=%v", inv.pid, err)
		}
	}
	if masters == 0 {
		t.Fatalf("expected at least one ControlMaster invocation, got %+v", invocations)
	}
	entries, err := os.ReadDir(srv.sockParent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("socket parent dir not empty after Execute returned: %v", entries)
	}
}

func TestRealSSHDDefaultSingleRPCStatelessAndMultiRPCDeploy(t *testing.T) {
	srv := startCLIRestrictedSSHD(t)
	t.Setenv("TMPDIR", srv.sockParent)

	runDefaultCLI := func(args ...string) (string, string, error) {
		var out, errout bytes.Buffer
		deps := Dependencies{
			Context:           context.Background(),
			Stdin:             strings.NewReader(""),
			Stdout:            &out,
			Stderr:            &errout,
			Version:           "cli-sshd-test",
			BuildSettings:     sshdTestBuild,
			TransportLookPath: func(string) (string, error) { return srv.sshWrapper, nil },
		}
		err := Execute(deps, args)
		return out.String(), errout.String(), err
	}

	// 1. Single-RPC command (`brine status`) uses stateless transport.Client with no ControlMaster,
	// after one stateless ping that checks the host runs the client's source.
	out, errout, err := runDefaultCLI("status", "--target", "fixture", "--config-dir", srv.configDir, "--json")
	if err != nil || !strings.Contains(out, `"hello"`) {
		t.Fatalf("status failed: err=%v out=%s stderr=%s", err, out, errout)
	}
	invs := srv.sshInvocations(t)
	if len(invs) != 2 {
		t.Fatalf("single-RPC status did not make one source check and one call: %+v", invs)
	}
	for _, inv := range invs {
		if !strings.Contains(inv.argv, "ControlMaster=no") || !strings.Contains(inv.argv, "ControlPath=none") || strings.Contains(inv.argv, " -M ") {
			t.Fatalf("single-RPC status did not use stateless ssh: %+v", invs)
		}
	}
	if entries, readErr := os.ReadDir(srv.sockParent); readErr != nil || len(entries) != 0 {
		t.Fatalf("single-RPC status created control socket dirs: entries=%v err=%v", entries, readErr)
	}
	h0, ch0, sub0 := srv.counts(t)
	if h0 != 2 || ch0 != 2 || sub0 != 2 {
		t.Fatalf("after single-RPC status: handshakes=%d channels=%d subprocesses=%d (want 2, 2, 2)", h0, ch0, sub0)
	}

	// 2. ONE real multi-RPC `brine deploy` invocation through default Execute.
	// It runs deploy_state -> plan -> deploy_state -> deploy_checkpoint -> apply -> operation
	// over ONE ControlMaster handshake, and tears down master + socket dir on return.
	beforeInvs := len(invs)
	out, errout, err = runDefaultCLI("deploy", srv.specPath, "--target", "fixture", "--config-dir", srv.configDir, "--yes", "--json")
	if err != nil || !strings.Contains(out, `"ok":true`) {
		t.Fatalf("default multi-RPC deploy failed: err=%v out=%s stderr=%s", err, out, errout)
	}
	deployInvs := srv.sshInvocations(t)[beforeInvs:]
	assertMastersAndSocketsGone(t, srv, deployInvs)

	h1, ch1, sub1 := srv.counts(t)
	if h1-h0 != 1 || ch1-ch0 < 6 || sub1-sub0 != ch1-ch0 {
		raw, _ := os.ReadFile(srv.logPath)
		t.Fatalf("multi-RPC deploy counts delta: handshakes=%d channels=%d subprocesses=%d (want 1, >=6, equal)\nsshd log:\n%s",
			h1-h0, ch1-ch0, sub1-sub0, raw)
	}
	if got := countLogLines(srv.applyAttempts); got != 1 {
		t.Fatalf("apply attempts = %d, want 1", got)
	}
}

func TestRealSSHDDefaultDeployLostApplyAckRecovery(t *testing.T) {
	srv := startCLIRestrictedSSHD(t)
	t.Setenv("TMPDIR", srv.sockParent)

	runDefaultCLI := func(args ...string) (string, string, error) {
		var out, errout bytes.Buffer
		deps := Dependencies{
			Context:           context.Background(),
			Stdin:             strings.NewReader(""),
			Stdout:            &out,
			Stderr:            &errout,
			Version:           "cli-sshd-test",
			BuildSettings:     sshdTestBuild,
			TransportLookPath: func(string) (string, error) { return srv.sshWrapper, nil },
		}
		err := Execute(deps, args)
		return out.String(), errout.String(), err
	}

	// Arm lost apply acknowledgement AFTER durable v38 SQLite journal write.
	if err := os.WriteFile(filepath.Join(srv.stateDir, "drop-first-apply"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := runDefaultCLI("deploy", srv.specPath, "--target", "fixture", "--config-dir", srv.configDir, "--yes", "--json")
	if result.Classify(err).Code() != result.TransportFailure {
		t.Fatalf("expected TransportFailure on lost apply ack, got %v", err)
	}
	firstInvs := srv.sshInvocations(t)
	assertMastersAndSocketsGone(t, srv, firstInvs)

	// Host must have recorded EXACTLY 1 apply attempt (zero automatic retransmission).
	if got := countLogLines(srv.applyAttempts); got != 1 {
		t.Fatalf("apply attempts after lost ack = %d, want 1", got)
	}
	h1, ch1, sub1 := srv.counts(t)
	if h1 != 1 || ch1 < 5 || sub1 != ch1 {
		raw, _ := os.ReadFile(srv.logPath)
		t.Fatalf("lost-ack deploy counts: handshakes=%d channels=%d subprocesses=%d (want 1, >=5, equal)\nsshd log:\n%s", h1, ch1, sub1, raw)
	}

	// Explicit journal recovery: re-run the same `brine deploy` through default Execute.
	// It recovers the durably journaled operation via deploy_operation without re-submitting apply.
	beforeRecovery := len(firstInvs)
	out, errout, err := runDefaultCLI("deploy", srv.specPath, "--target", "fixture", "--config-dir", srv.configDir, "--yes", "--json")
	if err != nil || !strings.Contains(out, `"ok":true`) {
		t.Fatalf("deploy journal recovery failed: err=%v out=%s stderr=%s", err, out, errout)
	}
	recoveryInvs := srv.sshInvocations(t)[beforeRecovery:]
	assertMastersAndSocketsGone(t, srv, recoveryInvs)

	if got := countLogLines(srv.applyAttempts); got != 1 {
		t.Fatalf("apply attempts after recovery = %d, want 1 (no re-apply)", got)
	}
	h2, ch2, sub2 := srv.counts(t)
	if h2-h1 != 1 || ch2-ch1 < 5 || sub2-sub1 != ch2-ch1 {
		raw, _ := os.ReadFile(srv.logPath)
		t.Fatalf("recovery deploy counts delta: handshakes=%d channels=%d subprocesses=%d (want 1, >=5, equal)\nsshd log:\n%s",
			h2-h1, ch2-ch1, sub2-sub1, raw)
	}
}

func waitTerminalAfter(t *testing.T, out *lockedBuffer, offset int, substr string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pos, ok := findAfter(out, offset, substr); ok {
			return pos
		}
		time.Sleep(15 * time.Millisecond)
	}
	out.mu.Lock()
	rendered := out.buf.String()
	out.mu.Unlock()
	t.Fatalf("terminal never showed %q after offset %d; output=%q", substr, offset, rendered)
	return 0
}

func findAfter(out *lockedBuffer, offset int, substr string) (int, bool) {
	out.mu.Lock()
	s := out.buf.String()
	out.mu.Unlock()
	if offset > len(s) {
		return 0, false
	}
	idx := strings.Index(s[offset:], substr)
	if idx < 0 {
		return 0, false
	}
	return offset + idx + len(substr), true
}

func TestRealSSHDMultiRPCTUISessionReuse(t *testing.T) {
	srv := startCLIRestrictedSSHD(t)
	t.Setenv("TMPDIR", srv.sockParent)

	master, slave := openTestPTY(t)
	out := collect(t, master)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var errout bytes.Buffer
	deps := Dependencies{
		Context:           ctx,
		Stdin:             slave,
		Stdout:            slave,
		Stderr:            &errout,
		Version:           "cli-sshd-test",
		BuildSettings:     sshdTestBuild,
		TransportLookPath: func(string) (string, error) { return srv.sshWrapper, nil },
		RunTUI: func(runCtx context.Context, model tea.Model, stdin io.Reader, stdout io.Writer) (tea.Model, error) {
			return RunTUI(runCtx, model, stdin, stdout)
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- Execute(deps, []string{"tui", "--target", "fixture", "--config-dir", srv.configDir})
	}()
	exited := false
	t.Cleanup(func() {
		cancel()
		if !exited {
			<-done
		}
	})

	// RPC 1: initial apps status read over default ControlMaster session.
	pos := waitTerminalAfter(t, out, 0, "hello")
	// Open app details, then request logs (RPC 2).
	if _, err := master.WriteString("\r"); err != nil {
		t.Fatal(err)
	}
	pos = waitTerminalAfter(t, out, pos, "hello.example.com")
	if _, err := master.WriteString("l"); err != nil {
		t.Fatal(err)
	}
	pos = waitTerminalAfter(t, out, pos, "ready-from-sshd hello")
	// Return to app details and open operation observation (RPC 3: real v38 events).
	if _, err := master.WriteString("\x1b"); err != nil {
		t.Fatal(err)
	}
	pos = waitTerminalAfter(t, out, pos, "Last operation")
	if _, err := master.WriteString("t"); err != nil {
		t.Fatal(err)
	}
	_ = waitTerminalAfter(t, out, pos, "preflight")
	// Quit TUI cleanly.
	if _, err := master.WriteString("\x03"); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		exited = true
		if err != nil {
			t.Fatalf("TUI exited with error: %v stderr=%q", err, errout.String())
		}
	case <-time.After(15 * time.Second):
		cancel()
		out.mu.Lock()
		rendered := out.buf.String()
		out.mu.Unlock()
		t.Fatalf("TUI did not exit in time; output=%q", rendered)
	}

	// Default TUI composition must have torn down its ControlMaster and socket dir before Execute returned.
	assertMastersAndSocketsGone(t, srv, srv.sshInvocations(t))

	handshakes, channels, subprocesses := srv.counts(t)
	if handshakes != 1 || channels < 3 || subprocesses < 3 || subprocesses > channels {
		raw, _ := os.ReadFile(srv.logPath)
		t.Fatalf("TUI counts: handshakes=%d channels=%d subprocesses=%d (want handshakes=1, channels>=3, 3<=subprocesses<=channels)\nsshd log:\n%s", handshakes, channels, subprocesses, raw)
	}
}
