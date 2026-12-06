package localexec

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ShaulLavo/brine/internal/runnerstorage"
)

const CommandOutputLimit = 256 * 1024

type ErrorKind string

const (
	NotFound       ErrorKind = "not_found"
	Failed         ErrorKind = "failed"
	Timeout        ErrorKind = "timeout"
	UnknownOutcome ErrorKind = "unknown_outcome"
	Invalid        ErrorKind = "invalid_input"
)

// Error deliberately excludes subprocess output, arguments and underlying OS errors.
type Error struct {
	Kind     ErrorKind
	ExitCode int
	cause    error
}

func (e *Error) Error() string { return "runtime operation: " + string(e.Kind) }
func (e *Error) Unwrap() error { return e.cause }

type Command struct {
	Path        string
	Args        []string
	Stdin       []byte
	Env         []string
	Dir         string
	Timeout     time.Duration
	Mutation    bool
	OutputLimit int
	StderrTail  bool
	// ExtraFiles are inherited by the child as descriptors 3 and up. Only
	// RunInput passes them.
	ExtraFiles []*os.File
}
type Result struct {
	Stdout, Stderr string
	ExitCode       int
	Truncated      bool
}
type Executor interface {
	Execute(context.Context, Command) (Result, error)
}

func (ExecRunner) Execute(ctx context.Context, c Command) (Result, error) {
	if c.Timeout <= 0 || c.Path == "" {
		return Result{}, &Error{Kind: Invalid}
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	if ctx.Err() != nil {
		return Result{}, &Error{Kind: Timeout, cause: ctx.Err()}
	}
	path, err := LookPath(c.Path)
	if err != nil {
		return Result{}, err
	}
	env, home, err := commandEnvironment(c.Env, false)
	if err != nil {
		return Result{}, err
	}
	stdout, stderr := &commandOutput{}, &commandOutput{}
	cmd := exec.CommandContext(ctx, path, c.Args...)
	configureProcessGroup(cmd)
	cmd.Dir = c.Dir
	cmd.Env = env
	if cmd.Dir == "" {
		cmd.Dir = home
	}
	cmd.Stdin = bytes.NewReader(c.Stdin)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 100 * time.Millisecond
	if err := cmd.Start(); err != nil {
		kind := Failed
		if ctx.Err() != nil {
			return Result{}, &Error{Kind: Timeout, cause: ctx.Err()}
		}
		return Result{}, &Error{Kind: kind, ExitCode: -1}
	}
	defer cleanupProcessGroup(cmd)
	err = cmd.Wait()
	out, outTruncated := stdout.snapshot()
	errout, errTruncated := stderr.snapshot()
	result := Result{Stdout: out, Stderr: errout, ExitCode: cmd.ProcessState.ExitCode(), Truncated: outTruncated || errTruncated}
	if ctx.Err() != nil {
		kind := Timeout
		if c.Mutation {
			kind = UnknownOutcome
		}
		return result, &Error{Kind: kind, ExitCode: result.ExitCode, cause: ctx.Err()}
	}
	if err != nil {
		kind := Failed
		// A wait/drain failure after a successful start cannot prove a mutation failed.
		var exit *exec.ExitError
		if c.Mutation && (!errors.As(err, &exit) || result.ExitCode < 0) {
			kind = UnknownOutcome
		}
		return result, &Error{Kind: kind, ExitCode: result.ExitCode}
	}
	return result, nil
}

// LookPath resolves executable names using the controlled child search path.
// exec.Command would otherwise search the dispatcher's ambient PATH first.
func LookPath(name string) (string, error) {
	if filepath.IsAbs(name) {
		return name, nil
	}
	if strings.ContainsAny(name, "/\\") {
		return "", &Error{Kind: Invalid}
	}
	return findExecutable(name, []string{"/usr/bin", "/bin"})
}

func findExecutable(name string, directories []string) (string, error) {
	missing := true
	for _, dir := range directories {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		missing = false
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return path, nil
		}
	}
	if missing {
		return "", &Error{Kind: NotFound, ExitCode: -1, cause: exec.ErrNotFound}
	}
	return "", &Error{Kind: Failed, ExitCode: -1}
}

func commandEnvironment(overrides []string, allowAgent bool) ([]string, string, error) {
	identity, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil || !filepath.IsAbs(identity.HomeDir) {
		return nil, "", &Error{Kind: Failed}
	}
	for _, entry := range overrides {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, "", &Error{Kind: Invalid}
		}
		switch key {
		case "QUADLET_UNIT_DIRS":
			if !filepath.IsAbs(value) || filepath.Clean(value) != value {
				return nil, "", &Error{Kind: Invalid}
			}
		case "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS":
		case "SSH_AUTH_SOCK":
			if !allowAgent {
				return nil, "", &Error{Kind: Invalid}
			}
		case "LC_ALL":
			if value != "C" {
				return nil, "", &Error{Kind: Invalid}
			}
		case "CONTAINERS_STORAGE_CONF":
			if value != runnerstorage.Path {
				return nil, "", &Error{Kind: Invalid}
			}
		default:
			return nil, "", &Error{Kind: Invalid}
		}
	}
	runtime := "/run/user/" + identity.Uid
	env := []string{
		"HOME=" + identity.HomeDir, "USER=" + identity.Username, "LOGNAME=" + identity.Username,
		"PATH=/usr/bin:/bin", "LC_ALL=C",
		"XDG_CONFIG_HOME=" + filepath.Join(identity.HomeDir, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(identity.HomeDir, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(identity.HomeDir, ".cache"),
		"XDG_RUNTIME_DIR=" + runtime, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtime + "/bus",
	}
	if identity.Username == "brine" {
		if identity.HomeDir != "/home/brine" || runnerstorage.CheckLocal() != nil {
			return nil, "", &Error{Kind: Failed}
		}
		env = append(env, runnerstorage.Environment)
	}
	return append(env, overrides...), identity.HomeDir, nil
}

type commandOutput struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
}

func (b *commandOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	remaining := CommandOutputLimit - len(b.data)
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	b.data = append(b.data, p...)
	return n, nil
}
func (b *commandOutput) snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data), b.truncated
}

// Session supplies the non-login runner environment. It does not switch users.
// The dispatcher must already run under the enrolled runner account.
type Session struct {
	executor Executor
	dir      string
	env      []string
	timeout  time.Duration
}

func NewSession(executor Executor, uid uint32, dir string, timeout time.Duration) (Session, error) {
	if executor == nil || !filepath.IsAbs(dir) || timeout <= 0 {
		return Session{}, &Error{Kind: Invalid}
	}
	runtime := "/run/user/" + strconv.FormatUint(uint64(uid), 10)
	return Session{executor: executor, dir: dir, env: []string{"XDG_RUNTIME_DIR=" + runtime, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtime + "/bus", "LC_ALL=C"}, timeout: timeout}, nil
}

func (s Session) WithTimeout(timeout time.Duration) (Session, error) {
	if s.executor == nil || timeout <= 0 {
		return Session{}, &Error{Kind: Invalid}
	}
	s.timeout = timeout
	return s, nil
}

func (s Session) Execute(ctx context.Context, path string, args []string, stdin []byte, mutation bool) (Result, error) {
	if s.executor == nil {
		return Result{}, &Error{Kind: Invalid}
	}
	result, err := s.executor.Execute(ctx, Command{Path: path, Args: append([]string(nil), args...), Stdin: stdin, Env: append([]string(nil), s.env...), Dir: s.dir, Timeout: s.timeout, Mutation: mutation})
	if err != nil {
		var runtimeError *Error
		if errors.As(err, &runtimeError) {
			return result, runtimeError
		}
		kind := Failed
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			kind = Timeout
			if mutation {
				kind = UnknownOutcome
			}
		}
		return result, &Error{Kind: kind}
	}
	if result.Truncated {
		kind := Failed
		if mutation {
			kind = UnknownOutcome
		}
		return result, &Error{Kind: kind}
	}
	return result, nil
}
