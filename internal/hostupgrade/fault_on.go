//go:build upgradefault

package hostupgrade

// verifyFault makes every verify fail, so the smoke test can roll back to a
// real older build. Only builds tagged upgradefault set it.
const verifyFault = true
