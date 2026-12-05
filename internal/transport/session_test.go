package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

func TestControlMasterConfigSafetyPrecedence(t *testing.T) {
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("system OpenSSH unavailable")
	}
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	marker := filepath.Join(dir, "must-not-exist")
	contents := `IgnoreUnknown BrineCustomUnknownOpt
BrineCustomUnknownOpt yes

Host fixture_alias
 HostName fixture.invalid
 User runner
 Port 2222
 ProxyJump fixture-jump
 ProxyUseFdpass yes
 ForkAfterAuthentication yes
 ControlMaster auto
 ControlPath /tmp/hostile-cm-%r@%h:%p
 ControlPersist 10m
 ForwardAgent yes
 ClearAllForwardings no
 LocalForward 20001 fixture.invalid:20002
 RemoteForward 20003 fixture.invalid:20004
 DynamicForward 20005
 PermitLocalCommand yes
 LocalCommand touch ` + marker + `
 BatchMode no
 StrictHostKeyChecking no
 UserKnownHostsFile /fixture/config-pin
 GlobalKnownHostsFile /fixture/global-pin
 IdentitiesOnly no
 RequestTTY force
`
	if err := os.WriteFile(config, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	target := validTarget()
	target.Destination = "fixture_alias"
	target.IdentityPath = filepath.Join(dir, "identity")
	if err := os.WriteFile(target.IdentityPath, []byte("synthetic identity fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	known := filepath.Join(dir, "fixture.known_hosts")
	sock := filepath.Join(dir, "m1")

	checkConfig := func(name string, sshArgs []string, wants []string) {
		t.Helper()
		args := append([]string{"-G", "-F", config}, sshArgs...)
		// #nosec G204 -- Test executes system ssh -G with typed args.
		out, runErr := exec.Command(ssh, args...).Output()
		if runErr != nil {
			t.Fatalf("%s: ssh -G failed: %v", name, runErr)
		}
		got := string(out)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s: missing %q in ssh -G output:\n%s", name, want, got)
			}
		}
		if strings.Contains(got, "/tmp/hostile-cm-") {
			t.Errorf("%s: hostile ControlPath survived:\n%s", name, got)
		}
		for _, line := range strings.Split(got, "\n") {
			if strings.HasPrefix(line, "localforward ") || strings.HasPrefix(line, "remoteforward ") || strings.HasPrefix(line, "dynamicforward ") {
				t.Errorf("%s: forward survived %q", name, line)
			}
		}
	}

	checkConfig("master", masterSSHArgs(known, sock, target, true), []string{
		"hostname fixture.invalid\n", "user runner\n", "port 2222\n", "proxyjump fixture-jump\n",
		"controlmaster true\n", "controlpath " + sock + "\n", "controlpersist no\n",
		"forkafterauthentication no\n", "ignoreunknown BrineCustomUnknownOpt\n",
		"batchmode yes\n", "stricthostkeychecking true\n", "forwardagent no\n",
		"clearallforwardings yes\n", "permitlocalcommand no\n", "identitiesonly yes\n",
		"requesttty false\n", "userknownhostsfile " + known + "\n", "globalknownhostsfile none\n",
	})
	checkConfig("channel", channelSSHArgs(known, sock, target, serveCommand, true), []string{
		"hostname fixture.invalid\n", "user runner\n", "port 2222\n",
		"controlmaster false\n", "controlpath " + sock + "\n", "controlpersist no\n",
		"forkafterauthentication no\n", "ignoreunknown BrineCustomUnknownOpt\n",
		"proxycommand false\n", "proxyusefdpass no\n",
		"batchmode yes\n", "stricthostkeychecking true\n", "forwardagent no\n",
		"clearallforwardings yes\n", "permitlocalcommand no\n", "identitiesonly yes\n",
		"requesttty false\n", "userknownhostsfile " + known + "\n", "globalknownhostsfile none\n",
	})
	checkConfig("control-check", controlCommandArgs(sock, "check", target, true), []string{
		"hostname fixture.invalid\n", "user runner\n", "port 2222\n", "proxyjump fixture-jump\n",
		"controlmaster false\n", "controlpath " + sock + "\n", "controlpersist no\n",
		"forkafterauthentication no\n", "ignoreunknown BrineCustomUnknownOpt\n",
		"batchmode yes\n", "forwardagent no\n", "clearallforwardings yes\n", "permitlocalcommand no\n",
	})
	checkConfig("independent", independentSSHArgs(known, target, restrictProbeCmd, true), []string{
		"hostname fixture.invalid\n", "user runner\n", "port 2222\n", "proxyjump fixture-jump\n",
		"controlmaster false\n", "controlpersist no\n",
		"forkafterauthentication no\n", "ignoreunknown BrineCustomUnknownOpt\n",
		"batchmode yes\n", "stricthostkeychecking true\n", "forwardagent no\n",
		"clearallforwardings yes\n", "permitlocalcommand no\n",
	})
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("LocalCommand executed")
	}
}

func TestSessionSocketPathLengthAndOwnershipValidation(t *testing.T) {
	t.Run("rejects overly long configured SocketDir", func(t *testing.T) {
		tooLong := "/" + strings.Repeat("a", maxControlSocketPath)
		if _, err := selectSocketBaseDir(tooLong); err == nil {
			t.Fatal("accepted overly long SocketDir")
		}
	})
	t.Run("rejects percent tokens in SocketDir", func(t *testing.T) {
		if _, err := selectSocketBaseDir("/tmp/brine-%h"); err == nil {
			t.Fatal("accepted percent token in SocketDir")
		}
	})
	t.Run("falls back to /tmp when TMPDIR is too long", func(t *testing.T) {
		t.Setenv("TMPDIR", "/tmp/"+strings.Repeat("x", maxControlSocketPath))
		got, err := selectSocketBaseDir("")
		if err != nil {
			t.Fatal(err)
		}
		if got != "/tmp" {
			t.Fatalf("base = %q, want /tmp", got)
		}
	})
	t.Run("validates directory and socket permissions and types", func(t *testing.T) {
		base := shortTestDir(t)
		privDir := filepath.Join(base, "priv")
		if err := os.Mkdir(privDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := validatePrivateDir(privDir); err != nil {
			t.Fatalf("valid 0700 dir rejected: %v", err)
		}
		// Reject symlink directory.
		symDir := filepath.Join(base, "sym")
		if err := os.Symlink(privDir, symDir); err != nil {
			t.Fatal(err)
		}
		if err := validatePrivateDir(symDir); err == nil {
			t.Fatal("symlink dir accepted")
		}
		// Reject regular file masquerading as socket.
		reg := filepath.Join(privDir, "reg")
		if err := os.WriteFile(reg, []byte("not-a-socket"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := validateControlSocket(privDir, reg); err == nil {
			t.Fatal("regular file accepted as socket")
		}
		// Real Unix socket with 0600 passes, 0644 refuses.
		sock := filepath.Join(privDir, "s1")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		if err := os.Chmod(sock, 0600); err != nil {
			t.Fatal(err)
		}
		if err := validateControlSocket(privDir, sock); err != nil {
			t.Fatalf("valid 0600 socket rejected: %v", err)
		}
		// #nosec G302 -- Deliberately test refusal of overly permissive socket mode.
		if err := os.Chmod(sock, 0644); err != nil {
			t.Fatal(err)
		}
		if err := validateControlSocket(privDir, sock); err == nil {
			t.Fatal("world-readable socket accepted")
		}
		// Reject socket symlink.
		if err := os.Chmod(sock, 0600); err != nil {
			t.Fatal(err)
		}
		sockSym := filepath.Join(privDir, "s2")
		if err := os.Symlink(sock, sockSym); err != nil {
			t.Fatal(err)
		}
		if err := validateControlSocket(privDir, sockSym); err == nil {
			t.Fatal("socket symlink accepted")
		}
		// Reject world-readable private dir.
		// #nosec G302 -- Deliberately test refusal of overly permissive directory mode.
		if err := os.Chmod(privDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := validateControlSocket(privDir, sock); err == nil {
			t.Fatal("0755 socket dir accepted")
		}
		// #nosec G302 -- Restore owner-only private directory permissions for cleanup.
		_ = os.Chmod(privDir, 0700)
	})
}

func shortTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type fakeProcess struct {
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	err    error
	stderr []byte
	ln     net.Listener
	killed atomic.Bool
}

func newFakeProcess(t *testing.T, socketPath string) *fakeProcess {
	t.Helper()
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", socketPath, err)
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	return &fakeProcess{done: make(chan struct{}), ln: ln}
}

func (p *fakeProcess) Done() <-chan struct{} { return p.done }
func (p *fakeProcess) Wait() error {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}
func (p *fakeProcess) Stderr() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.stderr...)
}
func (p *fakeProcess) Kill() error {
	p.killed.Store(true)
	p.finish(errors.New("killed"))
	return nil
}
func (p *fakeProcess) finish(err error) {
	p.once.Do(func() {
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		if p.ln != nil {
			_ = p.ln.Close()
		}
		close(p.done)
	})
}

type fakeMuxHarness struct {
	t           *testing.T
	mu          sync.Mutex
	starts      int
	checks      int
	exits       int
	channels    int
	inFlight    int
	maxInFlight int
	procs       map[string]*fakeProcess
	onChannel   func(cmd localexec.Command, proc *fakeProcess) (localexec.Output, error)
	onExit      func(proc *fakeProcess)
	beforeStart func() error
}

func (h *fakeMuxHarness) StartProcess(_ context.Context, cmd localexec.Command) (localexec.Process, error) {
	sock := flagValue(cmd.Args, "-S")
	if sock == "" {
		return nil, errors.New("missing -S socket argument")
	}
	if !slices.Contains(cmd.Args, "-N") || !slices.Contains(cmd.Args, "-M") || !slices.Contains(cmd.Args, "ControlMaster=yes") || !slices.Contains(cmd.Args, "ControlPersist=no") || !slices.Contains(cmd.Args, "ForkAfterAuthentication=no") {
		return nil, errors.New("master missing required ControlMaster flags")
	}
	if h.beforeStart != nil {
		if err := h.beforeStart(); err != nil {
			return nil, err
		}
	}
	proc := newFakeProcess(h.t, sock)
	h.mu.Lock()
	h.starts++
	if h.procs == nil {
		h.procs = make(map[string]*fakeProcess)
	}
	h.procs[sock] = proc
	h.mu.Unlock()
	return proc, nil
}

func (h *fakeMuxHarness) RunInput(_ context.Context, cmd localexec.Command) (localexec.Output, error) {
	sock := flagValue(cmd.Args, "-S")
	verb := flagValue(cmd.Args, "-O")
	h.mu.Lock()
	proc := h.procs[sock]
	h.mu.Unlock()
	if verb == "check" {
		h.mu.Lock()
		h.checks++
		h.mu.Unlock()
		if proc == nil {
			return localexec.Output{Stderr: []byte("Control socket connect: No such file or directory\n")}, fakeExitError(255)
		}
		select {
		case <-proc.Done():
			return localexec.Output{Stderr: []byte("Control socket connect: Connection refused\n")}, fakeExitError(255)
		default:
			return localexec.Output{}, nil
		}
	}
	if verb == "exit" {
		h.mu.Lock()
		h.exits++
		h.mu.Unlock()
		if h.onExit != nil {
			h.onExit(proc)
			return localexec.Output{}, nil
		}
		if proc != nil {
			proc.finish(nil)
		}
		return localexec.Output{}, nil
	}
	h.mu.Lock()
	h.channels++
	h.inFlight++
	if h.inFlight > h.maxInFlight {
		h.maxInFlight = h.inFlight
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.inFlight--
		h.mu.Unlock()
	}()
	if h.onChannel != nil {
		return h.onChannel(cmd, proc)
	}
	return localexec.Output{Stdout: pingBytes(h.t)}, nil
}

type fakeExitError int

func (e fakeExitError) Error() string { return "exit status" }
func (e fakeExitError) ExitCode() int { return int(e) }

func flagValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

// fixtureCap bounds a wait on the fake ssh harness. It is far above any healthy
// wait on a loaded host, and it fails through t.Fatal so cleanups still run.
const fixtureCap = 2 * time.Minute

func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(fixtureCap)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("waited %v for %s", fixtureCap, what)
	}
	var zero T
	return zero
}

// waitParked waits until want goroutines are blocked in a select inside fn,
// called directly from caller. It reads goroutine stacks, so it observes where
// callers wait instead of guessing from elapsed time.
func waitParked(t *testing.T, want int, fn, caller string) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	limit := time.NewTimer(fixtureCap)
	defer limit.Stop()
	for parkedIn(fn, caller) != want {
		select {
		case <-limit.C:
			t.Fatalf("waited %v for %d goroutines parked in %s from %s; found %d", fixtureCap, want, fn, caller, parkedIn(fn, caller))
		case <-ticker.C:
		}
	}
}

func parkedIn(fn, caller string) int {
	buf := make([]byte, 1<<16)
	n := runtime.Stack(buf, true)
	for n == len(buf) {
		buf = make([]byte, 2*len(buf))
		n = runtime.Stack(buf, true)
	}
	count := 0
	for _, g := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(g, " [select") && calledFrom(g, fn, caller) {
			count++
		}
	}
	return count
}

// calledFrom reports whether the stack's first frame in fn is called by caller.
// Frames alternate a function line and an indented file line.
func calledFrom(stack, fn, caller string) bool {
	var frames []string
	for _, line := range strings.Split(stack, "\n") {
		if line != "" && !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, "goroutine ") {
			frames = append(frames, line)
		}
	}
	for i := 0; i+1 < len(frames); i++ {
		if strings.Contains(frames[i], fn) {
			return strings.Contains(frames[i+1], caller)
		}
	}
	return false
}

// expiringContext ends with DeadlineExceeded when the test says so, like a
// request whose deadline passed at a chosen moment.
type expiringContext struct {
	context.Context
	done chan struct{}
}

func newExpiringContext() (*expiringContext, func()) {
	ctx := &expiringContext{Context: context.Background(), done: make(chan struct{})}
	return ctx, sync.OnceFunc(func() { close(ctx.done) })
}

func (c *expiringContext) Done() <-chan struct{} { return c.done }
func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestSessionConcurrencyBoundAndCleanup(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 16)
	h := &fakeMuxHarness{
		t: t,
		onChannel: func(_ localexec.Command, _ *fakeProcess) (localexec.Output, error) {
			entered <- struct{}{}
			<-release
			return localexec.Output{Stdout: pingBytes(t)}, nil
		},
	}
	dir := shortTestDir(t)
	sess := NewSession(SessionConfig{
		KnownHostsDir:         filepath.Join(dir, "pins"),
		SocketDir:             dir,
		Runner:                h,
		Starter:               h,
		LookPath:              func(string) (string, error) { return "/fixture/ssh", nil },
		MaxConcurrentChannels: 3,
	})
	t.Cleanup(func() { _ = sess.Close() })
	// Cleanups run last-in first-out, so a failed wait releases the blocked
	// channels before Close waits for them.
	releaseChannels := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseChannels)
	req := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "conc", Args: json.RawMessage(`{}`)}
	var wg sync.WaitGroup
	errs := make(chan error, 9)
	for range 9 {
		wg.Go(func() {
			_, err := sess.Call(context.Background(), validTarget(), req)
			errs <- err
		})
	}
	for range 3 {
		receiveWithin(t, entered, "a concurrent channel")
	}
	// With three channels held, the other six calls must be parked at the
	// channel gate, and none may reach a fourth channel.
	waitParked(t, 6, "transport.acquireChannelSlot(", "transport.(*Session).Call(")
	h.mu.Lock()
	running := h.channels
	h.mu.Unlock()
	if running != 3 {
		t.Fatalf("%d channels started while MaxConcurrentChannels=3", running)
	}
	releaseChannels()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("channel call failed: %v", err)
		}
	}
	sockDir := sess.currentSocketDir()
	if sockDir == "" {
		t.Fatal("expected private socket dir to be allocated")
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := os.Stat(sockDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket dir survived Close: %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.starts != 1 || h.checks != 1 || h.exits != 1 || h.channels != 9 || h.maxInFlight != 3 {
		t.Fatalf("starts=%d checks=%d exits=%d channels=%d maxInFlight=%d", h.starts, h.checks, h.exits, h.channels, h.maxInFlight)
	}
}

func TestSessionCanceledCallDoesNotQueueBehindMasterStartup(t *testing.T) {
	var attempts atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan error)
	h := &fakeMuxHarness{
		t: t,
		beforeStart: func() error {
			attempts.Add(1)
			entered <- struct{}{}
			return <-release
		},
		onChannel: func(localexec.Command, *fakeProcess) (localexec.Output, error) {
			return localexec.Output{Stdout: pingBytes(t)}, nil
		},
	}
	dir := shortTestDir(t)
	sess := NewSession(SessionConfig{
		KnownHostsDir: filepath.Join(dir, "pins"),
		SocketDir:     dir,
		Runner:        h,
		Starter:       h,
		LookPath:      func(string) (string, error) { return "/fixture/ssh", nil },
	})
	t.Cleanup(func() { _ = sess.Close() })
	// Runs before Close, so a regression fails instead of hanging on a stalled start.
	t.Cleanup(func() { close(release) })
	req := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "stall", Args: json.RawMessage(`{}`)}
	first := make(chan error, 1)
	go func() {
		_, err := sess.Call(context.Background(), validTarget(), req)
		first <- err
	}()
	receiveWithin(t, entered, "the first call's master start")
	ctx, expire := newExpiringContext()
	defer expire()
	waiter := make(chan error, 1)
	go func() {
		_, err := sess.Call(ctx, validTarget(), req)
		waiter <- err
	}()
	// Expire the waiter only once it is parked on the startup slot, so the
	// test exercises leaving that queue rather than an early deadline check.
	waitParked(t, 1, "transport.acquireChannelSlot(", "transport.(*Session).ensureMaster(")
	expire()
	if err := receiveWithin(t, waiter, "the canceled call leaving a stalled master startup"); result.Classify(err).Code() != result.TransportFailure || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled waiter returned %v", err)
	}
	// The stalled handshake fails after the waiter gave up; nothing may start
	// another master for the expired request.
	release <- errors.New("handshake failed")
	if err := receiveWithin(t, first, "the first call finishing"); err == nil {
		t.Fatal("failed master startup reported success")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("master start attempts=%d, want 1", got)
	}
}

func TestSessionNeverRetransmitsAfterSubmissionFailure(t *testing.T) {
	var submissions atomic.Int32
	h := &fakeMuxHarness{
		t: t,
		onChannel: func(cmd localexec.Command, proc *fakeProcess) (localexec.Output, error) {
			n := submissions.Add(1)
			if n == 1 {
				// Simulate master dying after the request was sent over the channel.
				proc.finish(errors.New("connection lost"))
				return localexec.Output{Stderr: []byte("Connection closed\n")}, fakeExitError(255)
			}
			return localexec.Output{Stdout: pingBytes(t)}, nil
		},
	}
	dir := shortTestDir(t)
	sess := NewSession(SessionConfig{
		KnownHostsDir: filepath.Join(dir, "pins"),
		SocketDir:     dir,
		Runner:        h,
		Starter:       h,
		LookPath:      func(string) (string, error) { return "/fixture/ssh", nil },
	})
	defer func() { _ = sess.Close() }()

	req := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "once", Args: json.RawMessage(`{}`)}
	if _, err := sess.Call(context.Background(), validTarget(), req); result.Classify(err).Code() != result.TransportFailure {
		t.Fatalf("expected TransportFailure, got %v", err)
	}
	if got := submissions.Load(); got != 1 {
		t.Fatalf("uncertain call was retransmitted: submissions=%d, want 1", got)
	}
	// Next call must establish a fresh master and succeed.
	if _, err := sess.Call(context.Background(), validTarget(), req); err != nil {
		t.Fatalf("recovery call failed: %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.starts != 2 || h.channels != 2 {
		t.Fatalf("starts=%d channels=%d, want starts=2 channels=2", h.starts, h.channels)
	}
}

func TestSessionCloseWaitsForConcurrentlyInvalidatedMasterReap(t *testing.T) {
	dir := shortTestDir(t)
	synctest.Test(t, func(t *testing.T) {
		runCloseWaitsForInvalidatedMasterReap(t, dir)
	})
}

func runCloseWaitsForInvalidatedMasterReap(t *testing.T, dir string) {
	t.Helper()
	exitEntered := make(chan struct{})
	releaseExit := make(chan struct{})
	var exitOnce sync.Once
	h := &fakeMuxHarness{
		t: t,
		onExit: func(proc *fakeProcess) {
			exitOnce.Do(func() { close(exitEntered) })
			<-releaseExit
			if proc != nil {
				proc.finish(nil)
			}
		},
	}
	sess := NewSession(SessionConfig{
		KnownHostsDir: filepath.Join(dir, "pins"),
		SocketDir:     dir,
		Runner:        h,
		Starter:       h,
		LookPath:      func(string) (string, error) { return "/fixture/ssh", nil },
	})
	defer func() {
		select {
		case <-releaseExit:
		default:
			close(releaseExit)
		}
		_ = sess.Close()
	}()

	req := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "inv-reap", Args: json.RawMessage(`{}`)}
	target := validTarget()
	if _, err := sess.Call(context.Background(), target, req); err != nil {
		t.Fatalf("initial call failed: %v", err)
	}
	entry, err := sess.entryFor(target)
	if err != nil {
		t.Fatal(err)
	}
	entry.mu.Lock()
	master := entry.master
	entry.mu.Unlock()
	if master == nil {
		t.Fatal("expected active master")
	}

	invalidateDone := make(chan struct{})
	go func() {
		defer close(invalidateDone)
		sess.invalidateMaster(context.Background(), entry, master)
	}()

	<-exitEntered
	entry.mu.Lock()
	cleared := entry.master == nil
	entry.mu.Unlock()
	if !cleared {
		t.Fatal("expected entry.master to be cleared before Close")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- sess.Close()
	}()

	// Wait until both invalidateMaster (blocked on releaseExit) and Close
	// (blocked on master.closeOnce.Do) are durably blocked in the bubble.
	synctest.Wait()
	select {
	case closeErr := <-closeDone:
		t.Fatalf("Close returned before invalidated master finished reaping: err=%v exited=%t", closeErr, master.exited())
	default:
	}
	if master.exited() {
		t.Fatal("master unexpectedly exited while releaseExit is held")
	}

	close(releaseExit)
	if closeErr := <-closeDone; closeErr != nil {
		t.Fatalf("Close failed: %v", closeErr)
	}
	if !master.exited() {
		t.Fatal("Close returned while master.proc.Done() was still open")
	}
	<-invalidateDone
	if _, statErr := os.Stat(sess.currentSocketDir()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("socket dir survived Close: %v", statErr)
	}
}

type fakeExitCodeError int

func (e fakeExitCodeError) Error() string { return "exit status" }
func (e fakeExitCodeError) ExitCode() int { return int(e) }

type forkProbeRunner struct {
	remoteCalls int
	probeCalls  int
	probeAccept bool
	response    []byte
}

func (r *forkProbeRunner) RunInput(_ context.Context, c localexec.Command) (localexec.Output, error) {
	if slices.Contains(c.Args, "-G") {
		r.probeCalls++
		if r.probeAccept {
			return localexec.Output{Stdout: []byte("forkafterauthentication no\n")}, nil
		}
		return localexec.Output{Stderr: []byte("command-line: line 0: Bad configuration option: forkafterauthentication\n")}, fakeExitCodeError(255)
	}
	r.remoteCalls++
	if slices.Contains(c.Args, ForkAfterAuthOption) {
		return localexec.Output{Stderr: []byte("command-line: line 0: Bad configuration option: forkafterauthentication\n")}, fakeExitCodeError(255)
	}
	return localexec.Output{Stdout: r.response}, nil
}

func TestClientForkAfterAuthFallbackRequiresLocalProbeProof(t *testing.T) {
	req := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "fork-proof", Args: json.RawMessage(`{}`)}

	t.Run("falls back once when local probe confirms older ssh", func(t *testing.T) {
		runner := &forkProbeRunner{probeAccept: false, response: pingBytes(t)}
		client := Client{
			Runner:        runner,
			KnownHostsDir: filepath.Join(t.TempDir(), "pins"),
			LookPath:      func(string) (string, error) { return "/fixture/ssh-8.4", nil },
		}
		env, err := client.Call(context.Background(), validTarget(), req)
		if err != nil || !env.OK {
			t.Fatalf("expected OpenSSH 8.4 fallback to succeed, got env=%+v err=%v", env, err)
		}
		if runner.remoteCalls != 2 || runner.probeCalls != 1 {
			t.Fatalf("calls: remote=%d probe=%d, want 2, 1", runner.remoteCalls, runner.probeCalls)
		}
	})

	t.Run("refuses retry when local probe accepts ForkAfterAuthentication", func(t *testing.T) {
		runner := &forkProbeRunner{probeAccept: true, response: pingBytes(t)}
		client := Client{
			Runner:        runner,
			KnownHostsDir: filepath.Join(t.TempDir(), "pins"),
			LookPath:      func(string) (string, error) { return "/fixture/ssh-10.6", nil },
		}
		if _, err := client.Call(context.Background(), validTarget(), req); result.Classify(err).Code() != result.TransportFailure {
			t.Fatalf("expected TransportFailure when local probe succeeds, got %v", err)
		}
		if runner.remoteCalls != 1 || runner.probeCalls != 1 {
			t.Fatalf("spoofed remote error was retried: remote=%d probe=%d, want 1, 1", runner.remoteCalls, runner.probeCalls)
		}
	})
}
