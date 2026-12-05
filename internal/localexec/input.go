package localexec

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"sync"
	"time"
)

var ErrOutputLimit = errors.New("subprocess output exceeded limit")

type Output struct{ Stdout, Stderr []byte }
type InputRunner interface {
	RunInput(context.Context, Command) (Output, error)
}

// RunInput never inherits environment and keeps stdout separate from diagnostics.
func (ExecRunner) RunInput(ctx context.Context, command Command) (Output, error) {
	if command.OutputLimit <= 0 {
		return Output{}, ErrOutputLimit
	}
	path, err := LookPath(command.Path)
	if err != nil {
		return Output{}, err
	}
	env, home, err := commandEnvironment(command.Env, true)
	if err != nil {
		return Output{}, err
	}
	if command.Dir == "" {
		command.Dir = home
	}
	return runInputCommand(ctx, path, command, env)
}

func runInputCommand(ctx context.Context, path string, command Command, env []string) (Output, error) {
	stdout := &limitedCapture{limit: command.OutputLimit}
	stderr := &limitedCapture{limit: command.OutputLimit, tail: command.StderrTail}
	cmd := exec.CommandContext(ctx, path, command.Args...)
	cmd.Env = env
	cmd.Dir = command.Dir
	cmd.Stdin = bytes.NewReader(command.Stdin)
	cmd.ExtraFiles = command.ExtraFiles
	cmd.Stdout, cmd.Stderr = stdout, stderr
	configureProcessGroup(cmd)
	cmd.WaitDelay = 100 * time.Millisecond
	err := runCapturedCommand(cmd)
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if stdout.overflow || stderr.overflow {
		err = ErrOutputLimit
	}
	return Output{stdout.data, stderr.data}, err
}

type limitedCapture struct {
	mu       sync.Mutex
	data     []byte
	limit    int
	overflow bool
	tail     bool
}

func (b *limitedCapture) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.tail {
		b.overflow = b.overflow || len(b.data)+n > b.limit
		if n >= b.limit {
			b.data = append(b.data[:0], p[n-b.limit:]...)
		} else {
			if excess := len(b.data) + n - b.limit; excess > 0 {
				b.data = b.data[excess:]
			}
			b.data = append(b.data, p...)
		}
		return n, nil
	}
	remaining := b.limit - len(b.data)
	if len(p) > remaining {
		b.overflow = true
		p = p[:remaining]
	}
	b.data = append(b.data, p...)
	return n, nil
}

func (b *limitedCapture) snapshot() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.data)
}
