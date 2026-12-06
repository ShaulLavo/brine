package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/enroll"
	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
	"github.com/spf13/cobra"
)

// UpgradeClient runs a host upgrade, or the installed build's own reconcile,
// over the operator's admin SSH.
type UpgradeClient interface {
	Upgrade(ctx context.Context, target transport.Target, configDir, admin, hostBinary string) (hostupgrade.Outcome, error)
	ReconcileInstalled(ctx context.Context, target transport.Target, configDir, admin string) (json.RawMessage, error)
}

// UpgradeResult is what brine upgrade reports.
type UpgradeResult struct {
	Target  string `json:"target"`
	Source  string `json:"source"`
	Build   string `json:"build"`
	Changed bool   `json:"changed"`
}

// InstalledReconcileResult is what brine upgrade --reconcile reports: the
// installed build's own reconcile report, passed through unchanged.
type InstalledReconcileResult struct {
	Target string          `json:"target"`
	Report json.RawMessage `json:"report"`
}

func newUpgradeCmd(deps Dependencies, modes *machineModes) *cobra.Command {
	var flags operationFlags
	var admin, hostBinary string
	var reconcileInstalled bool
	cmd := &cobra.Command{
		Use:   "upgrade --target NAME --admin DEST [--host-binary PATH]",
		Short: "Upgrade an enrolled host's Brine binary and control store in place",
		Long:  "Upload a host binary over the operator's admin SSH and run its upgrade as root. By default the binary is this client's own release for the host's architecture, downloaded with the GitHub CLI and checked against its build provenance, SHA256SUMS and receipt. The host drains admission, migrates a copy of the control store, swaps the binary and store together, verifies them through the restricted dispatcher, and rolls both back on failure. Apps keep running. Rerun the same command after an error, a lost connection or a reboot; it finishes or rolls back the recorded upgrade.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if reconcileInstalled {
				return runInstalledReconcile(cmd, deps, modes, flags, admin, hostBinary)
			}
			upgraded, err := runUpgrade(cmd.Context(), deps, flags, admin, hostBinary)
			if err != nil {
				return err
			}
			if modes.enabled() {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), upgraded))
			}
			verb := "now runs"
			if !upgraded.Changed {
				verb = "already runs"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s (build %s).\n", upgraded.Target, verb, upgraded.Source, upgraded.Build)
			return err
		},
	}
	flags.register(cmd)
	cmd.Flags().StringVar(&admin, "admin", "", "Operator admin SSH destination; never the restricted deploy credential")
	cmd.Flags().StringVar(&hostBinary, "host-binary", "", "Local Linux host binary built from a clean checkout, instead of this client's release")
	cmd.Flags().BoolVar(&reconcileInstalled, "reconcile", false, "Run the installed host build's own reconcile instead of upgrading, to settle the operations a refused upgrade names")
	return cmd
}

// runInstalledReconcile settles unfinished operations through the build the
// host runs, which a client of another build cannot reach through dispatch.
func runInstalledReconcile(cmd *cobra.Command, deps Dependencies, modes *machineModes, flags operationFlags, admin, hostBinary string) error {
	if !flags.validSelection() || admin == "" || hostBinary != "" {
		return result.New(result.InvalidUsage, nil)
	}
	target, err := flags.loadTarget(deps)
	if err != nil {
		return err
	}
	dir, err := flags.targetsDir()
	if err != nil {
		return err
	}
	report, err := upgradeClient(deps).ReconcileInstalled(cmd.Context(), target, dir, admin)
	if err != nil {
		return err
	}
	if modes.enabled() {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), InstalledReconcileResult{Target: target.Name, Report: report}))
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s reconciled with its installed build; run brine upgrade again.\n", target.Name)
	return err
}

func upgradeClient(deps Dependencies) UpgradeClient {
	if deps.UpgradeClient == nil {
		return enroll.UpgradeClient{Release: buildsource.FromSettings(deps.Version, deps.BuildSettings)}
	}
	return deps.UpgradeClient
}

func runUpgrade(ctx context.Context, deps Dependencies, flags operationFlags, admin, hostBinary string) (UpgradeResult, error) {
	if !flags.validSelection() || admin == "" {
		return UpgradeResult{}, result.New(result.InvalidUsage, nil)
	}
	target, err := flags.loadTarget(deps)
	if err != nil {
		return UpgradeResult{}, err
	}
	dir, err := flags.targetsDir()
	if err != nil {
		return UpgradeResult{}, err
	}
	outcome, err := upgradeClient(deps).Upgrade(ctx, target, dir, admin, hostBinary)
	if err != nil {
		return UpgradeResult{}, withRecoveryCommands(err, flags, admin, hostBinary)
	}
	if err := confirmRestrictedLogin(ctx, deps, dir, target, outcome); err != nil {
		return UpgradeResult{}, err
	}
	return UpgradeResult{Target: target.Name, Source: outcome.Source, Build: outcome.Build, Changed: outcome.Changed}, nil
}

// withRecoveryCommands adds the commands that get a stopped upgrade going
// again, keeping the operator's target selection. A failed release download,
// or a release refusal because the installed version is unknown or matches a
// different build source, offers --host-binary. Unsettled operations are
// settled through the installed build's own reconcile over admin SSH, since
// the host still runs it and a client of another build cannot reach it through
// dispatch, and then the upgrade is retried.
func withRecoveryCommands(err error, flags operationFlags, admin, hostBinary string) error {
	var domain *result.Error
	if !errors.As(err, &domain) {
		return err
	}
	details, ok := domain.Details().(*result.UpgradeDiagnostics)
	if !ok {
		return err
	}
	withCommands := *details
	switch {
	case needsHostBinaryRemedy(details):
		withCommands.Commands = []string{flags.command("upgrade", "--admin", admin, "--host-binary", "PATH")}
	case len(details.Operations) != 0:
		retry := []string{"upgrade", "--admin", admin}
		if hostBinary != "" {
			retry = append(retry, "--host-binary", hostBinary)
		}
		withCommands.Commands = []string{flags.command("upgrade", "--admin", admin, "--reconcile"), flags.command(retry...)}
	default:
		return err
	}
	return result.UpgradeError(domain.Code(), errors.Unwrap(err), withCommands)
}

func needsHostBinaryRemedy(details *result.UpgradeDiagnostics) bool {
	return details.Step == hostupgrade.StepRelease ||
		details.Reason == hostupgrade.ReasonSameVersionSourceMismatch ||
		details.Reason == hostupgrade.ReasonInstalledVersionUnknown
}

// confirmRestrictedLogin pings through the real deploy key, as every later
// command will, and checks it reaches the upgraded binary.
func confirmRestrictedLogin(ctx context.Context, deps Dependencies, dir string, target transport.Target, outcome hostupgrade.Outcome) error {
	client := operationClientFor(deps, "", filepath.Join(dir, "pins"))
	envelope, err := client.Call(ctx, target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "ping", RequestID: "upgrade-login", Args: json.RawMessage(`{}`)})
	unverified := func(cause error) error {
		return result.UpgradeError(result.UpgradeUnverified, cause, result.UpgradeDiagnostics{Step: hostupgrade.StepFollowUp})
	}
	if err != nil {
		return unverified(err)
	}
	ping, ok := envelope.Data.(dispatch.PingData)
	if !ok || ping.Source == nil || *ping.Source != outcome.Source || ping.Build == nil || *ping.Build != outcome.Build {
		return unverified(errors.New("restricted login reached another build"))
	}
	return nil
}

var hostBuild = regexp.MustCompile(`^[0-9a-f]{64}$`)

func newHostUpgradeCmd(deps Dependencies) *cobra.Command {
	var build string
	var fromRelease bool
	cmd := &cobra.Command{Use: "upgrade", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if deps.HostUpgrade == nil || !hostBuild.MatchString(build) {
			return result.New(result.InvalidUsage, nil)
		}
		source := buildsource.FromSettings(deps.Version, deps.BuildSettings).Source
		if source == nil {
			return result.UpgradeError(result.UpgradeRefused, errors.New("the staged binary claims no clean source"), result.UpgradeDiagnostics{Step: hostupgrade.StepStage})
		}
		outcome, err := deps.HostUpgrade(cmd.Context(), build, *source, fromRelease)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), outcome))
	}}
	cmd.Flags().StringVar(&build, "sha256", "", "Expected SHA-256 of this staged binary")
	cmd.Flags().BoolVar(&fromRelease, "from-release", false, "Staged binary was downloaded from a tagged release")
	return cmd
}
