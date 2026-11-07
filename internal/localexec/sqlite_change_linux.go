//go:build linux

package localexec

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func (c SQLiteChangeCapabilities) files() []*os.File {
	return []*os.File{c.Input, c.Output, c.Candidate, c.Journal, c.SHM}
}
func (c SQLiteChangeCapabilities) validate() error {
	seen := map[uint64]bool{}
	var device uint64
	for i, file := range c.files() {
		if file == nil {
			return &Error{Kind: Invalid}
		}
		var stat unix.Stat_t
		flags, err := unix.FcntlInt(file.Fd(), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY || unix.Fstat(int(file.Fd()), &stat) != nil {
			return &Error{Kind: Invalid}
		}
		kind := uint32(unix.S_IFREG)
		if i < 2 {
			kind = unix.S_IFDIR
		}
		if stat.Mode&unix.S_IFMT != kind || seen[stat.Ino] || i > 0 && uint64(stat.Dev) != device {
			return &Error{Kind: Invalid}
		}
		device = uint64(stat.Dev)
		seen[stat.Ino] = true
	}
	return nil
}

// SQLiteChangeHelper runs only this executable's fixed private helper. Run and
// group cleanup wait for child and pipe closure before returning any result.
func SQLiteChangeHelper(ctx context.Context, c SQLiteChangeCapabilities, input []byte) (SQLiteChangeProcessResult, error) {
	if len(input) == 0 || len(input) > SQLiteChangeHelperInputLimit || c.validate() != nil {
		return SQLiteChangeProcessResult{}, &Error{Kind: Invalid}
	}
	executable, err := os.Executable()
	if err != nil {
		return SQLiteChangeProcessResult{}, &Error{Kind: NotFound, cause: err}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, executable, SQLiteChangeHelperArgument) //nolint:gosec // This executable and one fixed internal argv value only.
	command.Dir = "/"
	command.Env = []string{}
	command.Stdin = bytes.NewReader(input)
	command.ExtraFiles = c.files()
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	command.WaitDelay = 5 * time.Second
	output := &boundedOutput{limit: 8192}
	command.Stdout = output
	command.Stderr = io.Discard
	if err = command.Start(); err != nil {
		if ctx.Err() != nil {
			return SQLiteChangeProcessResult{Capture: output.snapshot()}, &Error{Kind: Timeout, cause: ctx.Err()}
		}
		return SQLiteChangeProcessResult{Capture: output.snapshot()}, &Error{Kind: Failed, cause: err}
	}
	err = command.Wait()
	cleanupProcessGroup(command)
	captured := SQLiteChangeProcessResult{Capture: output.snapshot(), Started: true, Drained: command.ProcessState != nil}
	if ctx.Err() != nil {
		return captured, &Error{Kind: Timeout, cause: ctx.Err()}
	}
	if err != nil {
		return captured, &Error{Kind: Failed, cause: err}
	}
	if captured.Overflow {
		return captured, &Error{Kind: Invalid}
	}
	return captured, nil
}
