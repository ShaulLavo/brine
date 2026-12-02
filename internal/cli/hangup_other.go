//go:build !unix

package cli

// closeOnHangup has no SIGHUP to observe outside Unix.
func closeOnHangup(closeFn func() error) (closeNow func() error) { return closeFn }
