//go:build linux

package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

type unleased struct{}

func (unleased) Close() error { return nil }

// openUnleasedState is the production mutating open without the admission
// directory, which only exists on an enrolled host.
func openUnleasedState(ctx context.Context, dir string, mode stateMode) (*gatedStore, error) {
	if mode != stateMutating {
		return nil, errors.New("worker opened a non-mutating store")
	}
	state, err := store.OpenReadWrite(ctx, dir)
	if err != nil {
		return nil, err
	}
	return &gatedStore{Store: state, lease: unleased{}}, nil
}

// queuedReconcile returns a state directory holding one queued reconcile
// operation whose launcher has closed its store.
func queuedReconcile(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	state, err := openInitializedStore(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	op, err := state.CreateReconcileOperation(t.Context(), "host-test-requester")
	if err != nil {
		t.Fatal(errors.Join(err, state.Close()))
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, op.ID
}

// holdLauncherCheckpoint takes control.db's exclusive file lock, as the
// launcher's last connection does while it checkpoints on close.
func holdLauncherCheckpoint(t *testing.T, dir string) func() {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "control.db")}
	q := u.Query()
	q.Set("mode", "rw")
	q.Add("_pragma", "locking_mode(EXCLUSIVE)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("UPDATE target SET store_revision=store_revision WHERE singleton=1"); err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	t.Cleanup(func() { _ = db.Close() })
	return func() { _ = db.Close() }
}

func reconcileRuntime(ctx context.Context, dir string) (*Runtime, error) {
	state, err := openUnleasedState(ctx, dir, stateMutating)
	if err != nil {
		return nil, refuseStart(ops.StartControlStore, err)
	}
	recovered := func(context.Context, string) error { return nil }
	return &Runtime{Runner: jobs.Runner{Store: state.Store, Recovery: recovered}, close: state.Close}, nil
}

func operationRecord(t *testing.T, dir, id string) (ops.Operation, []ops.Event) {
	t.Helper()
	state, err := store.OpenReadOnly(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = state.Close() }()
	op, err := state.GetOperation(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := state.EventsAfter(t.Context(), id, 0, jobs.EventPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	return op, events
}

// The drill's ordering: systemd starts run-op before the launcher journals the
// launch and closes its store. The worker meets the close-time checkpoint lock
// and must wait it out, not exit with dependency_missing and leave it queued.
func TestDetachedWorkerWaitsOutTheLauncherCheckpoint(t *testing.T) {
	dir, id := queuedReconcile(t)
	timer := time.AfterFunc(300*time.Millisecond, holdLauncherCheckpoint(t, dir))
	defer timer.Stop()
	worker := detachedWorker{dir: dir, openState: openUnleasedState, openRuntime: func(ctx context.Context, _ string) (*Runtime, error) {
		return reconcileRuntime(ctx, dir)
	}}
	if err := worker.run(context.Background(), id); err != nil {
		t.Fatalf("worker refused behind the launcher's checkpoint: %v", err)
	}
	if op, _ := operationRecord(t, dir, id); op.State != ops.Succeeded {
		t.Fatalf("state %s", op.State)
	}
}

// Any dependency that refuses startup is journaled with its stage, and the
// operation fails instead of staying queued until reconcile.
func TestDetachedWorkerJournalsARefusedStart(t *testing.T) {
	cases := []struct {
		stage string
		err   error
	}{
		{ops.StartRunnerStorage, refuseStart(ops.StartRunnerStorage, errors.New("podman info failed"))},
		{ops.StartControlStore, refuseStart(ops.StartControlStore, errors.New("database is locked"))},
		{ops.StartPolicy, refuseStart(ops.StartPolicy, errors.New("policy unreadable"))},
		{ops.StartRuntime, result.New(result.DependencyMissing, nil)},
	}
	for _, tc := range cases {
		t.Run(tc.stage, func(t *testing.T) { checkRefusedStart(t, tc.stage, tc.err) })
	}
}

func checkRefusedStart(t *testing.T, stage string, refusal error) {
	dir, id := queuedReconcile(t)
	refuse := func(context.Context, string) (*Runtime, error) { return nil, refusal }
	err := detachedWorker{dir: dir, openState: openUnleasedState, openRuntime: refuse}.run(context.Background(), id)
	if !errors.Is(err, refusal) || result.ExitCode(err) != 3 {
		t.Fatalf("worker error %v", err)
	}
	op, events := operationRecord(t, dir, id)
	if op.State != ops.Failed {
		t.Fatalf("state %s", op.State)
	}
	if failures := failurePayloads(events); len(failures) != 1 || failures[0] != (ops.FailurePayload{Code: ops.WorkerStartFailed, Stage: stage}) {
		t.Fatalf("failures %+v", failures)
	}
}

func failurePayloads(events []ops.Event) []ops.FailurePayload {
	failures := []ops.FailurePayload{}
	for _, event := range events {
		var failure ops.FailurePayload
		if event.Kind == "failure" && json.Unmarshal(event.Payload, &failure) == nil {
			failures = append(failures, failure)
		}
	}
	return failures
}
