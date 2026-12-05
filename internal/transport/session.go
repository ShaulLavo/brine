package transport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

const (
	// maxControlSocketPath leaves room for OpenSSH's 17-byte temporary bind
	// suffix (".XXXXXXXXXXXXXXXX") and NUL terminator inside Darwin's 104-byte
	// sockaddr_un.sun_path limit.
	maxControlSocketPath = 84

	// DefaultMaxConcurrentChannels stays comfortably below OpenSSH's default
	// MaxSessions=10 server limit.
	DefaultMaxConcurrentChannels = 6

	masterReadyTimeout = 10 * time.Second
	masterCheckTimeout = 2 * time.Second
	masterExitTimeout  = 2 * time.Second
	masterPollInterval = 25 * time.Millisecond
)

// SessionConfig configures a per-invocation OpenSSH ControlMaster session.
type SessionConfig struct {
	KnownHostsDir         string
	SocketDir             string
	Runner                localexec.InputRunner
	Starter               localexec.ProcessStarter
	LookPath              func(string) (string, error)
	MaxConcurrentChannels int
}

// Session owns short-lived OpenSSH ControlMaster connections for one CLI or
// TUI invocation. Callers must call Close when the invocation ends.
type Session struct {
	config SessionConfig

	sessionCtx    context.Context
	sessionCancel context.CancelFunc
	startCtx      context.Context
	startCancel   context.CancelFunc

	mu                       sync.Mutex
	closed                   bool
	forkAfterAuthUnsupported bool
	socketDir                string
	nextID                   uint64
	entries                  map[masterKey]*masterEntry
	active                   map[*masterHandle]struct{}

	closeOnce sync.Once
	closeErr  error
}

type masterKey struct {
	destination   string
	identityPath  string
	pinnedHostKey string
}

type masterEntry struct {
	// starting serializes master startup and reuse. Callers wait on it with
	// their own context, so a canceled call never queues behind a stalled
	// handshake. mu guards only short reads and writes of master.
	starting chan struct{}
	mu       sync.Mutex
	master   *masterHandle
	sem      chan struct{}
}

type masterHandle struct {
	target        Target
	knownHosts    string
	sshPath       string
	socketPath    string
	proc          localexec.Process
	env           []string
	forkAfterAuth bool
	stopStarted   atomic.Bool
	stopDone      chan struct{}
}

func (m *masterHandle) exited() bool {
	select {
	case <-m.proc.Done():
		return true
	default:
		return false
	}
}

// NewSession constructs a lazy per-invocation ControlMaster session. No
// temporary directory or SSH process is created until the first Call.
func NewSession(cfg SessionConfig) *Session {
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	startCtx, startCancel := context.WithCancel(sessionCtx)
	return &Session{
		config:        cfg,
		sessionCtx:    sessionCtx,
		sessionCancel: sessionCancel,
		startCtx:      startCtx,
		startCancel:   startCancel,
		entries:       make(map[masterKey]*masterEntry),
		active:        make(map[*masterHandle]struct{}),
	}
}

// Call executes one dispatcher request over a multiplexed channel on the
// target's owned ControlMaster. Pre-submission master failures may open a fresh
// master; once a channel request is sent, an uncertain failure is never retried.
func (s *Session) Call(ctx context.Context, t Target, request dispatch.Request) (result.Envelope, error) {
	if err := t.Validate(); err != nil {
		return result.Envelope{}, err
	}
	input, err := dispatch.EncodeRequest(request)
	if err != nil {
		return result.Envelope{}, err
	}
	knownHosts, err := s.pinClient().PinnedHostFile(t)
	if err != nil {
		return result.Envelope{}, err
	}
	sshPath, err := resolveSSHPath(s.config.LookPath)
	if err != nil {
		return result.Envelope{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, dispatch.CallTimeout(request.Op))
	defer cancel()
	if callCtx.Err() != nil {
		return result.Envelope{}, transportFailure(request.Op, nil, callCtx.Err())
	}
	entry, release, err := s.admitChannel(callCtx, t)
	if err != nil {
		return result.Envelope{}, transportFailure(request.Op, nil, err)
	}
	defer release()
	master, err := s.ensureMaster(callCtx, entry, t, knownHosts, sshPath, request.Op)
	if err != nil {
		return result.Envelope{}, err
	}
	return s.callOverMaster(callCtx, entry, master, request.Op, input)
}

// Close gracefully exits all owned ControlMaster processes, waits until every
// active or concurrently invalidated master is reaped, and removes the
// session's private socket directory. Close is idempotent.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.closeAll()
	})
	return s.closeErr
}

func (s *Session) closeAll() error {
	entries := s.markClosedAndSnapshotEntries()
	s.startCancel()
	for _, entry := range entries {
		// startCancel ends readiness polling, so an in-progress startup
		// releases the slot promptly; waiting for it keeps Close from
		// returning before that master is stopped.
		entry.starting <- struct{}{}
		master := entry.takeMaster()
		<-entry.starting
		s.stopMaster(s.sessionCtx, master)
	}
	for _, master := range s.snapshotActiveMasters() {
		s.stopMaster(s.sessionCtx, master)
	}
	socketDir := s.currentSocketDir()
	s.sessionCancel()
	if socketDir == "" {
		return nil
	}
	return os.RemoveAll(socketDir)
}

func (s *Session) markClosedAndSnapshotEntries() []*masterEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	entries := make([]*masterEntry, 0, len(s.entries))
	for _, entry := range s.entries {
		entries = append(entries, entry)
	}
	clear(s.entries)
	return entries
}

func (s *Session) trackMaster(master *masterHandle) {
	s.mu.Lock()
	s.active[master] = struct{}{}
	s.mu.Unlock()
}

func (s *Session) untrackMaster(master *masterHandle) {
	s.mu.Lock()
	delete(s.active, master)
	s.mu.Unlock()
}

func (s *Session) snapshotActiveMasters() []*masterHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	masters := make([]*masterHandle, 0, len(s.active))
	for master := range s.active {
		masters = append(masters, master)
	}
	return masters
}

func (s *Session) pinClient() Client {
	return Client{
		KnownHostsDir: s.config.KnownHostsDir,
		Runner:        s.config.Runner,
		LookPath:      s.config.LookPath,
	}
}

func (s *Session) runner() localexec.InputRunner {
	if s.config.Runner != nil {
		return s.config.Runner
	}
	return localexec.ExecRunner{}
}

func (s *Session) starter() (localexec.ProcessStarter, error) {
	if s.config.Starter != nil {
		return s.config.Starter, nil
	}
	if s.config.Runner == nil {
		return localexec.ExecRunner{}, nil
	}
	if starter, ok := s.config.Runner.(localexec.ProcessStarter); ok {
		return starter, nil
	}
	return nil, errors.New("transport runner does not support managed processes")
}

func (s *Session) maxChannels() int {
	if s.config.MaxConcurrentChannels > 0 {
		return s.config.MaxConcurrentChannels
	}
	return DefaultMaxConcurrentChannels
}

func (s *Session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Session) currentSocketDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.socketDir
}

func (s *Session) entryFor(t Target) (*masterEntry, error) {
	key := masterKey{
		destination:   t.Destination,
		identityPath:  t.IdentityPath,
		pinnedHostKey: t.PinnedHostKey,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("transport session closed")
	}
	entry := s.entries[key]
	if entry == nil {
		entry = &masterEntry{starting: make(chan struct{}, 1), sem: make(chan struct{}, s.maxChannels())}
		s.entries[key] = entry
	}
	return entry, nil
}

// admitChannel waits, with the caller's context, for one of the target's
// MaxConcurrentChannels channel slots. release frees the slot.
func (s *Session) admitChannel(ctx context.Context, t Target) (entry *masterEntry, release func(), err error) {
	entry, err = s.entryFor(t)
	if err != nil {
		return nil, nil, err
	}
	if err := acquireChannelSlot(ctx, entry.sem); err != nil {
		return nil, nil, err
	}
	return entry, func() { <-entry.sem }, nil
}

func acquireChannelSlot(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Session) ensureMaster(ctx context.Context, entry *masterEntry, t Target, knownHosts, sshPath, op string) (*masterHandle, error) {
	if err := acquireChannelSlot(ctx, entry.starting); err != nil {
		return nil, transportFailure(op, nil, err)
	}
	defer func() { <-entry.starting }()
	if s.isClosed() {
		return nil, transportFailure(op, nil, errors.New("transport session closed"))
	}
	if alive := s.reuseExistingMaster(ctx, entry); alive != nil {
		return alive, nil
	}
	master, err := s.startMaster(ctx, t, knownHosts, sshPath, op)
	if err != nil {
		return nil, err
	}
	if s.isClosed() {
		s.stopMaster(context.WithoutCancel(ctx), master)
		return nil, transportFailure(op, nil, errors.New("transport session closed"))
	}
	entry.mu.Lock()
	entry.master = master
	entry.mu.Unlock()
	return master, nil
}

func (e *masterEntry) takeMaster() *masterHandle {
	e.mu.Lock()
	defer e.mu.Unlock()
	master := e.master
	e.master = nil
	return master
}

func (s *Session) reuseExistingMaster(ctx context.Context, entry *masterEntry) *masterHandle {
	entry.mu.Lock()
	master := entry.master
	entry.mu.Unlock()
	if master == nil {
		return nil
	}
	if !master.exited() && isControlSocketValid(s.currentSocketDir(), master.socketPath) {
		return master
	}
	s.invalidateMaster(ctx, entry, master)
	return nil
}

func isControlSocketValid(dir, socketPath string) bool {
	return validateControlSocket(dir, socketPath) == nil
}

func (s *Session) shouldIncludeForkAfterAuth(sshPath string) bool {
	s.mu.Lock()
	unsupported := s.forkAfterAuthUnsupported
	s.mu.Unlock()
	if unsupported {
		return false
	}
	return SupportsForkAfterAuth(s.config.Runner, sshPath)
}

func (s *Session) markForkAfterAuthUnsupported() {
	s.mu.Lock()
	s.forkAfterAuthUnsupported = true
	s.mu.Unlock()
}

func (s *Session) startMaster(ctx context.Context, t Target, knownHosts, sshPath, op string) (*masterHandle, error) {
	includeFork := s.shouldIncludeForkAfterAuth(sshPath)
	master, stderr, waitErr, err := s.launchMaster(ctx, t, knownHosts, sshPath, op, includeFork)
	if err == nil {
		return master, nil
	}
	if !includeFork || !isTransportExit(waitErr) || !ConfirmUnsupportedForkAfterAuth(ctx, s.config.Runner, sshPath, waitErr, stderr) {
		return nil, err
	}
	s.markForkAfterAuthUnsupported()
	master, _, _, err = s.launchMaster(ctx, t, knownHosts, sshPath, op, false)
	return master, err
}

func (s *Session) launchMaster(ctx context.Context, t Target, knownHosts, sshPath, op string, includeFork bool) (*masterHandle, []byte, error, error) {
	starter, err := s.starter()
	if err != nil {
		return nil, nil, nil, transportFailure(op, nil, err)
	}
	socketDir, socketPath, err := s.allocSocketPath()
	if err != nil {
		return nil, nil, nil, transportFailure(op, nil, err)
	}
	env := sshEnvironment()
	args := masterSSHArgs(knownHosts, socketPath, t, includeFork)
	// The master runs under the session context, so check the caller here, at
	// the one launch point: an expired caller must not start a master whose
	// request it can no longer send.
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, transportFailure(op, nil, err)
	}
	proc, err := starter.StartProcess(s.sessionCtx, localexec.Command{ //nolint:contextcheck // ControlMaster outlives a single RPC; its lifetime is bounded by Session.Close.
		Path:        sshPath,
		Args:        args,
		Env:         env,
		OutputLimit: diagnosticTailLimit,
		StderrTail:  true,
	})
	if err != nil {
		return nil, nil, nil, transportFailure(op, nil, err)
	}
	master := &masterHandle{
		target:        t,
		knownHosts:    knownHosts,
		sshPath:       sshPath,
		socketPath:    socketPath,
		proc:          proc,
		env:           env,
		forkAfterAuth: includeFork,
		stopDone:      make(chan struct{}),
	}
	s.trackMaster(master)
	if err := s.waitMasterReady(ctx, socketDir, master, op); err != nil {
		stderr := master.proc.Stderr()
		var waitErr error
		if master.exited() {
			waitErr = master.proc.Wait()
		}
		s.stopMaster(context.WithoutCancel(ctx), master)
		return nil, stderr, waitErr, err
	}
	return master, nil, nil, nil
}

func (s *Session) waitMasterReady(ctx context.Context, socketDir string, master *masterHandle, op string) error {
	waitCtx, cancel := context.WithTimeout(ctx, masterReadyTimeout)
	defer cancel()
	stopClose := context.AfterFunc(s.startCtx, cancel) //nolint:contextcheck // Mirrors Session.Close cancellation into startup readiness polling.
	defer stopClose()

	err := awaitReady(waitCtx, masterProbe{
		exited: master.proc.Done(),
		socket: func() error { return validateControlSocket(socketDir, master.socketPath) },
		check:  func(ctx context.Context) error { return s.sendControl(ctx, master, "check") },
	})
	if err != nil {
		return s.readinessFailure(master, op, err)
	}
	return nil
}

// readinessFailure reports why startup gave up. A refused control socket stays
// the cause even if the master exits afterwards: the socket is what failed.
func (s *Session) readinessFailure(master *masterHandle, op string, err error) error {
	var refused *controlSocketError
	if errors.As(err, &refused) {
		return transportFailure(op, master.proc.Stderr(), refused.cause)
	}
	return s.masterStartFailure(master, op, err)
}

// controlSocketError marks a control socket that exists but fails validation.
type controlSocketError struct{ cause error }

func (e *controlSocketError) Error() string { return e.cause.Error() }
func (e *controlSocketError) Unwrap() error { return e.cause }

var errMasterExited = errors.New("ssh control master exited before ready")

// masterProbe is the I/O that decides whether a starting master is ready.
type masterProbe struct {
	exited <-chan struct{}             // closed when the master process exits
	socket func() error                // validates the control socket; os.ErrNotExist means not yet
	check  func(context.Context) error // ssh -O check over that socket
}

// awaitReady polls p until the master answers a check. A refused check only
// means "poll again", so a check has no budget of its own: on a loaded host
// spawning ssh -O check can outlast any fixed per-check limit, and every retry
// would then be killed before it answers. ctx, the readiness budget, bounds a
// check that hangs.
func awaitReady(ctx context.Context, p masterProbe) error {
	timer := time.NewTimer(masterPollInterval)
	defer timer.Stop()
	for {
		ready, err := p.poll(ctx)
		if ready || err != nil {
			return err
		}
		if err := waitNextPoll(ctx, p.exited, timer); err != nil {
			return err
		}
	}
}

func (p masterProbe) poll(ctx context.Context) (bool, error) {
	select {
	case <-p.exited:
		return false, errMasterExited
	default:
	}
	err := p.socket()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, &controlSocketError{cause: err}
	}
	if p.check(ctx) == nil {
		return true, nil
	}
	return false, ctx.Err()
}

func waitNextPoll(ctx context.Context, done <-chan struct{}, timer *time.Timer) error {
	select {
	case <-done:
		return errMasterExited
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		timer.Reset(masterPollInterval)
		return nil
	}
}

func (s *Session) masterStartFailure(master *masterHandle, op string, cause error) error {
	if master.exited() {
		if waitErr := master.proc.Wait(); waitErr != nil {
			cause = waitErr
		}
	}
	if cause == nil {
		cause = errMasterExited
	}
	return transportFailure(op, master.proc.Stderr(), cause)
}

// callOverMaster submits the encoded request once over an established master.
// After RunInput starts, the call is never retransmitted.
func (s *Session) callOverMaster(ctx context.Context, entry *masterEntry, master *masterHandle, op string, input []byte) (result.Envelope, error) {
	if err := validateControlSocket(s.currentSocketDir(), master.socketPath); err != nil {
		s.invalidateMaster(ctx, entry, master)
		return result.Envelope{}, transportFailure(op, nil, err)
	}
	args := channelSSHArgs(master.knownHosts, master.socketPath, master.target, serveCommand, master.forkAfterAuth)
	output, runErr := s.runner().RunInput(ctx, localexec.Command{
		Path:        master.sshPath,
		Args:        args,
		Stdin:       input,
		Env:         master.env,
		OutputLimit: dispatch.ResponseLimit,
		StderrTail:  true,
	})
	if ctx.Err() != nil || isTransportExit(runErr) {
		s.invalidateIfDead(ctx, entry, master)
		stderr := output.Stderr
		if len(stderr) == 0 {
			stderr = master.proc.Stderr()
		}
		cause := runErr
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		return result.Envelope{}, transportFailure(op, stderr, cause)
	}
	if master.exited() {
		s.invalidateMaster(ctx, entry, master)
	}
	return decodeTransportResult(op, output, runErr, nil)
}

func (s *Session) invalidateIfDead(ctx context.Context, entry *masterEntry, master *masterHandle) {
	if master.exited() || validateControlSocket(s.currentSocketDir(), master.socketPath) != nil {
		s.invalidateMaster(ctx, entry, master)
		return
	}
	if ctx.Err() != nil {
		return
	}
	checkCtx, cancel := context.WithTimeout(ctx, masterCheckTimeout)
	err := s.sendControl(checkCtx, master, "check")
	cancel()
	if err != nil {
		s.invalidateMaster(ctx, entry, master)
	}
}

func (s *Session) invalidateMaster(ctx context.Context, entry *masterEntry, master *masterHandle) {
	entry.mu.Lock()
	if entry.master == master {
		entry.master = nil
	}
	entry.mu.Unlock()
	s.stopMaster(context.WithoutCancel(ctx), master)
}

func (s *Session) stopMaster(ctx context.Context, master *masterHandle) {
	if master == nil {
		return
	}
	if master.stopStarted.CompareAndSwap(false, true) {
		defer close(master.stopDone)
		defer s.untrackMaster(master)
		s.requestMasterExit(ctx, master)
		_ = master.proc.Kill()
		<-master.proc.Done()
		_ = os.Remove(master.socketPath)
		return
	}
	<-master.stopDone
}

func (s *Session) requestMasterExit(ctx context.Context, master *masterHandle) {
	if master.exited() || validateControlSocket(s.currentSocketDir(), master.socketPath) != nil {
		return
	}
	exitCtx, cancel := context.WithTimeout(ctx, masterExitTimeout)
	_ = s.sendControl(exitCtx, master, "exit")
	cancel()
	waitForExit(master.proc.Done(), masterExitTimeout)
}

func waitForExit(done <-chan struct{}, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (s *Session) sendControl(ctx context.Context, master *masterHandle, verb string) error {
	args := controlCommandArgs(master.socketPath, verb, master.target, master.forkAfterAuth)
	_, err := s.runner().RunInput(ctx, localexec.Command{
		Path:        master.sshPath,
		Args:        args,
		Env:         master.env,
		OutputLimit: diagnosticTailLimit,
		StderrTail:  true,
	})
	return err
}

func masterSSHArgs(knownHostsPath, socketPath string, t Target, includeForkAfterAuth bool) []string {
	args := []string{"-N", "-M", "-S", socketPath}
	args = appendSSHOptions(args, baseSSHOptions(knownHostsPath, includeForkAfterAuth))
	args = appendSSHOptions(args, []string{"ControlMaster=yes", "ControlPersist=no"})
	return append(args, "-i", t.IdentityPath, "--", t.Destination)
}

func channelSSHArgs(knownHostsPath, socketPath string, t Target, remoteCommand string, includeForkAfterAuth bool) []string {
	args := []string{"-T", "-S", socketPath}
	args = appendSSHOptions(args, baseSSHOptions(knownHostsPath, includeForkAfterAuth))
	args = appendSSHOptions(args, []string{
		"ControlMaster=no",
		"ControlPersist=no",
		"ProxyCommand=false",
		"ProxyUseFdpass=no",
	})
	return append(args, "-i", t.IdentityPath, "--", t.Destination, remoteCommand)
}

func controlCommandArgs(socketPath, verb string, t Target, includeForkAfterAuth bool) []string {
	args := []string{"-S", socketPath, "-O", verb}
	options := []string{
		"BatchMode=yes",
		"ForwardAgent=no",
		"ClearAllForwardings=yes",
	}
	if includeForkAfterAuth {
		options = append(options, ForkAfterAuthOption)
	}
	options = append(options,
		"PermitLocalCommand=no",
		"ControlMaster=no",
		"ControlPersist=no",
	)
	args = appendSSHOptions(args, options)
	return append(args, "--", t.Destination)
}

func (s *Session) allocSocketPath() (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", "", errors.New("transport session closed")
	}
	if s.socketDir == "" {
		dir, err := createPrivateSocketDir(s.config.SocketDir)
		if err != nil {
			return "", "", err
		}
		s.socketDir = dir
	}
	if err := validatePrivateDir(s.socketDir); err != nil {
		return "", "", err
	}
	s.nextID++
	socketPath := filepath.Join(s.socketDir, "s"+strconv.FormatUint(s.nextID, 36))
	if err := validateSocketPathFormat(socketPath); err != nil {
		return "", "", err
	}
	return s.socketDir, socketPath, nil
}

func createPrivateSocketDir(configuredBase string) (string, error) {
	base, err := selectSocketBaseDir(configuredBase)
	if err != nil {
		return "", err
	}
	for range 8 {
		suffix, err := randomHex(4)
		if err != nil {
			return "", err
		}
		dir := filepath.Join(base, "bcm-"+suffix)
		if err := validateSocketPathFormat(filepath.Join(dir, "s9999")); err != nil {
			return "", err
		}
		err = os.Mkdir(dir, 0700)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if err := validatePrivateDir(dir); err != nil {
			_ = os.Remove(dir)
			return "", err
		}
		return dir, nil
	}
	return "", errors.New("unable to allocate unique control socket directory")
}

func selectSocketBaseDir(configuredBase string) (string, error) {
	if configuredBase != "" {
		cleaned := filepath.Clean(configuredBase)
		if !validSocketBaseCandidate(cleaned) {
			return "", errors.New("configured control socket directory exceeds unix domain socket path limit or contains unsafe characters")
		}
		return cleaned, nil
	}
	tempDir := filepath.Clean(os.TempDir())
	if validSocketBaseCandidate(tempDir) {
		return tempDir, nil
	}
	if validSocketBaseCandidate("/tmp") {
		return "/tmp", nil
	}
	return "", errors.New("no valid short directory available for ssh control sockets")
}

func validSocketBaseCandidate(base string) bool {
	if !filepath.IsAbs(base) || strings.ContainsAny(base, "%\x00\r\n") {
		return false
	}
	sample := filepath.Join(base, "bcm-00000000", "s9999")
	return len(sample) <= maxControlSocketPath
}

func validateSocketPathFormat(socketPath string) error {
	if !filepath.IsAbs(socketPath) || filepath.Clean(socketPath) != socketPath {
		return errors.New("control socket path must be a clean absolute path")
	}
	if strings.ContainsAny(socketPath, "%\x00\r\n") {
		return errors.New("control socket path contains unsafe characters")
	}
	if len(socketPath) > maxControlSocketPath {
		return errors.New("control socket path exceeds unix domain socket length limit")
	}
	return nil
}

func validatePrivateDir(dir string) error {
	if dir == "" {
		return errors.New("missing control socket directory")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("control socket directory must be a private 0700 directory")
	}
	return checkOwnedByEffectiveUser(info)
}

func validateControlSocket(dir, socketPath string) error {
	if err := validatePrivateDir(dir); err != nil {
		return err
	}
	if filepath.Dir(socketPath) != dir {
		return errors.New("control socket must reside inside the session private directory")
	}
	info, err := os.Lstat(socketPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSocket == 0 {
		return errors.New("control socket path must be a unix domain socket")
	}
	if info.Mode().Perm()&0077 != 0 {
		return errors.New("control socket must have owner-only permissions")
	}
	return checkOwnedByEffectiveUser(info)
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
