package transport

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

const (
	CallTimeout         = dispatch.RequestTimeout
	serveCommand        = "brine host serve"
	restrictProbeCmd    = "printf brine-unrestricted-key"
	ForkAfterAuthOption = "ForkAfterAuthentication=no"
	sshOptionProbeLimit = 64 << 10
	sshOptionProbeWait  = 2 * time.Second
)

type sshBinaryIdentity struct {
	path    string
	size    int64
	modTime int64
}

var unsupportedForkAfterAuth sync.Map

type Client struct {
	KnownHostsDir string
	Runner        localexec.InputRunner
	LookPath      func(string) (string, error)
}

// Call never retries. A timeout does not establish a remote operation's outcome.
func (c Client) Call(ctx context.Context, t Target, request dispatch.Request) (result.Envelope, error) {
	return c.call(ctx, t, request, serveCommand)
}

// VerifyRestriction must still return the dispatcher response to a command that
// could not invoke it on an unrestricted shell key.
func (c Client) VerifyRestriction(ctx context.Context, t Target, request dispatch.Request) (result.Envelope, error) {
	return c.call(ctx, t, request, restrictProbeCmd)
}

func (c Client) call(ctx context.Context, t Target, request dispatch.Request, remoteCommand string) (result.Envelope, error) {
	if err := t.Validate(); err != nil {
		return result.Envelope{}, err
	}
	input, err := dispatch.EncodeRequest(request)
	if err != nil {
		return result.Envelope{}, err
	}
	path, err := c.PinnedHostFile(t)
	if err != nil {
		return result.Envelope{}, err
	}
	ssh, err := resolveSSHPath(c.LookPath)
	if err != nil {
		return result.Envelope{}, err
	}
	includeFork := SupportsForkAfterAuth(c.Runner, ssh)
	runner := c.Runner
	if runner == nil {
		runner = localexec.ExecRunner{}
	}
	callCtx, cancel := context.WithTimeout(ctx, dispatch.CallTimeout(request.Op))
	defer cancel()
	cmd := localexec.Command{
		Path:        ssh,
		Args:        independentSSHArgs(path, t, remoteCommand, includeFork),
		Stdin:       input,
		Env:         sshEnvironment(),
		OutputLimit: dispatch.ResponseLimit,
		StderrTail:  true,
	}
	output, runErr := runner.RunInput(callCtx, cmd)
	if includeFork && isTransportExit(runErr) && ConfirmUnsupportedForkAfterAuth(callCtx, c.Runner, ssh, runErr, output.Stderr) {
		cmd.Args = independentSSHArgs(path, t, remoteCommand, false)
		output, runErr = runner.RunInput(callCtx, cmd)
	}
	return decodeTransportResult(request.Op, output, runErr, callCtx.Err())
}

// SupportsForkAfterAuth reports whether sshPath should receive
// ForkAfterAuthentication=no on its first attempt. Disk cache entries apply
// only to real localexec.ExecRunner invocations so test mocks stay isolated.
func SupportsForkAfterAuth(runner localexec.InputRunner, sshPath string) bool {
	if !isExecRunner(runner) {
		return true
	}
	id, ok := statSSHBinary(sshPath)
	if !ok {
		return true
	}
	_, unsupported := unsupportedForkAfterAuth.Load(id)
	return !unsupported
}

// ConfirmUnsupportedForkAfterAuth verifies locally (without network I/O)
// whether an invocation failure came from an OpenSSH < 8.7 client rejecting
// ForkAfterAuthentication=no before opening any connection.
func ConfirmUnsupportedForkAfterAuth(ctx context.Context, runner localexec.InputRunner, sshPath string, runErr error, stderr []byte) bool {
	if runErr == nil || ctx.Err() != nil || !mentionsUnsupportedForkAfterAuth(stderr) {
		return false
	}
	realRunner := isExecRunner(runner)
	if runner == nil {
		runner = localexec.ExecRunner{}
	}
	probeCtx, cancel := context.WithTimeout(ctx, sshOptionProbeWait)
	defer cancel()
	out, probeErr := runner.RunInput(probeCtx, localexec.Command{
		Path:        sshPath,
		Args:        []string{"-F", "/dev/null", "-o", ForkAfterAuthOption, "-G", "localhost"},
		OutputLimit: sshOptionProbeLimit,
		StderrTail:  true,
	})
	if probeErr == nil || probeCtx.Err() != nil || !mentionsUnsupportedForkAfterAuth(out.Stderr) {
		return false
	}
	if realRunner {
		if id, ok := statSSHBinary(sshPath); ok {
			unsupportedForkAfterAuth.Store(id, true)
		}
	}
	return true
}

func isExecRunner(runner localexec.InputRunner) bool {
	if runner == nil {
		return true
	}
	_, ok := runner.(localexec.ExecRunner)
	return ok
}

func statSSHBinary(sshPath string) (sshBinaryIdentity, bool) {
	resolved := sshPath
	if !filepath.IsAbs(resolved) {
		var err error
		resolved, err = localexec.LookPath(resolved)
		if err != nil {
			return sshBinaryIdentity{}, false
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return sshBinaryIdentity{}, false
	}
	return sshBinaryIdentity{
		path:    resolved,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}, true
}

func mentionsUnsupportedForkAfterAuth(stderr []byte) bool {
	lower := strings.ToLower(string(stderr))
	return strings.Contains(lower, "bad configuration option") && strings.Contains(lower, "forkafterauthentication")
}

func resolveSSHPath(lookup func(string) (string, error)) (string, error) {
	if lookup == nil {
		lookup = localexec.LookPath
	}
	ssh, err := lookup("ssh")
	if err != nil {
		return "", result.New(result.DependencyMissing, err)
	}
	return ssh, nil
}

func baseSSHOptions(knownHostsPath string, includeForkAfterAuth bool) []string {
	options := []string{
		"BatchMode=yes",
		"StrictHostKeyChecking=yes",
		"UserKnownHostsFile=" + knownHostsPath,
		"GlobalKnownHostsFile=none",
		"HostKeyAlgorithms=ssh-ed25519",
		"ForwardAgent=no",
		"ClearAllForwardings=yes",
	}
	if includeForkAfterAuth {
		options = append(options, ForkAfterAuthOption)
	}
	return append(options,
		"IdentitiesOnly=yes",
		"RequestTTY=no",
		"PermitLocalCommand=no",
		"PreferredAuthentications=publickey",
		"VerifyHostKeyDNS=no",
		"UpdateHostKeys=no",
		"CheckHostIP=no",
		"HostKeyAlias=brine-pin",
		"ConnectTimeout=5",
		"ServerAliveInterval=5",
		"ServerAliveCountMax=1",
	)
}

func appendSSHOptions(args []string, options []string) []string {
	for _, option := range options {
		args = append(args, "-o", option)
	}
	return args
}

func independentSSHArgs(knownHostsPath string, t Target, remoteCommand string, includeForkAfterAuth bool) []string {
	args := []string{"-T"}
	args = appendSSHOptions(args, baseSSHOptions(knownHostsPath, includeForkAfterAuth))
	args = appendSSHOptions(args, []string{"ControlMaster=no", "ControlPath=none", "ControlPersist=no"})
	return append(args, "-i", t.IdentityPath, "--", t.Destination, remoteCommand)
}

func sshEnvironment() []string {
	if agent := os.Getenv("SSH_AUTH_SOCK"); agent != "" {
		return []string{"SSH_AUTH_SOCK=" + agent}
	}
	return nil
}

func exitStatus(err error) (int, bool) {
	var exit interface{ ExitCode() int }
	if !errors.As(err, &exit) {
		return 0, false
	}
	return exit.ExitCode(), true
}

func isTransportExit(err error) bool {
	if err == nil {
		return false
	}
	code, ok := exitStatus(err)
	return !ok || code == 255
}

func decodeTransportResult(op string, output localexec.Output, runErr error, ctxErr error) (result.Envelope, error) {
	if ctxErr != nil {
		return result.Envelope{}, transportFailure(op, output.Stderr, ctxErr)
	}
	// SSH status 255 describes transport failure, not a dispatcher exit category.
	if isTransportExit(runErr) {
		return result.Envelope{}, transportFailure(op, output.Stderr, runErr)
	}
	response, err := dispatch.DecodeResponse(output.Stdout, op)
	if err != nil {
		return result.Envelope{}, err
	}
	if !response.OK {
		domain := result.New(response.Error.Code, nil)
		code, ok := exitStatus(runErr)
		if !ok || code != result.ExitCode(domain) {
			return result.Envelope{}, result.New(result.TransportInvalidResponse, runErr)
		}
		return response, domain
	}
	if runErr != nil {
		return result.Envelope{}, result.New(result.TransportInvalidResponse, runErr)
	}
	return response, nil
}

// PinnedHostFile prepares the target's exact SSH host-key pin for an operator channel.
func (c Client) PinnedHostFile(t Target) (string, error) {
	if err := t.Validate(); err != nil {
		return "", err
	}
	fail := func(err error) (string, error) { return "", result.New(result.TransportInvalidTarget, err) }
	if !safePath(c.KnownHostsDir) {
		return fail(nil)
	}
	if err := os.MkdirAll(c.KnownHostsDir, 0700); err != nil {
		return fail(err)
	}
	info, err := os.Lstat(c.KnownHostsDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return fail(err)
	}
	path := filepath.Join(c.KnownHostsDir, t.Name+".known_hosts")
	want := []byte("brine-pin " + t.PinnedHostKey + "\n")
	verified, err := verifyExistingPinFile(path, want)
	if err == nil {
		return verified, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fail(err)
	}
	if err := publishPinFile(c.KnownHostsDir, path, want); err != nil {
		return fail(err)
	}
	return path, nil
}

func publishPinFile(dir, path string, want []byte) error {
	file, err := os.CreateTemp(dir, ".pin-*.tmp")
	if err != nil {
		return err
	}
	stage := file.Name()
	_, writeErr := file.Write(want)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = os.Remove(stage)
		return err
	}
	linkErr := os.Link(stage, path)
	_ = os.Remove(stage)
	if errors.Is(linkErr, os.ErrExist) {
		_, err := verifyExistingPinFile(path, want)
		return err
	}
	return linkErr
}

func verifyExistingPinFile(path string, want []byte) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return "", errors.New("pin file is not a private regular file")
	}
	// #nosec G304 -- Validated pin path inside KnownHostsDir.
	existingFile, err := os.Open(path)
	if err != nil {
		return "", err
	}
	existing, readErr := io.ReadAll(io.LimitReader(existingFile, int64(len(want)+1)))
	if err := errors.Join(readErr, existingFile.Close()); err != nil {
		return "", err
	}
	if string(existing) != string(want) {
		return "", errors.New("pin file contents mismatch")
	}
	return path, nil
}
