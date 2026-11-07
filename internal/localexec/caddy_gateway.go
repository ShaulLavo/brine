package localexec

import (
	"context"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/ShaulLavo/brine/internal/caddy"
)

type gatewayValidationExecutor interface {
	validateCaddyGateway(context.Context, caddy.GatewayValidation, string, time.Duration) error
}

// ValidateGateway accepts only the capability issued by Caddy's semantic check.
// It cannot select a command, environment value, service action or credential.
func (s Session) ValidateGateway(ctx context.Context, validation caddy.GatewayValidation) error {
	executor, ok := s.executor.(gatewayValidationExecutor)
	if !ok || s.timeout <= 0 || !filepath.IsAbs(s.dir) {
		return &Error{Kind: Invalid}
	}
	return executor.validateCaddyGateway(ctx, validation, s.dir, s.timeout)
}

func (ExecRunner) validateCaddyGateway(ctx context.Context, validation caddy.GatewayValidation, dir string, timeout time.Duration) error {
	if !filepath.IsAbs(validation.Candidate()) || filepath.Clean(validation.Candidate()) != validation.Candidate() {
		return &Error{Kind: Invalid}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	path, err := LookPath("caddy")
	if err != nil {
		return err
	}
	process, err := gatewayValidationCommand(ctx, validation, path, dir)
	if err != nil {
		return err
	}
	return process.run(ctx)
}

func (process gatewayValidationProcess) run(ctx context.Context) error {
	err := runCapturedCommand(process.command)
	if ctx.Err() != nil {
		return &Error{Kind: Timeout, cause: ctx.Err()}
	}
	if err != nil {
		return &Error{Kind: Failed}
	}
	if process.stdout.snapshot().Overflow || process.stderr.snapshot().Overflow {
		return &Error{Kind: Failed}
	}
	return nil
}

type gatewayValidationProcess struct {
	command        *exec.Cmd
	stdout, stderr *boundedOutput
}

func gatewayValidationCommand(ctx context.Context, validation caddy.GatewayValidation, path, dir string) (gatewayValidationProcess, error) {
	env, _, err := commandEnvironment(nil, false)
	if err != nil {
		return gatewayValidationProcess{}, err
	}
	// #nosec G204 G702 -- Production resolves only fixed caddy; the capability binds the config and argv.
	command := exec.CommandContext(ctx, path, "validate", "--adapter", "caddyfile", "--config", validation.Candidate())
	env = append(env, validation.Environment()...)
	command.Env = env
	command.Dir = dir
	stdout, stderr := &boundedOutput{limit: CommandOutputLimit}, &boundedOutput{limit: CommandOutputLimit}
	command.Stdout, command.Stderr = stdout, stderr
	command.WaitDelay = 100 * time.Millisecond
	configureProcessGroup(command)
	return gatewayValidationProcess{command: command, stdout: stdout, stderr: stderr}, nil
}
