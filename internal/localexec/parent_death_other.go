//go:build !linux

package localexec

import "os/exec"

// configureParentDeath has no kernel equivalent outside Linux; owned processes
// there rely on the caller's signal-driven cleanup.
func configureParentDeath(*exec.Cmd) {}
