//go:build linux

package hostupgrade

import (
	"context"
	"errors"
	"os"

	"github.com/ShaulLavo/brine/internal/result"
)

// Upgrade is `brine host upgrade`: the staged binary, run as root, upgrades
// the host to itself. source is its own clean source identity.
func Upgrade(ctx context.Context, build, source string, fromRelease bool) (Outcome, error) {
	if os.Geteuid() != 0 {
		return Outcome{}, result.New(result.PolicyRefused, errors.New("host upgrade runs as root"))
	}
	paths := ProductionPaths()
	self, err := os.Executable()
	if err != nil || !paths.IsStaged(self) {
		return Outcome{}, result.UpgradeError(result.UpgradeRefused, errors.Join(errors.New("host upgrade runs only from the staged binary"), err), result.UpgradeDiagnostics{Step: StepStage})
	}
	engine := Engine{Paths: paths, Host: SystemHost{}}
	return engine.Run(ctx, Request{Staged: self, Build: build, Source: source, FromRelease: fromRelease})
}
