package transport

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

const (
	CallTimeout      = dispatch.RequestTimeout
	serveCommand     = "brine host serve"
	restrictProbeCmd = "printf brine-unrestricted-key"
)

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
	args := independentSSHArgs(path, t, remoteCommand)
	runner := c.Runner
	if runner == nil {
		runner = localexec.ExecRunner{}
	}
	callCtx, cancel := context.WithTimeout(ctx, dispatch.CallTimeout(request.Op))
	defer cancel()
	output, runErr := runner.RunInput(callCtx, localexec.Command{
		Path:        ssh,
		Args:        args,
		Stdin:       input,
		Env:         sshEnvironment(),
		OutputLimit: dispatch.ResponseLimit,
		StderrTail:  true,
	})
	return decodeTransportResult(request.Op, output, runErr, callCtx.Err())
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

func baseSSHOptions(knownHostsPath string) []string {
	return []string{
		"BatchMode=yes",
		"StrictHostKeyChecking=yes",
		"UserKnownHostsFile=" + knownHostsPath,
		"GlobalKnownHostsFile=none",
		"HostKeyAlgorithms=ssh-ed25519",
		"ForwardAgent=no",
		"ClearAllForwardings=yes",
		"ForkAfterAuthentication=no",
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
	}
}

func appendSSHOptions(args []string, options []string) []string {
	for _, option := range options {
		args = append(args, "-o", option)
	}
	return args
}

func independentSSHArgs(knownHostsPath string, t Target, remoteCommand string) []string {
	args := []string{"-T"}
	args = appendSSHOptions(args, baseSSHOptions(knownHostsPath))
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
	suffix, err := randomHex(8)
	if err != nil {
		return err
	}
	stage := filepath.Join(dir, ".pin-"+suffix+".tmp")
	// #nosec G304 -- Stage path is generated inside validated KnownHostsDir.
	file, err := os.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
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
