package localexec

import (
	"bytes"
	"context"
	"os/exec"
	"sync"
	"time"
)

// Process is an owned foreground subprocess with bounded diagnostic capture.
type Process interface {
	Done() <-chan struct{}
	Wait() error
	Stderr() []byte
	Kill() error
}

// ProcessStarter launches an owned subprocess whose lifetime is managed by the caller.
type ProcessStarter interface {
	StartProcess(context.Context, Command) (Process, error)
}

// StartProcess launches an owned subprocess in its own process group with
// controlled environment and bounded stdout/stderr capture.
func (ExecRunner) StartProcess(ctx context.Context, command Command) (Process, error) {
	if command.OutputLimit <= 0 {
		return nil, ErrOutputLimit
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	path, err := LookPath(command.Path)
	if err != nil {
		return nil, err
	}
	env, home, err := commandEnvironment(command.Env, true)
	if err != nil {
		return nil, err
	}
	if command.Dir == "" {
		command.Dir = home
	}
	return startManagedProcess(ctx, path, command, env)
}

func startManagedProcess(ctx context.Context, path string, command Command, env []string) (Process, error) {
	procCtx, cancel := context.WithCancel(ctx)
	stdout := &limitedCapture{limit: command.OutputLimit}
	stderr := &limitedCapture{limit: command.OutputLimit, tail: command.StderrTail}
	// #nosec G204 -- Separate typed argv, never a shell. Callers own executable admission.
	cmd := exec.CommandContext(procCtx, path, command.Args...)
	cmd.Env = env
	cmd.Dir = command.Dir
	cmd.Stdin = bytes.NewReader(command.Stdin)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	configureProcessGroup(cmd)
	configureParentDeath(cmd)
	cmd.WaitDelay = 100 * time.Millisecond
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	proc := &managedProcess{
		cancel: cancel,
		stderr: stderr,
		done:   make(chan struct{}),
	}
	go proc.reap(cmd)
	return proc, nil
}

type managedProcess struct {
	cancel  context.CancelFunc
	stderr  *limitedCapture
	done    chan struct{}
	mu      sync.Mutex
	waitErr error
}

func (p *managedProcess) reap(cmd *exec.Cmd) {
	err := cmd.Wait()
	cleanupProcessGroup(cmd)
	p.cancel()
	p.mu.Lock()
	p.waitErr = err
	p.mu.Unlock()
	close(p.done)
}

func (p *managedProcess) Done() <-chan struct{} {
	return p.done
}

func (p *managedProcess) Wait() error {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

func (p *managedProcess) Stderr() []byte {
	return p.stderr.snapshot()
}

func (p *managedProcess) Kill() error {
	p.cancel()
	<-p.done
	return nil
}
