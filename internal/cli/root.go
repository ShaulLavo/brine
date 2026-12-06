// Package cli presents Brine operations through Cobra and structured responses.
package cli

import (
	"context"
	"io"
	"runtime/debug"

	tea "charm.land/bubbletea/v2"
	"github.com/ShaulLavo/brine/internal/buildimage"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/transport"
	"github.com/spf13/cobra"
)

const Version = "0.1.78"

// Dependencies supplies the process resources and services used by commands.
// Callers provide every field. Execute owns presentation; callers own exit status.
type Dependencies struct {
	Context                context.Context
	Stdin                  io.Reader // Borrowed exclusively during secret reads; see readSecretInput.
	Stdout                 io.Writer
	Stderr                 io.Writer
	Version                string
	BuildSettings          []debug.BuildSetting // Optional; nil claims no source revision.
	LookPath               func(string) (string, error)
	TransportLookPath      func(string) (string, error) // Optional; nil uses localexec.LookPath.
	RunTUI                 func(context.Context, tea.Model, io.Reader, io.Writer) (tea.Model, error)
	DoctorRunner           localexec.Runner // Optional; nil uses bounded local execution.
	HostServerFactory      dispatch.Factory
	HostPlanner            dispatch.Planner
	HostInventory          dispatch.Inventory
	HostUID                func() int // Optional; nil reads the effective process UID.
	OriginalCommandLength  int
	HostJobs               dispatch.JobOperations
	HostAuthorization      dispatch.Authorization
	HostReconciler         dispatch.ReconcileOperations
	HostOperationRunner    OperationRunner
	OperationClient        OperationClient
	LoadOperationTarget    func(string, string) (transport.Target, error)
	PermissionClient       PermissionClient
	RegistryLoginClient    RegistryLoginClient
	HostLogs               dispatch.LogReader
	LogsClient             LogsClient
	HostApps               dispatch.AppOperations
	HostDiagnose           dispatch.DiagnosticReader
	HostReadiness          dispatch.ReadinessReader
	HostConfig             dispatch.ConfigurationOperations
	HostSecrets            dispatch.SecretOperations
	HostInitializeStore    func(context.Context, bool) error
	HostInspectStore       func(context.Context) (*store.BootstrapProof, error)
	HostUndoStore          func(context.Context, store.BootstrapProof) error
	HostUpgrade            func(ctx context.Context, build, source string, fromRelease bool) (hostupgrade.Outcome, error)
	HostStageUpgradeStore  func(context.Context) error
	UpgradeClient          UpgradeClient
	HostWriterAttempt      func(context.Context, string) error
	HostBackupCredentials  dispatch.BackupCredentialOperations
	HostArchiveMaintenance ArchiveMaintenanceOperations
	HostArchiveCredentials ArchiveCredentialOperations
	HostDataInitialization dispatch.DataInitializationOperations
	HostPermits            replication.LaunchReader
	HostRestoreTests       dispatch.RestoreTestOperations
	ImageBuilder           ImageBuilder // Optional; nil uses buildimage.Builder with localexec.
}

// ImageBuilder resolves a [build] declaration into a digest-pinned image reference.
type ImageBuilder interface {
	Resolve(context.Context, buildimage.Request) (buildimage.Result, error)
}

// NewRootCommand builds an independent command tree without executing it.
// Use Execute for the complete response contract, including parser failures.
func NewRootCommand(deps Dependencies) *cobra.Command {
	var jsonOutput bool
	var modes machineModes
	var noInput bool

	root := &cobra.Command{
		Use:           "brine",
		Short:         "Agent-first self-hosted deployments",
		Long:          "Deploy stateless and persistent apps to enrolled Linux servers through Podman, Quadlet/systemd and Caddy. Start with brine deploy brine.toml --target NAME --yes: it reviews, applies with its own saved idempotency key and waits for the outcome, and the same command resumes after a dropped connection. plan, apply and status are the lower-level steps for tooling. Acceptance is not completion; poll the operation ID. Diagnose and reconcile uncertain outcomes before retrying. Persistent apps use declared databases and immutable replica bindings. Restore tests verify remote recoverability without changing live data. The Charm TUI browses targets, apps, operations and bounded logs, reviews stateless HTTP releases with --spec, resumes operations with --operation, and confirms lifecycle or previous known-good rollback plans.",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if modes.json && modes.jsonl {
				return result.New(result.InvalidUsage, nil)
			}
			jsonOutput = modes.enabled()
			return cmd.Context().Err()
		},
	}
	root.SetFlagErrorFunc(usageError)
	root.SetContext(deps.Context)
	root.SetIn(deps.Stdin)
	root.SetOut(humanOutput(deps.Stdout))
	root.SetErr(deps.Stderr)
	root.PersistentFlags().BoolVar(&modes.json, "json", false, "Machine-readable JSON output")
	root.PersistentFlags().BoolVar(&modes.jsonl, "jsonl", false, "Machine-readable JSON event stream")
	root.PersistentFlags().BoolVar(&noInput, "no-input", false, "Never request interactive input")
	archiveCommand := &cobra.Command{Use: "archive", Short: "Inspect retained data archives and renew archive credentials"}
	archiveCommand.AddCommand(newSQLiteRetireCmd(deps, &modes), newPublicArchiveStatusCmd(deps, &modes), newPublicArchiveCredentialsCmd(deps, &modes))
	root.AddCommand(archiveCommand)
	root.AddCommand(newHostCmd(deps), newBackupCmd(deps, &modes), newRestoreCmd(deps, &modes), newDataCmd(deps, &modes))
	root.AddCommand(newConfigCmd(deps, &modes), newSecretCmd(deps, &modes), newLifecycleCmd(deps, &modes, "restart", plan.RestartApp), newLifecycleCmd(deps, &modes, "stop", plan.StopApp), newLifecycleCmd(deps, &modes, "start", plan.StartApp), newLifecycleCmd(deps, &modes, "remove", plan.RemoveApp))
	root.AddCommand(newReconcileCmd(&jsonOutput, deps))
	root.AddCommand(newResolveCmd(&jsonOutput, deps))
	root.AddCommand(newLogsCmd(deps, &modes))
	root.AddCommand(newDiagnoseCmd(deps, &modes))
	root.AddCommand(newEnrollCmd(deps, &noInput, &modes))
	root.AddCommand(newPermissionsCmd(deps, &modes), newRegistryLoginCmd(deps, &modes), newUpgradeCmd(deps, &modes))
	root.AddCommand(newDoctorCmd(deps, &modes))
	root.AddCommand(newVersionCmd(&jsonOutput, deps.Version, deps))
	root.AddCommand(newApplyCmd(&jsonOutput, deps), newOperationStatusCmd(&jsonOutput, &modes, deps), newRollbackCmd(deps, &modes))
	root.AddCommand(newValidateCmd(&jsonOutput))
	root.AddCommand(newPlanCmd(&jsonOutput, deps.Version, deps), newDeployCmd(deps, &modes, &noInput))
	root.AddCommand(newTUICmd(&jsonOutput, &noInput, deps))
	root.AddCommand(newInitCmd(deps, &modes, &noInput))
	for _, cmd := range root.Commands() {
		if cmd.Args == nil {
			cmd.Args = cobra.NoArgs
		}
	}
	root.SetHelpCommand(&cobra.Command{
		Use:   "help [command]",
		Short: "Help about any command",
		RunE: func(cmd *cobra.Command, args []string) error {
			target, remaining, err := cmd.Root().Find(args)
			if err != nil || len(remaining) != 0 {
				return result.New(result.InvalidUsage, err)
			}
			target.InitDefaultHelpFlag()
			return target.Help()
		},
	})
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	wrapArgumentValidators(root)
	return root
}

func wrapArgumentValidators(cmd *cobra.Command) {
	if validate := cmd.Args; validate != nil {
		cmd.Args = func(cmd *cobra.Command, args []string) error {
			if err := validate(cmd, args); err != nil {
				return result.New(result.InvalidUsage, err)
			}
			return nil
		}
	}
	for _, child := range cmd.Commands() {
		wrapArgumentValidators(child)
	}
}
