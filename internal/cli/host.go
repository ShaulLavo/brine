package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/spf13/cobra"
)

func newHostCmd(deps Dependencies) *cobra.Command {
	host := &cobra.Command{Use: "host", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return result.New(result.InvalidUsage, nil)
	}}
	serve := &cobra.Command{Use: "serve", Hidden: true, DisableFlagParsing: true, RunE: func(_ *cobra.Command, _ []string) error { return executeHostServe(deps) }}
	host.AddCommand(serve, newHostEnrollmentCmd(deps), newHostRunOpCmd(deps), newHostReconcileCmd(deps))
	host.AddCommand(newHostPermitCommands(deps)...)
	host.AddCommand(newHostInitStoreCmd(deps), newHostUpgradeCmd(deps), newHostUpgradeStoreCmd(deps))
	host.AddCommand(newHostPermissionsCmd(deps), newHostRegistryLoginCmd(deps), newHostUDPGrantCheckCmd())
	host.AddCommand(newArchiveStatusCmd(deps), newArchiveCredentialsCmd(deps))
	return host
}

func executeHostServe(deps Dependencies) error {
	return executeHostServeFinalized(deps, nil)
}

func executeHostServeFinalized(deps Dependencies, finalize func(error) error) error {
	fmt.Fprintf(deps.Stderr, "ssh_original_command_length=%d\n", deps.OriginalCommandLength)
	uid := deps.HostUID
	if uid == nil {
		uid = os.Geteuid
	}
	var envelope result.Envelope
	var err error
	if uid() == 0 {
		err = result.New(result.DispatchRootRefused, nil)
		envelope = result.Failure("brine host serve", err)
	} else {
		ctx := deps.Context
		collector := deps.HostInventory
		if collector == nil {
			collector = fallbackHostInventory(uid())
		}

		server := dispatch.NewServer(deps.Version, collector).WithJobs(deps.HostJobs, deps.HostAuthorization)
		server.Factory = deps.HostServerFactory
		server.Identity = hostPingIdentity(deps)
		server.Binding = &dispatch.Binding{Source: buildsource.FromSettings(deps.Version, deps.BuildSettings).Source}
		server.Reconciler = deps.HostReconciler
		server.Planner = deps.HostPlanner
		server.Apps = deps.HostApps
		server.Config = deps.HostConfig
		server.Secrets = deps.HostSecrets
		server.BackupCredentials = deps.HostBackupCredentials
		server.DataInitialization = deps.HostDataInitialization
		server.RestoreTests = deps.HostRestoreTests
		if deps.HostLogs != nil {
			server.Logs = deps.HostLogs
		}
		server.Readiness = deps.HostReadiness
		server.Diagnose = deps.HostDiagnose
		if server.Diagnose == nil {
			reader := diagnose.Reader{Inventory: collector, Logs: deps.HostLogs, Runner: localexec.ExecRunner{}, FS: inventory.HostFS{}}
			server.Diagnose = reader
		}
		envelope, err = server.Handle(ctx, deps.Stdin)
	}
	if finalize != nil {
		err = finalize(err)
		if err != nil {
			envelope = result.Failure(envelope.Command, err)
		}
	}
	if writeErr := json.NewEncoder(deps.Stdout).Encode(envelope); writeErr != nil {
		return result.New(result.InternalError, writeErr)
	}
	return err
}

// HostServeRequested resolves the command before interpreting machine flags.
// Setup and execution share this predicate so leading global flags cannot select
// a dispatcher path that missed the process safeguards.
func HostServeRequested(args []string) bool {
	root := NewRootCommand(Dependencies{Context: context.Background()})
	command, _, err := root.Find(args)
	return err == nil && command != nil && command.CommandPath() == "brine host serve"
}

func HostRuntimeRequested(args []string) bool {
	root := NewRootCommand(Dependencies{Context: context.Background()})
	command, _, err := root.Find(args)
	return err == nil && command != nil && (command.CommandPath() == "brine host serve" || command.CommandPath() == "brine host run-op" || command.CommandPath() == "brine host reconcile" || archiveCommandPath(command.CommandPath()))
}

// HostStartupRequested selects only the startup service bundle, never deployment managers.
func HostStartupRequested(args []string) bool {
	root := NewRootCommand(Dependencies{Context: context.Background()})
	command, _, err := root.Find(args)
	if err != nil || command == nil {
		return false
	}
	switch command.CommandPath() {
	case "brine host writer-permit", "brine host writer-attempt", "brine host replica-permit", "brine host replica-exec":
		return true
	default:
		return false
	}
}

func fallbackHostInventory(uid int) dispatch.Inventory {
	identity, err := user.LookupId(fmt.Sprint(uid))
	if err != nil || identity.Username != "brine" {
		return nil
	}
	key, err := os.ReadFile("/etc/ssh/brine/inventory-key")
	if err != nil || len(key) != 32 {
		return nil
	}
	return inventory.Collector{FS: inventory.HostFS{}, Runner: localexec.ExecRunner{}, IdentityKey: key}
}

// hostPingIdentity reports this binary's source and executable hash in ping.
func hostPingIdentity(deps Dependencies) dispatch.PingIdentity {
	return func() (*string, *string) {
		source := buildsource.FromSettings(deps.Version, deps.BuildSettings).Source
		build, err := buildsource.ExecutableSHA256()
		if err != nil {
			return source, nil
		}
		return source, &build
	}
}
