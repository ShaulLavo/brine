//go:build linux

package dropops

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
)

func completionSecondDrop(t *testing.T, e *Executor) drop.Plan {
	t.Helper()
	data := []byte("second real payload")
	id, err := e.UploadPlan(t.Context(), store.DropUploadInput{Format: "file", Name: "second", InputBytes: int64(len(data)), InputSHA256: hash(data), TokenSHA256: hash([]byte("second synthetic capability"))})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := e.UploadApply(t.Context(), id, "second-upload")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- (jobs.Runner{Store: e.Store, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.DropUploadPrepare: e.Prepare}}).Run(ctx, accepted.OperationID)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("second worker left running")
		}
	})
	awaitFixtureInput(t, e, accepted.OperationID)
	if _, err = e.Chunk(t.Context(), accepted.OperationID, e.Jobs.Requester, 0, data, hash(data)); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: drop.Create, UploadID: drop.UploadID(accepted.OperationID), TokenSHA256: hash([]byte("second synthetic capability"))})
	if err != nil {
		t.Fatal(err)
	}
	applying, err := e.Apply(t.Context(), p.ID, "second-create")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, applying.OperationID); err != nil {
		t.Fatal(err)
	}
	return p
}

func completionAction(t *testing.T, e *Executor, created drop.Plan, action drop.Action, key string) jobs.Accepted {
	t.Helper()
	p, err := e.Plan(t.Context(), drop.PlanRequest{Action: action, Name: created.Name, Incarnation: created.Incarnation})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := e.Apply(t.Context(), p.ID, key)
	if err != nil {
		t.Fatal(err)
	}
	return accepted
}

func TestDropUnrelatedPublicationBeforeCompletion(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store}
	first, initial := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, initial.OperationID); err != nil {
		t.Fatal(err)
	}
	second := completionSecondDrop(t, e)
	a := completionAction(t, e, first, drop.Keep, "first-keep")
	ready, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	handler := func(ctx context.Context, op ops.Operation) (json.RawMessage, error) {
		raw, err := e.Run(ctx, op)
		close(ready)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return raw, err
	}
	go func() {
		defer close(done)
		done <- (jobs.Runner{Store: e.Store, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.DropApply: handler}}).Run(ctx, a.OperationID)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("completion worker left running")
		}
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("first handler did not return")
	}
	b := completionAction(t, e, second, drop.Keep, "second-keep")
	if err := runDropTask(t, e, b.OperationID); err != nil {
		t.Fatal(err)
	}
	close(release)
	err := <-done
	status, readErr := e.Jobs.Operation(t.Context(), a.OperationID, 0)
	if err != nil || readErr != nil || status.Operation.State != ops.Succeeded {
		t.Fatalf("qualified first mutation cannot complete after unrelated publication: run=%v read=%v state=%s outcome=%v", err, readErr, status.Operation.State, status.Outcome)
	}
}

func TestDropRecoveryExcludesLaterResourceMutation(t *testing.T) {
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	gateway := &publicationFixture{state: e.Store}
	e.Gateway = gateway
	created, initial := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, initial.OperationID); err != nil {
		t.Fatal(err)
	}
	first := completionAction(t, e, created, drop.Keep, "interrupted-keep")
	gateway.fail = true
	if err := runDropTask(t, e, first.OperationID); err == nil {
		t.Fatal("expected lost publication acknowledgement")
	}
	assertDropMutationBlocked(t, e, created, "during-original-recovery")
	resolver, err := e.Resolve(t.Context(), first.OperationID, "failed-resolver")
	if err != nil {
		t.Fatal(err)
	}
	gateway.fail = true
	if err = runDropTask(t, e, resolver.OperationID); err == nil {
		t.Fatal("expected another lost publication acknowledgement")
	}
	assertDropMutationBlocked(t, e, created, "after-failed-resolver")
	successor, err := e.Resolve(t.Context(), resolver.OperationID, "settle-original-keep")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, successor.OperationID); err != nil {
		t.Fatal("original recovery family could not settle", err)
	}
	later := completionAction(t, e, created, drop.Expire, "after-settlement")
	if err = runDropTask(t, e, later.OperationID); err != nil {
		t.Fatal("settled family still blocks the next mutation", err)
	}
}

func assertDropMutationBlocked(t *testing.T, e *Executor, created drop.Plan, key string) {
	t.Helper()
	before, err := e.Store.ReadDropIncarnation(t.Context(), created.Incarnation)
	if err != nil {
		t.Fatal(err)
	}
	later := completionAction(t, e, created, drop.Expire, key)
	if err = runDropTask(t, e, later.OperationID); err == nil {
		t.Fatal("unsettled family admitted a later resource mutation")
	}
	after, err := e.Store.ReadDropIncarnation(t.Context(), created.Incarnation)
	if err != nil || before.StateVersion != after.StateVersion || before.Lifetime != after.Lifetime {
		t.Fatal("refused admission changed the resource", err)
	}
	attempt, err := e.Store.ReadDropAttempt(t.Context(), later.OperationID)
	if err != nil || attempt.Admitted {
		t.Fatal("refused task retained an admitted claim", err)
	}
}

func TestDropDenialDuringGatewayRecovery(t *testing.T) {
	e := newExecutor(t)
	gateway, err := e.Store.ReadDropGatewayHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store}
	created, initial := createFixtureDrop(t, e, upload)
	if err = runDropTask(t, e, initial.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Store.RecordDropGatewayHead(t.Context(), gateway.OperationID, hash([]byte("unknown gateway outcome")), "recovery_required"); err != nil {
		t.Fatal(err)
	}
	e.Gateway = nil
	deleting := completionAction(t, e, created, drop.Delete, "delete-during-gateway-recovery")
	runErr := runDropTask(t, e, deleting.OperationID)
	current, err := e.Store.ReadDropIncarnation(t.Context(), created.Incarnation)
	if err != nil {
		t.Fatal(err)
	}
	if current.Lifetime.State != drop.Disposing || runErr == nil {
		t.Fatalf("gateway metadata prevented authoritative denial: state=%s run=%v", current.Lifetime.State, runErr)
	}
}

type completionFailureStore struct {
	*store.Store
	before bool
}

func (s completionFailureStore) CompleteTask(ctx context.Context, id string, state ops.State, outcome ops.TaskOutcome) error {
	if s.before && state == ops.Succeeded {
		return errors.New("completion refused before commit")
	}
	if err := s.Store.CompleteTask(ctx, id, state, outcome); err != nil {
		return err
	}
	if state == ops.Succeeded {
		return errors.New("completion acknowledgement lost")
	}
	return nil
}

func TestDropCompletionFailureReadsBackOrRetainsRecovery(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(map[bool]string{false: "lost-ack", true: "not-committed"}[before], func(t *testing.T) { checkDropCompletionFailure(t, before) })
	}
}

func checkDropCompletionFailure(t *testing.T, before bool) {
	t.Helper()
	e := newExecutor(t)
	upload := prepareFixtureContent(t, e)
	e.Gateway = &publicationFixture{state: e.Store}
	created, initial := createFixtureDrop(t, e, upload)
	if err := runDropTask(t, e, initial.OperationID); err != nil {
		t.Fatal(err)
	}
	accepted := completionAction(t, e, created, drop.Keep, "completion-failure")
	runner := jobs.Runner{Store: completionFailureStore{e.Store, before}, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.DropApply: e.Run}}
	err := runner.Run(t.Context(), accepted.OperationID)
	status, readErr := e.Jobs.Operation(t.Context(), accepted.OperationID, 0)
	if readErr != nil || status.Outcome == nil {
		t.Fatal("completion error left an exited worker unsettled", err, readErr, status)
	}
	if !before {
		if err != nil || status.Operation.State != ops.Succeeded {
			t.Fatal("lost acknowledgement obscured committed success", err, status)
		}
		return
	}
	if err == nil || status.Operation.State != ops.RecoveryRequired {
		t.Fatal("uncommitted completion did not retain explicit recovery", err, status)
	}
	resolver, err := e.Resolve(t.Context(), accepted.OperationID, "complete-after-refusal")
	if err != nil {
		t.Fatal(err)
	}
	if err = runDropTask(t, e, resolver.OperationID); err != nil {
		t.Fatal("retained effect could not settle", err)
	}
}
