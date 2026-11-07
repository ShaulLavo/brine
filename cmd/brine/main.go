package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	tea "charm.land/bubbletea/v2"
	"github.com/ShaulLavo/brine/internal/cli"
	"github.com/ShaulLavo/brine/internal/host"
	"github.com/ShaulLavo/brine/internal/result"
)

func main() {
	if host.SQLiteChangeHelperRequested(os.Args[1:]) {
		os.Clearenv()
		os.Exit(host.RunSQLiteChangeHelper(context.Background(), os.Stdin, os.Stdout))
	}
	authenticated, originalCommandLength := captureHostEnvironment(os.Args[1:], os.Getenv, os.Clearenv)
	var stdin io.Reader = os.Stdin
	if cli.HostServeRequested(os.Args[1:]) {
		input := hostInput()
		defer input.Close()
		stdin = input
	}
	// Let closed stdout pipes return EPIPE instead of terminating with SIGPIPE.
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	deps := cli.Dependencies{
		Context:               ctx,
		OriginalCommandLength: originalCommandLength,
		Stdin:                 stdin,
		Stdout:                os.Stdout,
		Stderr:                os.Stderr,
		Version:               cli.Version,
		LookPath:              exec.LookPath,
		// A nil input lets the runner use terminal stdin or the controlling terminal.
		RunTUI: func(ctx context.Context, model tea.Model, _ io.Reader, stdout io.Writer) (tea.Model, error) {
			return cli.RunTUI(ctx, model, nil, stdout)
		},
	}
	code := runWithRuntime(deps, os.Args[1:], authenticated)

	stop()
	os.Exit(code)
}

func run(deps cli.Dependencies, args []string) int {
	return result.ExitCode(cli.Execute(deps, args))
}

func runWithRuntime(deps cli.Dependencies, args []string, authenticated string) int {
	lifecycle := cli.RuntimeLifecycle{ControlMigrate: host.ControlMigrate, UDPGrantHeld: host.UDPGrantHeld, OpenPermits: func(ctx context.Context) (cli.RuntimeServices, error) {
		runtime, err := host.OpenPermits(ctx)
		if err != nil {
			return cli.RuntimeServices{}, err
		}
		return cli.RuntimeServices{Permits: runtime.Reader, Close: runtime.Close}, nil
	}, OpenWriterAttempt: func(ctx context.Context) (cli.RuntimeServices, error) {
		runtime, err := host.OpenWriterAttempt(ctx)
		if err != nil {
			return cli.RuntimeServices{}, err
		}
		return cli.RuntimeServices{WriterAttempt: runtime.WriterAttempt, Close: runtime.Close}, nil
	}, OpenEngineStartup: func(ctx context.Context) (cli.RuntimeServices, error) {
		runtime, err := host.OpenEngineStartup(ctx)
		if err != nil {
			return cli.RuntimeServices{}, err
		}
		return cli.RuntimeServices{EngineExec: runtime.EngineExec, EngineStop: runtime.EngineStop, Close: runtime.Close}, nil
	}, OpenManagedFrontendPermit: func(ctx context.Context) (cli.RuntimeServices, error) {
		runtime, err := host.OpenManagedFrontendPermit(ctx)
		if err != nil {
			return cli.RuntimeServices{}, err
		}
		return cli.RuntimeServices{ManagedFrontendPermit: runtime.Permit, Close: runtime.Close}, nil
	}}
	deps.HostEngineCopyObserve = host.RunEngineCopyObserver
	deps.HostModuleDescribe = host.RunModuleDescriptor
	deps.HostModuleDescribeProfile = host.RunModuleDescriptorProfile
	deps.HostModuleStage = host.RunModuleStage
	deps.HostEngineMountProfile = host.RunEngineMountProfile
	if cli.HostServeRequested(args) {
		factory := host.NewServerFactory(deps.Version, authenticated)
		deps.HostServerFactory = factory.Build
		lifecycle.Close = factory.Close
	} else {
		if deps.HostOperationRunner == nil {
			deps.HostOperationRunner = host.DetachedRunner{}
		}
		lifecycle.Open = hostRuntimeOpener(args, authenticated)
	}
	return result.ExitCode(cli.ExecuteWithRuntime(deps, args, lifecycle))
}

type failedInput struct{ err error }

func (f failedInput) Read([]byte) (int, error) { return 0, f.err }
func (failedInput) Close() error               { return nil }

func captureHostEnvironment(args []string, getenv func(string) string, clearenv func()) (string, int) {
	if !cli.HostServeRequested(args) {
		return "", 0
	}
	marker := getenv("BRINE_AUTHENTICATED")
	length := len(getenv("SSH_ORIGINAL_COMMAND"))
	clearenv()
	return marker, length
}

func runtimeRequesterChannel(ctx context.Context, args []string, authenticated string) string {
	if cli.HostArchiveRequested(ctx, args) || cli.HostNativeCaptureRequested(ctx, args) {
		return "deploy"
	}
	return authenticated
}

func hostRuntimeOpener(args []string, authenticated string) func(context.Context, bool) (cli.RuntimeServices, error) {
	return func(ctx context.Context, preview bool) (cli.RuntimeServices, error) {
		open := host.Open
		if preview {
			open = host.OpenPreview
		}
		// Local archive commands use the same enrolled requester as host serve.
		channel := runtimeRequesterChannel(ctx, args, authenticated)
		runtime, err := open(ctx, channel)
		if err != nil {
			return cli.RuntimeServices{}, err
		}
		return cli.RuntimeServices{NativeCapture: runtime.NativeCapture, Archives: runtime.Archives, ArchiveMaintenance: runtime.ArchiveMaintenance, ArchiveCredentials: runtime.ArchiveCredentials, Runner: runtime.Runner, Reconciler: runtime.Reconciler, Close: runtime.Close}, nil
	}
}
