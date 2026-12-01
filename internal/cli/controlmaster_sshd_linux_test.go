package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/ShaulLavo/brine/internal/apps"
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
	inner    dispatch.JobOperations
}

func (d droppingJobOps) Apply(ctx context.Context, planID, idempotencyKey string) (jobs.Accepted, error) {
	accepted, err := d.inner.Apply(ctx, planID, idempotencyKey)
	if err != nil {
		return accepted, err
	}
	if os.Remove(filepath.Join(d.stateDir, "drop-first-apply")) == nil {
		_ = syscall.Kill(os.Getppid(), syscall.SIGKILL)
		os.Exit(255)
	}
	return accepted, nil
}

func (d droppingJobOps) Operation(ctx context.Context, id string, cursor uint64) (jobs.Status, error) {
	return d.inner.Operation(ctx, id, cursor)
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

func runCLISSHDHelper(stateDir string) int {
	// #nosec G304 G703 -- Test helper state directory created by the test harness.
	if f, err := os.OpenFile(filepath.Join(stateDir, "subprocesses.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
		_, _ = f.WriteString("1\n")
		_ = f.Close()
	}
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
		PlanID string `json:"plan_id"`
		OpID   string `json:"op_id"`
	}
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return result.ExitCode(err)
	}

	jobSvc := jobs.Service{Store: st, Launcher: noopJobLauncher{}, Requester: "cli-sshd-fixture"}
	deps := Dependencies{
		Context:           ctx,
		Stdin:             os.Stdin,
		Stdout:            os.Stdout,
		Stderr:            os.Stderr,
		Version:           "cli-sshd-test",
		HostUID:           func() int { return 1234 },
		HostJobs:          droppingJobOps{stateDir: stateDir, inner: jobSvc},
		HostApps:          sshdFixtureApps{store: st, opID: meta.OpID, planID: meta.PlanID},
		HostLogs:          sshdFixtureLogs{},
		HostAuthorization: func(context.Context, dispatch.Class) error { return nil },
	}
	return result.ExitCode(Execute(deps, []string{"host", "serve"}))
}

type cliSSHDServer struct {
	dir        string
	stateDir   string
	configDir  string
	port       int
	hostKeyPub string
	clientKey  string
	sshWrapper string
	logPath    string
	planID     string
	seededOpID string
}

func startCLIRestrictedSSHD(t *testing.T) *cliSSHDServer {
	t.Helper()
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("ssh unavailable")
	}
	sshdBin, err := exec.LookPath("sshd")
	if err != nil {
		for _, candidate := range []string{"/usr/sbin/sshd", "/usr/bin/sshd"} {
			if _, statErr := os.Stat(candidate); statErr == nil {
				sshdBin = candidate
				err = nil
				break
			}
		}
	}
	if err != nil {
		t.Skip("sshd unavailable")
	}
	keygenBin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen unavailable")
	}
	u, err := user.Current()
	if err != nil || u.Username == "" {
		t.Skip("current user unavailable")
	}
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
	planID, opID := seedRealV38Store(t, stateDir)

	genKey := func(path string) string {
		// #nosec G204 -- Test invokes system ssh-keygen with typed arguments.
		out, genErr := exec.Command(keygenBin, "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput()
		if genErr != nil {
			t.Fatalf("ssh-keygen failed: %v %s", genErr, out)
		}
		// #nosec G304 -- Read freshly generated test public key inside temporary test directory.
		pub, readErr := os.ReadFile(path + ".pub")
		if readErr != nil {
			t.Fatal(readErr)
		}
		fields := strings.Fields(string(pub))
		return fields[0] + " " + fields[1]
	}
	hostKeyPath := filepath.Join(dir, "host_key")
	hostKeyPub := genKey(hostKeyPath)
	clientKeyPath := filepath.Join(dir, "client_key")
	clientKeyPub := genKey(clientKeyPath)

	forcedCmd := fmt.Sprintf("/usr/bin/env BRINE_CLI_SSHD_HELPER=1 BRINE_CLI_TEST_STATE=%s %s", stateDir, testBin)
	authPath := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authPath, []byte(fmt.Sprintf(`restrict,command="%s" %s`+"\n", forcedCmd, clientKeyPub)), 0600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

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
		"PerSourcePenalties no",
		"AllowUsers " + u.Username,
		"LogLevel VERBOSE",
		"Subsystem sftp /bin/false",
		"Match User " + u.Username,
		"  ForceCommand " + forcedCmd,
		"  AllowTcpForwarding no",
		"  AllowAgentForwarding no",
		"  X11Forwarding no",
		"  PermitTTY no",
		"  PermitTunnel no",
		"  GatewayPorts no",
	}
	cfgPath := filepath.Join(dir, "sshd_config")
	if err := os.WriteFile(cfgPath, []byte(strings.Join(cfgLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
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
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = cmd.Wait()
		_ = logFile.Close()
	})
	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		// #nosec G304 -- Read test sshd log inside temporary test directory.
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "Server listening on") {
			ready = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ready {
		// #nosec G304 -- Read test sshd log inside temporary test directory.
		raw, _ := os.ReadFile(logPath)
		t.Fatalf("sshd did not start:\n%s", raw)
	}

	sshCfg := filepath.Join(dir, "ssh_config")
	if err := os.WriteFile(sshCfg, []byte(fmt.Sprintf("Host brine-cli-fixture\n  HostName 127.0.0.1\n  Port %d\n  User %s\n", port, u.Username)), 0600); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(dir, "ssh-wrapper.sh")
	// #nosec G306 -- Private executable ssh test wrapper inside temporary test directory.
	if err := os.WriteFile(wrapper, []byte(fmt.Sprintf("#!/bin/sh\nexec %s -F %s \"$@\"\n", sshBin, sshCfg)), 0700); err != nil {
		t.Fatal(err)
	}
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
	return &cliSSHDServer{
		dir:        dir,
		stateDir:   stateDir,
		configDir:  configDir,
		port:       port,
		hostKeyPub: hostKeyPub,
		clientKey:  clientKeyPath,
		sshWrapper: wrapper,
		logPath:    logPath,
		planID:     planID,
		seededOpID: opID,
	}
}

func seedRealV38Store(t *testing.T, stateDir string) (string, string) {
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
	seededOp, _, err := st.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: planID}, "cli-sshd-fixture", strings.Repeat("1", 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []ops.State{ops.Preflight, ops.Succeeded} {
		if err := st.TransitionOperation(ctx, seededOp.ID, seededOp.State, next); err != nil {
			t.Fatal(err)
		}
		seededOp.State = next
	}
	metaRaw, err := json.Marshal(struct {
		PlanID string `json:"plan_id"`
		OpID   string `json:"op_id"`
	}{PlanID: planID, OpID: seededOp.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "fixture-meta.json"), metaRaw, 0600); err != nil {
		t.Fatal(err)
	}
	return planID, seededOp.ID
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
	subRaw, err := os.ReadFile(filepath.Join(s.stateDir, "subprocesses.log"))
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(subRaw)), "\n") {
			if line != "" {
				subprocesses++
			}
		}
	}
	return handshakes, channels, subprocesses
}

func TestRealSSHDMultiRPCCLIAndLostApplyResume(t *testing.T) {
	srv := startCLIRestrictedSSHD(t)
	sess := transport.NewSession(transport.SessionConfig{
		KnownHostsDir: filepath.Join(srv.configDir, "pins"),
		LookPath:      func(string) (string, error) { return srv.sshWrapper, nil },
	})
	defer func() { _ = sess.Close() }()

	runCLI := func(args ...string) (string, error) {
		var out, errout bytes.Buffer
		deps := Dependencies{
			Context:         context.Background(),
			Stdin:           strings.NewReader(""),
			Stdout:          &out,
			Stderr:          &errout,
			Version:         "cli-test",
			OperationClient: sess,
		}
		err := Execute(deps, args)
		return out.String(), err
	}

	// RPC 1: status
	out, err := runCLI("status", "--target", "fixture", "--config-dir", srv.configDir, "--json")
	if err != nil || !strings.Contains(out, `"hello"`) {
		t.Fatalf("status failed: err=%v out=%s", err, out)
	}
	// RPC 2: logs (shares the same session via LogsClient -> OperationClient fallback)
	out, err = runCLI("logs", "hello", "--target", "fixture", "--config-dir", srv.configDir, "--json")
	if err != nil || !strings.Contains(out, "ready-from-sshd hello") {
		t.Fatalf("logs failed: err=%v out=%s", err, out)
	}
	// RPC 3: apply with lost acknowledgement AFTER journaling in the real v38 store.
	if err := os.WriteFile(filepath.Join(srv.stateDir, "drop-first-apply"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	idemKey := strings.Repeat("2", 32)
	_, err = runCLI("apply", srv.planID, "--idempotency-key", idemKey, "--target", "fixture", "--config-dir", srv.configDir, "--json")
	if result.Classify(err).Code() != result.TransportFailure {
		t.Fatalf("expected TransportFailure on lost apply ack, got %v", err)
	}

	// Verify real v38 SQLite store recorded the apply once (no automatic retransmission).
	// RPC 4: explicit idempotent retry with same key recovers the original op on a fresh master.
	out, err = runCLI("apply", srv.planID, "--idempotency-key", idemKey, "--target", "fixture", "--config-dir", srv.configDir, "--json")
	if err != nil {
		t.Fatalf("idempotent apply resume failed: %v out=%s", err, out)
	}
	var env struct {
		OK   bool          `json:"ok"`
		Data jobs.Accepted `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK || env.Data.OperationID == "" {
		t.Fatalf("unexpected apply resume output: %s %v", out, err)
	}
	// RPC 5: poll operation status on the SAME recovered master.
	out, err = runCLI("status", "--operation", env.Data.OperationID, "--target", "fixture", "--config-dir", srv.configDir, "--json")
	if err != nil || !strings.Contains(out, env.Data.OperationID) {
		t.Fatalf("operation status failed: err=%v out=%s", err, out)
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("session Close failed: %v", err)
	}
	// Verify v38 store contains exactly the seeded op + 1 applied op (never duplicated).
	st, err := store.OpenReadOnly(context.Background(), srv.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	unfinished, err := st.ListUnfinished(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(unfinished) != 1 || unfinished[0].ID != env.Data.OperationID {
		t.Fatalf("expected 1 unfinished applied op %s, got %+v", env.Data.OperationID, unfinished)
	}

	handshakes, channels, subprocesses := srv.counts(t)
	if handshakes != 2 || channels != 5 || subprocesses != 5 {
		raw, _ := os.ReadFile(srv.logPath)
		t.Fatalf("counts: handshakes=%d channels=%d subprocesses=%d (want 2, 5, 5)\nsshd log:\n%s", handshakes, channels, subprocesses, raw)
	}
}

func TestRealSSHDMultiRPCTUISessionReuse(t *testing.T) {
	srv := startCLIRestrictedSSHD(t)
	sess := transport.NewSession(transport.SessionConfig{
		KnownHostsDir: filepath.Join(srv.configDir, "pins"),
		LookPath:      func(string) (string, error) { return srv.sshWrapper, nil },
	})
	defer func() { _ = sess.Close() }()

	master, slave := openTestPTY(t)
	out := collect(master)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var errout bytes.Buffer
	deps := Dependencies{
		Context:         ctx,
		Stdin:           slave,
		Stdout:          slave,
		Stderr:          &errout,
		Version:         "tui-sshd-test",
		OperationClient: sess,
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

	waitAfter := func(offset int, substr string) int {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			out.mu.Lock()
			s := out.buf.String()
			out.mu.Unlock()
			if offset <= len(s) {
				if idx := strings.Index(s[offset:], substr); idx >= 0 {
					return offset + idx + len(substr)
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		out.mu.Lock()
		rendered := out.buf.String()
		out.mu.Unlock()
		t.Fatalf("terminal never showed %q after offset %d; output=%q", substr, offset, rendered)
		return 0
	}

	// RPC 1: initial apps status read over ControlMaster.
	pos := waitAfter(0, "hello")
	// Open app details, then request logs (RPC 2).
	if _, err := master.WriteString("\r"); err != nil {
		t.Fatal(err)
	}
	pos = waitAfter(pos, "hello.example.com")
	if _, err := master.WriteString("l"); err != nil {
		t.Fatal(err)
	}
	pos = waitAfter(pos, "ready-from-sshd hello")
	// Return to app details and open operation observation (RPC 3: real v38 events).
	if _, err := master.WriteString("\x1b"); err != nil {
		t.Fatal(err)
	}
	pos = waitAfter(pos, "Last operation")
	if _, err := master.WriteString("t"); err != nil {
		t.Fatal(err)
	}
	_ = waitAfter(pos, "preflight")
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
	if err := sess.Close(); err != nil {
		t.Fatalf("session Close failed: %v", err)
	}

	handshakes, channels, subprocesses := srv.counts(t)
	if handshakes != 1 || channels < 3 || subprocesses < 3 || subprocesses > channels {
		raw, _ := os.ReadFile(srv.logPath)
		t.Fatalf("TUI counts: handshakes=%d channels=%d subprocesses=%d (want handshakes=1, channels>=3, 3<=subprocesses<=channels)\nsshd log:\n%s", handshakes, channels, subprocesses, raw)
	}
}
