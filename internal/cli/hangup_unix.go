//go:build unix

package cli

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// closeOnHangup runs closeFn when the terminal hangs up, then lets SIGHUP end
// the process with its default action, as it would without this handler. A
// ControlMaster runs in its own process group, so without it a closed terminal
// would leave the master connected. An inherited SIG_IGN (nohup) is kept.
func closeOnHangup(closeFn func() error) (stop func()) {
	if signal.Ignored(syscall.SIGHUP) {
		return func() {}
	}
	hangup := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(hangup, syscall.SIGHUP)
	go func() {
		select {
		case <-hangup:
			_ = closeFn()
			signal.Reset(syscall.SIGHUP)
			_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
		case <-done:
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			signal.Stop(hangup)
			close(done)
		})
	}
}
