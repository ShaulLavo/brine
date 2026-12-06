//go:build unix

package transport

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
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
)

func TestMain(m *testing.M) {
	if os.Getenv("BRINE_TRANSPORT_SSHD_HELPER") == "1" {
		os.Exit(runTransportSSHDHelper(os.Getenv("BRINE_TEST_STATE")))
	}
	os.Exit(m.Run())
}

type helperJournal struct {
	ApplyAttempts int                     `json:"apply_attempts"`
	ByKey         map[string]helperRecord `json:"by_key"`
	ByID          map[string]helperRecord `json:"by_id"`
}

type helperRecord struct {
	OperationID string `json:"operation_id"`
	PlanID      string `json:"plan_id"`
	Key         string `json:"key"`
}

type helperJobService struct {
	stateDir string
}

func (s helperJobService) readJournal() (helperJournal, error) {
	j := helperJournal{
		ByKey: make(map[string]helperRecord),
		ByID:  make(map[string]helperRecord),
	}
	raw, err := os.ReadFile(filepath.Join(s.stateDir, "journal.json"))
	if errors.Is(err, os.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		return j, err
	}
	if j.ByKey == nil {
		j.ByKey = make(map[string]helperRecord)
	}
	if j.ByID == nil {
		j.ByID = make(map[string]helperRecord)
	}
	return j, nil
}

func (s helperJobService) writeJournal(j helperJournal) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.stateDir, fmt.Sprintf("journal.%d.tmp", os.Getpid()))
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.stateDir, "journal.json"))
}

func (s helperJobService) Apply(_ context.Context, planID, idempotencyKey string) (jobs.Accepted, error) {
	j, err := s.readJournal()
	if err != nil {
		return jobs.Accepted{}, result.New(result.InternalError, err)
	}
	j.ApplyAttempts++
	rec, exists := j.ByKey[idempotencyKey]
	if exists {
		if rec.PlanID != planID {
			return jobs.Accepted{}, result.New(result.Conflict, nil)
		}
		if err := s.writeJournal(j); err != nil {
			return jobs.Accepted{}, result.New(result.InternalError, err)
		}
		return jobs.Accepted{OperationID: rec.OperationID, Status: "accepted"}, nil
	}
	opID := fmt.Sprintf("%032x", len(j.ByID)+1)
	rec = helperRecord{OperationID: opID, PlanID: planID, Key: idempotencyKey}
	j.ByKey[idempotencyKey] = rec
	j.ByID[opID] = rec
	if err := s.writeJournal(j); err != nil {
		return jobs.Accepted{}, result.New(result.InternalError, err)
	}
	// If instructed, simulate a lost acknowledgement AFTER durably journaling apply.
	dropPath := filepath.Join(s.stateDir, "drop-first-apply")
	if os.Remove(dropPath) == nil {
		_ = syscall.Kill(os.Getppid(), syscall.SIGKILL)
		os.Exit(255)
	}
	return jobs.Accepted{OperationID: opID, Status: "accepted"}, nil
}

func (s helperJobService) Resolve(_ context.Context, _, _ string) (jobs.Accepted, error) {
	return jobs.Accepted{}, result.New(result.DispatchOperationRefused, nil)
}

func (s helperJobService) Operation(_ context.Context, id string, cursor uint64) (jobs.Status, error) {
	j, err := s.readJournal()
	if err != nil {
		return jobs.Status{}, result.New(result.InternalError, err)
	}
	rec, ok := j.ByID[id]
	if !ok {
		return jobs.Status{}, result.New(result.InvalidUsage, nil)
	}
	return jobs.Status{
		Operation: ops.Operation{
			ID:     rec.OperationID,
			Kind:   ops.Deploy,
			PlanID: rec.PlanID,
			State:  ops.Succeeded,
		},
		Events:     []ops.Event{},
		NextCursor: cursor,
	}, nil
}

func (s helperJobService) Plan(_ context.Context, _ spec.App) (dispatch.Planned, error) {
	return dispatch.Planned{}, result.New(result.DispatchOperationRefused, nil)
}

func (s helperJobService) DeploymentOperation(_ context.Context, query dispatch.DeploymentOperationQuery) (dispatch.DeploymentOperation, error) {
	j, err := s.readJournal()
	if err != nil {
		return dispatch.DeploymentOperation{}, result.New(result.InternalError, err)
	}
	rec, ok := j.ByKey[query.Key]
	if !ok || rec.PlanID != query.PlanID {
		return dispatch.DeploymentOperation{}, nil
	}
	return dispatch.DeploymentOperation{OperationID: rec.OperationID}, nil
}

func runTransportSSHDHelper(stateDir string) int {
	// Record every host subprocess invocation independently of sshd logs.
	// #nosec G304 G703 -- Test helper state directory created by the test harness.
	if f, err := os.OpenFile(filepath.Join(stateDir, "subprocesses.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
		_, _ = f.WriteString("1\n")
		_ = f.Close()
	}
	// Optional oversize response test mode.
	// #nosec G703 -- Test helper state directory created by the test harness.
	if os.Remove(filepath.Join(stateDir, "oversize-response")) == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(os.Stdin, dispatch.RequestLimit+1))
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("a"), dispatch.ResponseLimit+4096))
		return 0
	}
	svc := helperJobService{stateDir: stateDir}
	server := dispatch.NewServer("sshd-test", nil).WithJobs(
		svc,
		func(context.Context, dispatch.Class) error { return nil },
	)
	server.Planner = svc
	env, err := server.Handle(context.Background(), os.Stdin)
	_ = json.NewEncoder(os.Stdout).Encode(env)
	return result.ExitCode(err)
}

type disposableSSHD struct {
	dir        string
	stateDir   string
	port       int
	hostKeyPub string
	logPath    string
	cmd        *exec.Cmd
	logFile    *os.File
	username   string
}

func requireOpenSSHOrFail(t *testing.T, msg string) {
	t.Helper()
	if os.Getenv("CI") == "true" || os.Getenv("BRINE_REQUIRE_SSHD") == "1" {
		t.Fatal(msg)
	}
	t.Skip(msg)
}

func sshdSupportsOption(sshdBin, hostKeyPath, option string) bool {
	// #nosec G204 -- Test probes local sshd option support with typed arguments.
	cmd := exec.Command(sshdBin, "-T", "-f", os.DevNull, "-h", hostKeyPath, "-o", "UsePAM=no", "-o", "StrictModes=no", "-o", option)
	return cmd.Run() == nil
}

func requireOpenSSHBinaries(t *testing.T) (string, string, string, string) {
	t.Helper()
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		requireOpenSSHOrFail(t, "ssh unavailable")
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
		requireOpenSSHOrFail(t, "sshd unavailable")
	}
	keygenBin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		requireOpenSSHOrFail(t, "ssh-keygen unavailable")
	}
	u, err := user.Current()
	if err != nil || u.Username == "" {
		requireOpenSSHOrFail(t, "current user unavailable")
	}
	return sshBin, sshdBin, keygenBin, u.Username
}

func generateED25519Key(t *testing.T, keygenBin, path string) string {
	t.Helper()
	// #nosec G204 -- Test invokes system ssh-keygen with typed arguments.
	out, err := exec.Command(keygenBin, "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh-keygen failed: %v %s", err, out)
	}
	// #nosec G304 -- Read freshly generated test public key inside temporary test directory.
	pubRaw, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(pubRaw))
	if len(fields) < 2 {
		t.Fatalf("unexpected public key: %q", pubRaw)
	}
	return fields[0] + " " + fields[1]
}

func reserveFreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func startDisposableSSHD(t *testing.T, restricted bool, authorizedPubKeys []string) *disposableSSHD {
	t.Helper()
	_, sshdBin, keygenBin, username := requireOpenSSHBinaries(t)
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := shortTestDir(t)
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	hostKeyPath := filepath.Join(dir, "host_key")
	hostKeyPub := generateED25519Key(t, keygenBin, hostKeyPath)

	forcedCmd := fmt.Sprintf("/usr/bin/env BRINE_TRANSPORT_SSHD_HELPER=1 BRINE_TEST_STATE=%s %s", stateDir, testBin)
	var authLines []string
	for _, pub := range authorizedPubKeys {
		if restricted {
			authLines = append(authLines, fmt.Sprintf(`restrict,command="%s" %s`, forcedCmd, pub))
		} else {
			authLines = append(authLines, pub)
		}
	}
	authPath := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authPath, []byte(strings.Join(authLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	port := reserveFreeLoopbackPort(t)
	configLines := []string{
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
	if sshdSupportsOption(sshdBin, hostKeyPath, "PerSourcePenalties=no") {
		configLines = append(configLines, "PerSourcePenalties no")
	}
	if restricted {
		configLines = append(configLines,
			"Match User "+username,
			"  ForceCommand "+forcedCmd,
			"  AllowTcpForwarding no",
			"  AllowAgentForwarding no",
			"  X11Forwarding no",
			"  PermitTTY no",
			"  PermitTunnel no",
			"  GatewayPorts no",
		)
	} else {
		configLines = append(configLines, "AllowTcpForwarding yes")
	}
	cfgPath := filepath.Join(dir, "sshd_config")
	if err := os.WriteFile(cfgPath, []byte(strings.Join(configLines, "\n")+"\n"), 0600); err != nil {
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
	srv := &disposableSSHD{
		dir:        dir,
		stateDir:   stateDir,
		port:       port,
		hostKeyPub: hostKeyPub,
		logPath:    logPath,
		cmd:        cmd,
		logFile:    logFile,
		username:   username,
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
	// Wait for sshd to log "Server listening on" without creating a preauth TCP
	// probe. An sshd that exits first fails now; one that neither listens nor
	// exits fails at fixtureCap through t.Fatal, so cleanup still kills it.
	waitSSHDListening(t, logPath, exited)
	return srv
}

func waitSSHDListening(t *testing.T, logPath string, exited <-chan struct{}) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	limit := time.NewTimer(fixtureCap)
	defer limit.Stop()
	for !sshdListening(logPath) {
		select {
		case <-exited:
			t.Fatalf("sshd exited before listening:\n%s", readSSHDLog(logPath))
		case <-limit.C:
			t.Fatalf("sshd did not listen within %v:\n%s", fixtureCap, readSSHDLog(logPath))
		case <-ticker.C:
		}
	}
}

func sshdListening(logPath string) bool {
	return strings.Contains(readSSHDLog(logPath), "Server listening on")
}

func readSSHDLog(logPath string) string {
	// #nosec G304 -- Read test sshd log inside temporary test directory.
	raw, _ := os.ReadFile(logPath)
	return string(raw)
}

func (s *disposableSSHD) counts(t *testing.T) (handshakes, channels, subprocesses int) {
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

func writeSSHWrapper(t *testing.T, dir, sshBin, sshConfigPath string) string {
	t.Helper()
	wrapper := filepath.Join(dir, "ssh-wrapper.sh")
	body := fmt.Sprintf("#!/bin/sh\nexec %s -F %s \"$@\"\n", sshBin, sshConfigPath)
	// #nosec G306 -- Private executable ssh test wrapper inside temporary test directory.
	if err := os.WriteFile(wrapper, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

func TestRealSSHDControlMasterReuseAndCounts(t *testing.T) {
	sshBin, _, keygenBin, username := requireOpenSSHBinaries(t)
	keyDir := shortTestDir(t)
	clientKey := filepath.Join(keyDir, "deploy_key")
	clientPub := generateED25519Key(t, keygenBin, clientKey)

	srv := startDisposableSSHD(t, true, []string{clientPub})

	// Host alias with hostile ControlMaster/ControlPath/ControlPersist and
	// ForkAfterAuthentication settings to prove command-line overrides win
	// while HostName/Port/User are preserved and the master stays foregrounded.
	sshCfg := filepath.Join(keyDir, "ssh_config")
	cfgBody := fmt.Sprintf(`Host brine-fixture
  HostName 127.0.0.1
  Port %d
  User %s
  ControlMaster auto
  ControlPath /tmp/hostile-ignored-%%C
  ControlPersist 10m
  ForkAfterAuthentication yes
`, srv.port, username)
	if err := os.WriteFile(sshCfg, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	wrapper := writeSSHWrapper(t, keyDir, sshBin, sshCfg)

	sess := NewSession(SessionConfig{
		KnownHostsDir: filepath.Join(keyDir, "pins"),
		LookPath:      func(string) (string, error) { return wrapper, nil },
	})
	t.Cleanup(func() { _ = sess.Close() })
	target := Target{
		Name:          "fixture",
		Destination:   "brine-fixture",
		IdentityPath:  clientKey,
		PinnedHostKey: srv.hostKeyPub,
	}

	for i := range 5 {
		req := dispatch.Request{
			SchemaVersion: 1,
			Op:            "ping",
			RequestID:     fmt.Sprintf("req-%d", i),
			Args:          json.RawMessage(`{}`),
		}
		env, err := sess.Call(context.Background(), target, req)
		if err != nil || !env.OK {
			t.Fatalf("call %d failed: %+v %v", i, env, err)
		}
	}

	entry, err := sess.entryFor(target)
	if err != nil {
		t.Fatal(err)
	}
	entry.mu.Lock()
	master := entry.master
	entry.mu.Unlock()
	if master == nil || master.exited() {
		t.Fatal("expected foregrounded live master despite ForkAfterAuthentication yes")
	}

	sockDir := sess.currentSocketDir()
	if sockDir == "" {
		t.Fatal("expected private socket directory")
	}
	if err := validatePrivateDir(sockDir); err != nil {
		t.Fatalf("socket dir failed ownership/mode check: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !master.exited() {
		t.Fatal("master process was not reaped by Close")
	}
	if _, err := os.Stat(sockDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private socket directory not removed on Close: %v", err)
	}

	// Verify mux-only channel arguments refuse direct TCP fallback when the
	// control socket is absent (zero extra handshakes on sshd).
	known := filepath.Join(keyDir, "pins", "fixture.known_hosts")
	missingSock := filepath.Join(keyDir, "missing.sock")
	// #nosec G204 -- Test executes ssh test wrapper with typed channel arguments.
	muxOnlyCmd := exec.Command(wrapper, channelSSHArgs(known, missingSock, target, serveCommand, true)...)
	muxOnlyCmd.Stdin = strings.NewReader("{}\n")
	if runErr := muxOnlyCmd.Run(); !isTransportExit(runErr) {
		t.Fatalf("expected exit 255 transport failure when mux socket is absent, got %v", runErr)
	}

	handshakes, channels, subprocesses := srv.counts(t)
	if handshakes != 1 || channels != 5 || subprocesses != 5 {
		raw, _ := os.ReadFile(srv.logPath)
		t.Fatalf("counts: handshakes=%d channels=%d subprocesses=%d (want 1, 5, 5)\nsshd log:\n%s", handshakes, channels, subprocesses, raw)
	}
}

func TestRealSSHDProxyJumpReuse(t *testing.T) {
	sshBin, _, keygenBin, username := requireOpenSSHBinaries(t)
	keyDir := shortTestDir(t)
	jumpKey := filepath.Join(keyDir, "jump_key")
	jumpPub := generateED25519Key(t, keygenBin, jumpKey)
	targetKey := filepath.Join(keyDir, "target_key")
	targetPub := generateED25519Key(t, keygenBin, targetKey)

	jumpSrv := startDisposableSSHD(t, false, []string{jumpPub})
	targetSrv := startDisposableSSHD(t, true, []string{targetPub})

	jumpKnown := filepath.Join(keyDir, "jump_known_hosts")
	jumpPinLine := fmt.Sprintf("[127.0.0.1]:%d %s\n", jumpSrv.port, jumpSrv.hostKeyPub)
	if err := os.WriteFile(jumpKnown, []byte(jumpPinLine), 0600); err != nil {
		t.Fatal(err)
	}
	sshCfg := filepath.Join(keyDir, "ssh_config")
	cfgBody := fmt.Sprintf(`Host brine-jump
  HostName 127.0.0.1
  Port %d
  User %s
  IdentityFile %s
  UserKnownHostsFile %s
  GlobalKnownHostsFile none
  StrictHostKeyChecking yes
  IdentitiesOnly yes
  BatchMode yes
  HostKeyAlgorithms ssh-ed25519
  ControlMaster no
  ControlPath none

Host brine-via-jump
  HostName 127.0.0.1
  Port %d
  User %s
  ProxyJump brine-jump
`, jumpSrv.port, username, jumpKey, jumpKnown, targetSrv.port, username)
	if err := os.WriteFile(sshCfg, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	wrapper := writeSSHWrapper(t, keyDir, sshBin, sshCfg)

	sess := NewSession(SessionConfig{
		KnownHostsDir: filepath.Join(keyDir, "pins"),
		LookPath:      func(string) (string, error) { return wrapper, nil },
	})
	defer func() { _ = sess.Close() }()

	target := Target{
		Name:          "via-jump",
		Destination:   "brine-via-jump",
		IdentityPath:  targetKey,
		PinnedHostKey: targetSrv.hostKeyPub,
	}
	for i := range 3 {
		req := dispatch.Request{
			SchemaVersion: 1,
			Op:            "ping",
			RequestID:     fmt.Sprintf("jump-%d", i),
			Args:          json.RawMessage(`{}`),
		}
		if _, err := sess.Call(context.Background(), target, req); err != nil {
			t.Fatalf("ProxyJump call %d failed: %v", i, err)
		}
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	jumpHandshakes, _, _ := jumpSrv.counts(t)
	targetHandshakes, targetChannels, targetSubprocesses := targetSrv.counts(t)
	if jumpHandshakes != 1 || targetHandshakes != 1 || targetChannels != 3 || targetSubprocesses != 3 {
		t.Fatalf("ProxyJump counts: jumpHandshakes=%d targetHandshakes=%d channels=%d subprocesses=%d (want 1, 1, 3, 3)",
			jumpHandshakes, targetHandshakes, targetChannels, targetSubprocesses)
	}
}

func TestRealSSHDTargetIsolationByKeyAndPin(t *testing.T) {
	sshBin, _, keygenBin, username := requireOpenSSHBinaries(t)
	keyDir := shortTestDir(t)
	keyA := filepath.Join(keyDir, "key_a")
	pubA := generateED25519Key(t, keygenBin, keyA)
	keyB := filepath.Join(keyDir, "key_b")
	pubB := generateED25519Key(t, keygenBin, keyB)

	srv1 := startDisposableSSHD(t, true, []string{pubA, pubB})
	srv2 := startDisposableSSHD(t, true, []string{pubA})

	sshCfg := filepath.Join(keyDir, "ssh_config")
	cfgBody := fmt.Sprintf(`Host alias-one
  HostName 127.0.0.1
  Port %d
  User %s

Host alias-two
  HostName 127.0.0.1
  Port %d
  User %s
`, srv1.port, username, srv2.port, username)
	if err := os.WriteFile(sshCfg, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	wrapper := writeSSHWrapper(t, keyDir, sshBin, sshCfg)

	sess := NewSession(SessionConfig{
		KnownHostsDir: filepath.Join(keyDir, "pins"),
		LookPath:      func(string) (string, error) { return wrapper, nil },
	})
	defer func() { _ = sess.Close() }()

	ping := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "iso", Args: json.RawMessage(`{}`)}

	tA := Target{Name: "t-a", Destination: "alias-one", IdentityPath: keyA, PinnedHostKey: srv1.hostKeyPub}
	tB := Target{Name: "t-b", Destination: "alias-one", IdentityPath: keyB, PinnedHostKey: srv1.hostKeyPub}
	tA2 := Target{Name: "t-a2", Destination: "alias-one", IdentityPath: keyA, PinnedHostKey: srv1.hostKeyPub}
	tWrongPin := Target{Name: "t-wrong", Destination: "alias-one", IdentityPath: keyA, PinnedHostKey: srv2.hostKeyPub}
	tC := Target{Name: "t-c", Destination: "alias-two", IdentityPath: keyA, PinnedHostKey: srv2.hostKeyPub}

	if _, err := sess.Call(context.Background(), tA, ping); err != nil {
		t.Fatalf("tA call 1 failed: %v", err)
	}
	if _, err := sess.Call(context.Background(), tA2, ping); err != nil {
		t.Fatalf("tA2 (same triple) failed: %v", err)
	}
	if _, err := sess.Call(context.Background(), tB, ping); err != nil {
		t.Fatalf("tB (different identity) failed: %v", err)
	}
	if _, err := sess.Call(context.Background(), tB, ping); err != nil {
		t.Fatalf("tB call 2 failed: %v", err)
	}
	if _, err := sess.Call(context.Background(), tC, ping); err != nil {
		t.Fatalf("tC (different destination/pin) failed: %v", err)
	}
	// Wrong host-key pin on alias-one must NOT reuse tA's master and MUST fail host-key check.
	if _, err := sess.Call(context.Background(), tWrongPin, ping); result.Classify(err).Code() != result.TransportFailure {
		t.Fatalf("wrong pin succeeded or wrong error: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	h1, ch1, sub1 := srv1.counts(t)
	h2, ch2, sub2 := srv2.counts(t)
	// srv1: 1 handshake for keyA (reused by tA + tA2), 1 handshake for keyB (reused by tB x2).
	// tWrongPin fails host-key verification before publickey auth!
	if h1 != 2 || ch1 != 4 || sub1 != 4 {
		t.Fatalf("srv1 counts: handshakes=%d channels=%d subprocesses=%d (want 2, 4, 4)", h1, ch1, sub1)
	}
	if h2 != 1 || ch2 != 1 || sub2 != 1 {
		t.Fatalf("srv2 counts: handshakes=%d channels=%d subprocesses=%d (want 1, 1, 1)", h2, ch2, sub2)
	}
}

func TestRealSSHDDeadMasterInvalidationAndLostApplyNoRetransmit(t *testing.T) {
	sshBin, _, keygenBin, username := requireOpenSSHBinaries(t)
	keyDir := shortTestDir(t)
	clientKey := filepath.Join(keyDir, "deploy_key")
	clientPub := generateED25519Key(t, keygenBin, clientKey)

	srv := startDisposableSSHD(t, true, []string{clientPub})

	sshCfg := filepath.Join(keyDir, "ssh_config")
	cfgBody := fmt.Sprintf("Host brine-drop\n  HostName 127.0.0.1\n  Port %d\n  User %s\n", srv.port, username)
	if err := os.WriteFile(sshCfg, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	wrapper := writeSSHWrapper(t, keyDir, sshBin, sshCfg)

	sess := NewSession(SessionConfig{
		KnownHostsDir: filepath.Join(keyDir, "pins"),
		LookPath:      func(string) (string, error) { return wrapper, nil },
	})
	defer func() { _ = sess.Close() }()

	target := Target{Name: "drop", Destination: "brine-drop", IdentityPath: clientKey, PinnedHostKey: srv.hostKeyPub}
	ping := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "p1", Args: json.RawMessage(`{}`)}

	// Part 1: Establish master #1, kill it externally, verify next calls establish master #2 and reuse it.
	if _, err := sess.Call(context.Background(), target, ping); err != nil {
		t.Fatalf("initial ping failed: %v", err)
	}
	entry, err := sess.entryFor(target)
	if err != nil {
		t.Fatal(err)
	}
	entry.mu.Lock()
	firstMaster := entry.master
	entry.mu.Unlock()
	if firstMaster == nil {
		t.Fatal("expected active master")
	}
	if err := firstMaster.proc.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Call(context.Background(), target, ping); err != nil {
		t.Fatalf("post-kill ping 1 failed: %v", err)
	}
	if _, err := sess.Call(context.Background(), target, ping); err != nil {
		t.Fatalf("post-kill ping 2 failed: %v", err)
	}
	h, ch, sub := srv.counts(t)
	if h != 2 || ch != 3 || sub != 3 {
		t.Fatalf("after dead master recovery: handshakes=%d channels=%d subprocesses=%d (want 2, 3, 3)", h, ch, sub)
	}

	// Part 2: Lost apply acknowledgement AFTER durable host journal write.
	// Must return TransportFailure with ZERO automatic retransmission!
	if err := os.WriteFile(filepath.Join(srv.stateDir, "drop-first-apply"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	planID := "sha256:" + strings.Repeat("a", 64)
	idemKey := strings.Repeat("b", 32)
	applyArgs, _ := json.Marshal(dispatch.ApplyArgs{PlanID: planID, IdempotencyKey: idemKey})
	applyReq := dispatch.Request{Source: "fixture+test", SchemaVersion: 1, Op: "apply", RequestID: "apply-1", Args: applyArgs}

	if _, err := sess.Call(context.Background(), target, applyReq); result.Classify(err).Code() != result.TransportFailure {
		t.Fatalf("expected TransportFailure on lost apply ack, got %v", err)
	}

	// Verify host journal recorded EXACTLY 1 apply attempt (no automatic retransmission!).
	j, err := (helperJobService{stateDir: srv.stateDir}).readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if j.ApplyAttempts != 1 || len(j.ByID) != 1 {
		t.Fatalf("journal after lost ack: attempts=%d ops=%d (want 1, 1)", j.ApplyAttempts, len(j.ByID))
	}
	recordedOpID := j.ByKey[idemKey].OperationID

	// Caller explicitly recovers via deploy_operation lookup + operation status on a fresh master.
	lookupArgs, _ := json.Marshal(dispatch.DeploymentOperationQuery{PlanID: planID, Kind: ops.Deploy, Key: idemKey})
	lookupResp, err := sess.Call(context.Background(), target, dispatch.Request{Source: "fixture+test", SchemaVersion: 1, Op: "deploy_operation", RequestID: "lookup-1", Args: lookupArgs})
	if err != nil || !lookupResp.OK {
		t.Fatalf("deploy_operation lookup failed: %+v %v", lookupResp, err)
	}
	recovered, ok := lookupResp.Data.(dispatch.DeploymentOperation)
	if !ok || recovered.OperationID != recordedOpID {
		t.Fatalf("recovered op = %+v, want %s", lookupResp.Data, recordedOpID)
	}
	statusArgs, _ := json.Marshal(dispatch.OperationArgs{OperationID: recordedOpID})
	statusResp, err := sess.Call(context.Background(), target, dispatch.Request{Source: "fixture+test", SchemaVersion: 1, Op: "operation", RequestID: "status-1", Args: statusArgs})
	if err != nil || !statusResp.OK {
		t.Fatalf("operation status failed: %+v %v", statusResp, err)
	}
}

func TestRealSSHDResponseCapAndShellRefusal(t *testing.T) {
	sshBin, _, keygenBin, username := requireOpenSSHBinaries(t)
	keyDir := shortTestDir(t)
	clientKey := filepath.Join(keyDir, "deploy_key")
	clientPub := generateED25519Key(t, keygenBin, clientKey)

	srv := startDisposableSSHD(t, true, []string{clientPub})

	sshCfg := filepath.Join(keyDir, "ssh_config")
	cfgBody := fmt.Sprintf("Host brine-cap\n  HostName 127.0.0.1\n  Port %d\n  User %s\n", srv.port, username)
	if err := os.WriteFile(sshCfg, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	wrapper := writeSSHWrapper(t, keyDir, sshBin, sshCfg)

	pinsDir := filepath.Join(keyDir, "pins")
	sess := NewSession(SessionConfig{
		KnownHostsDir: pinsDir,
		LookPath:      func(string) (string, error) { return wrapper, nil },
	})
	defer func() { _ = sess.Close() }()

	target := Target{Name: "cap", Destination: "brine-cap", IdentityPath: clientKey, PinnedHostKey: srv.hostKeyPub}
	ping := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "cap-1", Args: json.RawMessage(`{}`)}

	// 1. Response size cap enforced.
	if err := os.WriteFile(filepath.Join(srv.stateDir, "oversize-response"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := sess.Call(context.Background(), target, ping)
	if err == nil || result.Classify(err).Code() != result.TransportFailure {
		t.Fatalf("oversize response not rejected with TransportFailure: %v", err)
	}
	envelope := result.Failure("brine ping", err)
	if envelope.Error == nil || transportDetails(envelope.Error).Reason != "output_limit" {
		t.Fatalf("expected output_limit diagnostic, got %+v", envelope.Error)
	}

	// 2. VerifyRestriction uses independent connection (ControlMaster=no, ControlPath=none) and succeeds.
	stateless := Client{KnownHostsDir: pinsDir, LookPath: func(string) (string, error) { return wrapper, nil }}
	if _, err := stateless.VerifyRestriction(context.Background(), target, ping); err != nil {
		t.Fatalf("VerifyRestriction failed on restricted sshd: %v", err)
	}

	// 3. Interactive shell refusal: PTY request is refused by PermitTTY no,
	// and a non-TTY arbitrary command still hits the forced dispatcher (never running `id`).
	known := filepath.Join(pinsDir, "cap.known_hosts")
	// #nosec G204 -- Test executes system ssh with typed arguments.
	ptyCmd := exec.Command(sshBin, "-F", sshCfg, "-tt",
		"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile="+known, "-o", "GlobalKnownHostsFile=none",
		"-o", "HostKeyAlias=brine-pin", "-o", "HostKeyAlgorithms=ssh-ed25519",
		"-o", "IdentitiesOnly=yes", "-o", "ControlMaster=no", "-o", "ControlPath=none",
		"-i", clientKey, "--", "brine-cap", "id")
	ptyCmd.Stdin = strings.NewReader("not-json\n")
	ptyOut, ptyErr := ptyCmd.CombinedOutput()
	if ptyErr == nil || strings.Contains(string(ptyOut), "uid=") {
		t.Fatalf("interactive PTY shell unexpectedly succeeded: err=%v out=%s", ptyErr, ptyOut)
	}
	if !strings.Contains(string(ptyOut), "PTY allocation request failed") {
		t.Fatalf("expected PTY refusal, got: %s", ptyOut)
	}
	// #nosec G204 -- Test executes system ssh with typed arguments.
	cmdAttempt := exec.Command(sshBin, "-F", sshCfg, "-T",
		"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile="+known, "-o", "GlobalKnownHostsFile=none",
		"-o", "HostKeyAlias=brine-pin", "-o", "HostKeyAlgorithms=ssh-ed25519",
		"-o", "IdentitiesOnly=yes", "-o", "ControlMaster=no", "-o", "ControlPath=none",
		"-i", clientKey, "--", "brine-cap", "id")
	cmdAttempt.Stdin = strings.NewReader("not-json\n")
	cmdOut, cmdErr := cmdAttempt.CombinedOutput()
	if cmdErr == nil || strings.Contains(string(cmdOut), "uid=") {
		t.Fatalf("arbitrary command unexpectedly executed `id`: err=%v out=%s", cmdErr, cmdOut)
	}
	if !strings.Contains(string(cmdOut), "dispatch_invalid_request") {
		t.Fatalf("expected forced dispatcher refusal, got: %s", cmdOut)
	}
}

func writeOpenSSH84CompatWrapper(t *testing.T, path, sshBin, sshCfg string) {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    ForkAfterAuthentication=*|-oForkAfterAuthentication=*)
      printf 'command-line: line 0: Bad configuration option: forkafterauthentication\n' >&2
      exit 255
      ;;
  esac
done
exec %s -F %s "$@"
`, sshBin, sshCfg)
	// #nosec G306 -- Private executable ssh compatibility test wrapper inside temporary test directory.
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestRealSSHDOpenSSH84CompatFallback(t *testing.T) {
	sshBin, _, keygenBin, username := requireOpenSSHBinaries(t)
	keyDir := shortTestDir(t)
	clientKey := filepath.Join(keyDir, "client_key")
	clientPub := generateED25519Key(t, keygenBin, clientKey)

	srv := startDisposableSSHD(t, true, []string{clientPub})
	sshCfg := filepath.Join(keyDir, "ssh_config")
	cfgBody := fmt.Sprintf("IgnoreUnknown BrineCustomUnknownOpt\nBrineCustomUnknownOpt yes\n\nHost brine-84\n  HostName 127.0.0.1\n  Port %d\n  User %s\n", srv.port, username)
	if err := os.WriteFile(sshCfg, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}

	statelessWrapper := filepath.Join(keyDir, "ssh-84-stateless.sh")
	writeOpenSSH84CompatWrapper(t, statelessWrapper, sshBin, sshCfg)
	muxWrapper := filepath.Join(keyDir, "ssh-84-mux.sh")
	writeOpenSSH84CompatWrapper(t, muxWrapper, sshBin, sshCfg)

	target := Target{Name: "compat84", Destination: "brine-84", IdentityPath: clientKey, PinnedHostKey: srv.hostKeyPub}
	pinsDir := filepath.Join(keyDir, "pins")
	ping := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "compat-1", Args: json.RawMessage(`{}`)}

	// 1. Stateless Client.Call and VerifyRestriction succeed against an OpenSSH 8.4p1-like binary.
	client := Client{KnownHostsDir: pinsDir, LookPath: func(string) (string, error) { return statelessWrapper, nil }}
	if env, err := client.Call(context.Background(), target, ping); err != nil || !env.OK {
		t.Fatalf("stateless Call failed on OpenSSH 8.4 compat wrapper: env=%+v err=%v", env, err)
	}
	if env, err := client.VerifyRestriction(context.Background(), target, ping); err != nil || !env.OK {
		t.Fatalf("stateless VerifyRestriction failed on OpenSSH 8.4 compat wrapper: env=%+v err=%v", env, err)
	}

	// 2. Uncached ControlMaster Session falls back cleanly on start and reuses one handshake.
	sess := NewSession(SessionConfig{
		KnownHostsDir: pinsDir,
		SocketDir:     keyDir,
		LookPath:      func(string) (string, error) { return muxWrapper, nil },
	})
	t.Cleanup(func() { _ = sess.Close() })
	for i := range 3 {
		req := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: fmt.Sprintf("compat-mux-%d", i), Args: json.RawMessage(`{}`)}
		if env, err := sess.Call(context.Background(), target, req); err != nil || !env.OK {
			t.Fatalf("mux Call %d failed on OpenSSH 8.4 compat wrapper: env=%+v err=%v", i, env, err)
		}
	}
	sockDir := sess.currentSocketDir()
	if err := sess.Close(); err != nil {
		t.Fatalf("Session.Close failed: %v", err)
	}
	if _, err := os.Stat(sockDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket dir survived Close: %v", err)
	}

	// 2 stateless calls + 1 mux master = 3 handshakes; 2 + 3 = 5 channels.
	handshakes, channels, subprocesses := srv.counts(t)
	if handshakes != 3 || channels != 5 || subprocesses != 5 {
		raw, _ := os.ReadFile(srv.logPath)
		t.Fatalf("counts: handshakes=%d channels=%d subprocesses=%d (want 3, 5, 5)\nsshd log:\n%s", handshakes, channels, subprocesses, raw)
	}
}
