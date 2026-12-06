//go:build linux

package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"strconv"
	"strings"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
)

type restoreSubmitter struct{ jobs jobs.Service }

func (s restoreSubmitter) Test(ctx context.Context, input dispatch.RestoreTestArgs) (jobs.Accepted, error) {
	if !input.Valid() {
		return jobs.Accepted{}, result.New(result.InvalidUsage, nil)
	}
	key, err := data.NewID()
	if err != nil {
		return jobs.Accepted{}, err
	}
	return s.jobs.SubmitRestoreTest(ctx, input, key)
}

// This composition opens only protected control metadata and the job launcher.
// It never opens mutation runtime, live inventory, policy or a host mutation lock.
func openMetadataJobs(ctx context.Context, dir string, admission bool) (jobs.Service, *gatedStore, error) {
	identity, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil || identity.Username != "brine" || identity.HomeDir != "/home/brine" || os.Geteuid() == 0 {
		return jobs.Service{}, nil, result.New(result.DispatchOperationRefused, nil)
	}
	uid, err := strconv.ParseUint(identity.Uid, 10, 32)
	if err != nil {
		return jobs.Service{}, nil, err
	}
	requester := ""
	if admission {
		raw, err := trustedRead(ctx, RequesterPath, 256)
		if err != nil {
			return jobs.Service{}, nil, err
		}
		requester = strings.TrimSpace(string(raw))
		if !regexpRequester(requester) {
			return jobs.Service{}, nil, result.New(result.DispatchOperationRefused, nil)
		}
	}
	session, err := localexec.NewSession(localexec.ExecRunner{}, uint32(uid), identity.HomeDir, systemd.LaunchProbeTimeout)
	if err != nil {
		return jobs.Service{}, nil, err
	}
	state, err := openState(ctx, dir, stateMutating)
	if err != nil {
		return jobs.Service{}, nil, err
	}
	return jobs.Service{Store: state.Store, Launcher: systemd.NewJobLauncher(session, uint32(uid)), Requester: requester}, state, nil
}

func restoreTaskHandler(state *store.Store, dir string) jobs.TaskHandler {
	return restoreTaskHandlerWithCheck(state, (restoreTests{stateDir: dir}).Check)
}

func restoreTaskHandlerWithCheck(state *store.Store, check func(context.Context, dispatch.RestoreTestArgs, string) (restore.SQLiteReceipt, error)) jobs.TaskHandler {
	return func(ctx context.Context, op ops.Operation) (json.RawMessage, error) {
		input, err := state.LoadRestoreTaskInput(ctx, op.ID, op.Requester)
		if err != nil {
			return nil, restoreInputFailure(err)
		}
		if input.App != op.App {
			return nil, result.New(result.PolicyRefused, nil)
		}
		receipt, err := check(ctx, input, op.ID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(receipt)
	}
}

// restoreInputFailure keeps a task that belongs to another requester or a
// retired app a policy denial. A stored input that cannot be read or decoded
// is a source failure of the test itself.
func restoreInputFailure(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrConflict):
		return result.New(result.PolicyRefused, err)
	case errors.Is(err, store.ErrInvalid), errors.As(err, new(*store.IntegrityError)):
		return sourceFailure("task_input_invalid", err)
	default:
		return sourceFailure("control_store_unavailable", err)
	}
}

// DetachedRunner chooses restore's metadata-only worker before opening the
// mutation composition. Other operation kinds retain the normal runtime.
type DetachedRunner struct{}

func (DetachedRunner) Run(ctx context.Context, id string) error {
	return detachedWorker{dir: "/home/brine/.local/state/brine", openState: openState, openRuntime: Open}.run(ctx, id)
}

// detachedWorker is one run-op process. systemd starts it before the launcher
// journals the launch and closes its own store, so its first open can meet the
// launcher's commit or close-time checkpoint; a mutating open waits on those
// locks like any writer. The journal handle stays open until the runtime
// exists, so a refused start is recorded instead of leaving the operation queued.
type detachedWorker struct {
	dir         string
	openState   func(context.Context, string, stateMode) (*gatedStore, error)
	openRuntime func(context.Context, string) (*Runtime, error)
}

func (w detachedWorker) run(ctx context.Context, id string) error {
	state, err := w.openState(ctx, w.dir, stateMutating)
	if err != nil {
		return err
	}
	operation, err := state.GetOperation(ctx, id)
	if err != nil {
		return errors.Join(err, state.Close())
	}
	if operation.Kind == ops.RestoreTest {
		_ = state.Close()
		return runRestoreTest(ctx, w.dir, id)
	}
	runtime, err := w.openRuntime(ctx, "")
	if err != nil {
		refused := jobs.FailStart(ctx, state.Store, id, startStage(err), err)
		return errors.Join(refused, state.Close())
	}
	defer func() { _ = runtime.Close() }()
	_ = state.Close()
	return runtime.Runner.Run(ctx, id)
}

func runRestoreTest(ctx context.Context, dir, id string) error {
	_, state, err := openMetadataJobs(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = state.Close() }()
	runner := jobs.Runner{Store: state.Store, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.RestoreTest: restoreTaskHandler(state.Store, dir)}}
	return runner.Run(ctx, id)
}

// startFailure tags the worker dependency that refused Open. The stage is a
// fixed journal value; the cause stays in the error chain and never reaches it.
type startFailure struct {
	stage string
	cause error
}

func (e *startFailure) Error() string { return "worker start refused at " + e.stage }
func (e *startFailure) Unwrap() error { return e.cause }

func refuseStart(stage string, cause error) error {
	return result.New(result.DependencyMissing, &startFailure{stage: stage, cause: cause})
}

func startStage(err error) string {
	var failure *startFailure
	if errors.As(err, &failure) {
		return failure.stage
	}
	return ops.StartRuntime
}
