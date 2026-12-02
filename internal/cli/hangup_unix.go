//go:build unix

package cli

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// closeOnHangup returns closeFn as an idempotent teardown that a terminal
// hangup also runs. After a hangup closes, SIGHUP ends the process with its
// default action, as it would without this handler. A ControlMaster runs in
// its own process group, so without it a closed terminal would leave the
// master connected. An inherited SIG_IGN (nohup) is kept.
func closeOnHangup(closeFn func() error) (closeNow func() error) {
	closeOnce := sync.OnceValue(closeFn)
	if signal.Ignored(syscall.SIGHUP) {
		return closeOnce
	}
	hangup := make(chan os.Signal, 1)
	done := make(chan struct{})
	finished := make(chan struct{})
	signal.Notify(hangup, syscall.SIGHUP)
	go func() {
		defer close(finished)
		select {
		case <-hangup:
			endByHangup(closeOnce)
		case <-done:
		}
	}()
	stop := sync.OnceFunc(func() {
		close(done)
		<-finished
		signal.Stop(hangup)
		// A hangup that arrived after the watcher stopped is still queued.
		select {
		case <-hangup:
			endByHangup(closeOnce)
		default:
		}
	})
	return func() error {
		// The handler stays installed while closing, so a hangup during Close
		// waits for it to finish instead of killing the process mid-cleanup.
		err := closeOnce()
		stop()
		return err
	}
}

// endByHangup never returns: the runtime delivers the re-raised SIGHUP on
// another thread, and returning would let the caller exit successfully first.
// The os/signal receiver started by Notify keeps the runtime from reporting
// this block as a deadlock.
func endByHangup(closeOnce func() error) {
	_ = closeOnce()
	signal.Reset(syscall.SIGHUP)
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
	select {}
}
