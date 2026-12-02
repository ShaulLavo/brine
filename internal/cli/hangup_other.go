//go:build !unix

package cli

// closeOnHangup has no SIGHUP to observe outside Unix.
func closeOnHangup(func() error) (stop func()) { return func() {} }
