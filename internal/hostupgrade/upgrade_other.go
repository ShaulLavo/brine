//go:build !linux

package hostupgrade

import (
	"context"

	"github.com/ShaulLavo/brine/internal/result"
)

// Upgrade runs only on an enrolled Linux host.
func Upgrade(context.Context, string, string, bool) (Outcome, error) {
	return Outcome{}, result.New(result.DependencyMissing, nil)
}
