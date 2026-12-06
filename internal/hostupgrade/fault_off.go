//go:build !upgradefault

package hostupgrade

// verifyFault is set only in builds tagged upgradefault, which the smoke test
// uses to drive a rollback through a real host. Release builds never set it.
const verifyFault = false
