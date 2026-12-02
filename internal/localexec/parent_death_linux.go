package localexec

import (
	"os/exec"
	"syscall"
)

// configureParentDeath asks the kernel to send SIGTERM to a long-lived owned
// process when brine dies without running its cleanup, as on SIGKILL or an OOM
// kill. The process runs in its own group, so terminal signals never reach it.
// The signal follows the forking OS thread; Go only retires a thread when a
// goroutine exits while locked to it, and no process starter locks its thread.
func configureParentDeath(cmd *exec.Cmd) {
	cmd.SysProcAttr.Pdeathsig = syscall.SIGTERM
}
