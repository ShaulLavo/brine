//go:build linux

package host

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/reconcile"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
)

func TestSQLiteRetireConnectedPreparationRecovery(t *testing.T) {
	for _, stage := range []archive.Stage{archive.Intent, archive.WritersStopIntent, archive.WritersStopped, archive.CoverageIntent, archive.CoverageVerified, archive.ReplicaStopIntent, archive.Quiesced, archive.Prepared} {
		t.Run(string(stage), func(t *testing.T) { testConnectedPreparationRecovery(t, stage) })
	}
}
func testConnectedPreparationRecovery(t *testing.T, stage archive.Stage) {
	source := newUnclaimedRemovalHostRigSource(t, false, false)
	source.service.Journal = removalInterrupt{Store: source.prep.state, stage: stage}
	r := connectRemovalRig(t, source)
	p := r.plan(t)
	original := r.apply(t, p)
	if err := r.runtime.Runner.Run(t.Context(), original.OperationID); err == nil {
		t.Fatal("interruption missed")
	}
	if r.status(t, original.OperationID).Operation.State != ops.RecoveryRequired {
		t.Fatal("claim lost its recovery state")
	}
	inspection := r.call(t, "sqlite_retire_inspect", dispatch.SQLiteRetireInspectArgs{ArchiveID: p.Archive.ArchiveID}).Data.(archive.Inspection)
	if inspection.Preparation == nil || inspection.Preparation.Stage != stage || inspection.CanReconcile || !inspection.Preparation.CanAbandon {
		t.Fatal(inspection)
	}
	resolver := r.resolve(t, original.OperationID, "abandon")
	if err := r.runtime.Runner.Run(t.Context(), resolver.OperationID); err != nil {
		t.Fatal("resolver", err)
	}
	r.checkResolved(t, original.OperationID, resolver.OperationID, "abandon")
}
func (r *connectedRemovalRig) resolve(t *testing.T, original, disposition string) jobs.Accepted {
	t.Helper()
	return r.call(t, "sqlite_retire_resolve", dispatch.SQLiteRetireResolveArgs{OperationID: original, Disposition: disposition, IdempotencyKey: r.source.prep.key()}).Data.(jobs.Accepted)
}
func (r *connectedRemovalRig) checkResolved(t *testing.T, original, resolver, disposition string) {
	t.Helper()
	status := r.status(t, resolver)
	if status.Operation.State != ops.Succeeded || status.Outcome == nil {
		t.Fatal(status)
	}
	receipt, err := archive.DecodeRemovalReceipt(status.Outcome.Receipt)
	if err != nil || receipt.AttemptOperationID != original || receipt.OperationID != resolver {
		t.Fatal(receipt, err)
	}
	if disposition == "abandon" && receipt.Outcome != "abandoned" || disposition == "continue" && receipt.Outcome != "retired" {
		t.Fatal(receipt)
	}
	if r.status(t, original).Operation.State != ops.RecoveryRequired {
		t.Fatal("rewrote original history")
	}
	r.source.noWriterEffects(t)
}
func TestSQLiteRetireConnectedDispositionRecovery(t *testing.T) {
	for _, stage := range []archive.DispositionStage{archive.CleanupIntent, archive.RuntimeRetired, archive.RenameIntent, archive.Renamed} {
		t.Run(string(stage), func(t *testing.T) { testConnectedDispositionRecovery(t, stage) })
	}
}
func testConnectedDispositionRecovery(t *testing.T, stage archive.DispositionStage) {
	source := newUnclaimedRemovalHostRigSource(t, false, false)
	source.service.Journal = removalDispositionInterrupt{Store: source.prep.state, stage: stage}
	r := connectRemovalRig(t, source)
	p := r.plan(t)
	original := r.apply(t, p)
	if err := r.runtime.Runner.Run(t.Context(), original.OperationID); err == nil {
		t.Fatal("interruption missed")
	}
	inspection := r.call(t, "sqlite_retire_inspect", dispatch.SQLiteRetireInspectArgs{ArchiveID: p.Archive.ArchiveID}).Data.(archive.Inspection)
	if inspection.Disposition.Stage != stage {
		t.Fatal(inspection)
	}
	// Under lost-effect settlement, only positively completed retirement (trees
	// already archived and runtime retired) admits --continue; pre-rename stages
	// never re-issue an uncertain rename.
	if stage != archive.Renamed {
		if inspection.CanReconcile {
			t.Fatal("pre-rename stage admitted continue", inspection)
		}
		response, err := r.response(t, "sqlite_retire_resolve", dispatch.SQLiteRetireResolveArgs{OperationID: original.OperationID, Disposition: "continue", IdempotencyKey: r.source.prep.key()})
		if err == nil || response.OK || result.Classify(err).Code() != result.ContinueUnavailable {
			t.Fatal("pre-rename continue not refused with ContinueUnavailable", response, err)
		}
		if stage == archive.CleanupIntent {
			if !inspection.Preparation.CanAbandon {
				t.Fatal("untouched cleanup_intent should allow abandon", inspection)
			}
			resolver := r.resolve(t, original.OperationID, "abandon")
			if err := r.runtime.Runner.Run(t.Context(), resolver.OperationID); err != nil {
				t.Fatal(err)
			}
			r.checkResolved(t, original.OperationID, resolver.OperationID, "abandon")
		}
		return
	}
	if !inspection.CanReconcile {
		t.Fatal(inspection)
	}
	resolver := r.resolve(t, original.OperationID, "continue")
	if err := r.runtime.Runner.Run(t.Context(), resolver.OperationID); err != nil {
		t.Fatal(err)
	}
	r.checkResolved(t, original.OperationID, resolver.OperationID, "continue")
}
func TestSQLiteRetireConnectedLostCompletionReply(t *testing.T) {
	r := connectRemovalRig(t, newUnclaimedRemovalHostRigSource(t, false, false))
	p := r.plan(t)
	original := r.apply(t, p)
	handler := r.runtime.Runner.TaskHandlers[ops.SQLiteRetire]
	calls := 0
	r.runtime.Runner.TaskHandlers[ops.SQLiteRetire] = func(ctx context.Context, op ops.Operation) (json.RawMessage, error) {
		calls++
		_, err := handler(ctx, op)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("reply lost after committed receipt")
	}
	if err := r.runtime.Runner.Run(t.Context(), original.OperationID); err == nil {
		t.Fatal("fault missed")
	}
	status := r.status(t, original.OperationID)
	if status.Operation.State != ops.Succeeded {
		t.Fatal(status)
	}
	before := string(status.Outcome.Receipt)
	if err := r.runtime.Runner.Run(t.Context(), original.OperationID); err != nil {
		t.Fatal("joined readback", err)
	}
	if calls != 1 || string(r.status(t, original.OperationID).Outcome.Receipt) != before {
		t.Fatal("replayed committed work")
	}
}
func TestSQLiteRetireConnectedUnclaimedFailure(t *testing.T) {
	r := connectRemovalRig(t, newUnclaimedRemovalHostRigSource(t, false, false))
	p := r.plan(t)
	accepted := r.apply(t, p)
	r.runtime.Runner.TaskHandlers[ops.SQLiteRetire] = func(context.Context, ops.Operation) (json.RawMessage, error) { return nil, context.Canceled }
	if err := r.runtime.Runner.Run(t.Context(), accepted.OperationID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if r.status(t, accepted.OperationID).Operation.State != ops.Failed {
		t.Fatal("unclaimed task not failed")
	}
	if _, exists, err := r.source.prep.state.ReadArchiveOperation(t.Context(), p.PlanID); err != nil || exists {
		t.Fatal("unclaimed failure acquired archive", err)
	}
	if err := r.source.prep.state.CompleteTask(t.Context(), accepted.OperationID, ops.Succeeded, ops.TaskOutcome{}); !errors.Is(err, store.ErrConflict) {
		t.Fatal("generic task completion admitted", err)
	}
}

func TestSQLiteRetireConnectedResolverLostReplyAndOldHistory(t *testing.T) {
	source := newUnclaimedRemovalHostRigSource(t, false, false)
	source.service.Journal = removalInterrupt{Store: source.prep.state, stage: archive.Quiesced}
	r := connectRemovalRig(t, source)
	p := r.plan(t)
	original := r.apply(t, p)
	if err := r.runtime.Runner.Run(t.Context(), original.OperationID); err == nil {
		t.Fatal("fault missed")
	}
	resolver := r.resolve(t, original.OperationID, "abandon")
	handler := r.runtime.Runner.TaskHandlers[ops.SQLiteRetireResolve]
	calls := 0
	r.runtime.Runner.TaskHandlers[ops.SQLiteRetireResolve] = func(ctx context.Context, op ops.Operation) (json.RawMessage, error) {
		calls++
		_, err := handler(ctx, op)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("resolver reply lost")
	}
	if err := r.runtime.Runner.Run(t.Context(), resolver.OperationID); err == nil {
		t.Fatal("fault missed")
	}
	r.checkResolved(t, original.OperationID, resolver.OperationID, "abandon")
	if err := r.runtime.Runner.Run(t.Context(), resolver.OperationID); err != nil || calls != 1 {
		t.Fatal("resolver replayed", err, calls)
	}
	for _, ref := range source.plan.Removal.Points {
		if _, err := source.prep.state.ReadSQLitePreparedSource(t.Context(), "hello", "main", ref.PreparationID); err != nil {
			t.Fatal("old preparation unreadable", err)
		}
	}
}

func TestSQLiteRetireResolutionRefusesWrongActionBeforeSubmission(t *testing.T) {
	for _, stage := range []archive.DispositionStage{"", archive.RuntimeRetired} {
		testSQLiteRetireResolutionAction(t, stage)
	}
}
func testSQLiteRetireResolutionAction(t *testing.T, stage archive.DispositionStage) {
	source := newUnclaimedRemovalHostRigSource(t, false, false)
	source.service.Journal = removalInterrupt{Store: source.prep.state, stage: archive.Quiesced}
	if stage != "" {
		source.service.Journal = removalDispositionInterrupt{Store: source.prep.state, stage: stage}
	}
	r := connectRemovalRig(t, source)
	p := r.plan(t)
	original := r.apply(t, p)
	if err := r.runtime.Runner.Run(t.Context(), original.OperationID); err == nil {
		t.Fatal("fault missed")
	}
	decision, code := "continue", result.ContinueUnavailable
	if stage != "" {
		decision, code = "abandon", result.RecoveryRequired
	}
	db := removalControlDB(t, source.prep.root)
	before := removalRowCount(t, db, "SELECT count(*) FROM operations")
	response, err := r.response(t, "sqlite_retire_resolve", dispatch.SQLiteRetireResolveArgs{OperationID: original.OperationID, Disposition: decision, IdempotencyKey: source.prep.key()})
	if err == nil || response.OK || result.Classify(err).Code() != code {
		t.Fatal(response, err)
	}
	if removalRowCount(t, db, "SELECT count(*) FROM operations") != before {
		t.Fatal("wrong action created a resolver")
	}
	if r.status(t, original.OperationID).Operation.State != ops.RecoveryRequired {
		t.Fatal("original history changed")
	}
	source.noWriterEffects(t)
}

func TestSQLiteRetireFailedAttemptHistorySurvivesLaterClaim(t *testing.T) {
	r := connectRemovalRig(t, newUnclaimedRemovalHostRigSource(t, false, false))
	p := r.plan(t)
	first := r.apply(t, p)
	handler := r.runtime.Runner.TaskHandlers[ops.SQLiteRetire]
	r.runtime.Runner.TaskHandlers[ops.SQLiteRetire] = func(context.Context, ops.Operation) (json.RawMessage, error) { return nil, context.Canceled }
	if err := r.runtime.Runner.Run(t.Context(), first.OperationID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if r.status(t, first.OperationID).Operation.State != ops.Failed {
		t.Fatal("first attempt did not fail before claim")
	}
	r.runtime.Runner.TaskHandlers[ops.SQLiteRetire] = handler
	second := r.apply(t, p)
	if err := r.runtime.Runner.Run(t.Context(), second.OperationID); err != nil {
		t.Fatal(err)
	}
	if r.status(t, second.OperationID).Operation.State != ops.Succeeded {
		t.Fatal("second attempt failed")
	}
	response, err := r.response(t, "operation", dispatch.OperationArgs{OperationID: first.OperationID})
	if err != nil || !response.OK {
		t.Fatal("later claim hid original failed history", err)
	}
	if response.Data.(jobs.Status).Operation.State != ops.Failed {
		t.Fatal("failed history changed")
	}
}

func TestSQLiteRetireDeadWorkerReconcileReadableByOperationPolling(t *testing.T) {
	ctx := t.Context()
	source := newUnclaimedRemovalHostRigSource(t, false, false)
	source.service.Journal = removalInterrupt{Store: source.prep.state, stage: archive.Intent}
	r := connectRemovalRig(t, source)
	p := r.plan(t)
	original := r.apply(t, p)
	state := source.prep.state

	// Simulate a connected worker entering preflight, recording its durable
	// archive claim, and dying abruptly before Runner.finishSQLiteRetireTask runs.
	if err := state.TransitionOperation(ctx, original.OperationID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	service := source.service
	service.Operation = original.OperationID
	if _, err := service.Prepare(ctx, "hello", p.PlanID); err == nil {
		t.Fatal("expected simulated crash right after durable archive claim")
	}
	if err := state.CompleteTask(ctx, original.OperationID, ops.RecoveryRequired, ops.TaskOutcome{Error: result.RecoveryRequired}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("generic CompleteTask must refuse sqlite_retire recovery without effect_state: %v", err)
	}

	dead := &systemd.Fake{
		ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
			return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
		},
		JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil },
	}
	reconciler := reconcile.Reconciler{Store: state, Systemd: dead}
	report, err := reconciler.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile dead sqlite_retire worker: %v", err)
	}
	if len(report.Outcomes) != 1 || report.Outcomes[0].OperationID != original.OperationID || report.Outcomes[0].After != ops.RecoveryRequired || report.Outcomes[0].Action != "recovery_required" {
		t.Fatalf("unexpected reconcile report: %+v", report)
	}

	// Both direct jobs.Service.Operation and the restricted operation endpoint
	// must read the settled operation cleanly without integrity failure.
	jobsSvc := jobs.Service{Store: state, Requester: sqlitePrepRequester}
	polled, err := jobsSvc.Operation(ctx, original.OperationID, 0)
	if err != nil {
		t.Fatalf("jobs.Service.Operation failed after reconcile: %v", err)
	}
	if polled.Operation.State != ops.RecoveryRequired || polled.Outcome == nil || polled.Outcome.Error != result.RecoveryRequired {
		t.Fatalf("unexpected polled status: %+v", polled)
	}
	if status := r.status(t, original.OperationID); status.Operation.State != ops.RecoveryRequired || status.Outcome == nil || status.Outcome.Error != result.RecoveryRequired {
		t.Fatalf("unexpected dispatch status: %+v", status)
	}

	// Verify dead sqlite_retire_resolve worker also reconciles cleanly and polls cleanly.
	deadResolver := r.resolve(t, original.OperationID, "abandon")
	if err := state.TransitionOperation(ctx, deadResolver.OperationID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	report, err = reconciler.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile dead sqlite_retire_resolve worker: %v", err)
	}
	if len(report.Outcomes) != 1 || report.Outcomes[0].OperationID != deadResolver.OperationID || report.Outcomes[0].After != ops.RecoveryRequired {
		t.Fatalf("unexpected resolver reconcile report: %+v", report)
	}
	polledResolver, err := jobsSvc.Operation(ctx, deadResolver.OperationID, 0)
	if err != nil {
		t.Fatalf("jobs.Service.Operation failed for reconciled resolver: %v", err)
	}
	if polledResolver.Operation.State != ops.RecoveryRequired || polledResolver.Outcome == nil || polledResolver.Outcome.Error != result.RecoveryRequired {
		t.Fatalf("unexpected reconciled resolver status: %+v", polledResolver)
	}

	// A follow-up resolver still completes the abandonment cleanly.
	source.service.Journal = state
	resolver := r.resolve(t, original.OperationID, "abandon")
	if err := r.runtime.Runner.Run(ctx, resolver.OperationID); err != nil {
		t.Fatalf("follow-up resolver: %v", err)
	}
	r.checkResolved(t, original.OperationID, resolver.OperationID, "abandon")
}

func TestSQLiteRetireQueuedAndLaunchUnknownReconcileAndDefiniteLaunchFailure(t *testing.T) {
	ctx := t.Context()
	fakeSystemd := func(activeState, subState string) *systemd.Fake {
		return &systemd.Fake{
			ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
				return systemd.Properties{ActiveState: activeState, SubState: subState}, nil
			},
			JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil },
		}
	}

	assertReconciledPollable := func(t *testing.T, state *store.Store, r *connectedRemovalRig, opID string, sys *systemd.Fake, wantState ops.State, wantErr result.Code) {
		t.Helper()
		reconciler := reconcile.Reconciler{Store: state, Systemd: sys}
		report, err := reconciler.Reconcile(ctx)
		if err != nil {
			t.Fatalf("reconcile %s: %v", opID, err)
		}
		if len(report.Outcomes) != 1 || report.Outcomes[0].OperationID != opID || report.Outcomes[0].After != wantState {
			t.Fatalf("unexpected reconcile report: %+v", report)
		}
		jobsSvc := jobs.Service{Store: state, Requester: sqlitePrepRequester}
		polled, err := jobsSvc.Operation(ctx, opID, 0)
		if err != nil {
			t.Fatalf("jobs.Service.Operation failed after reconcile: %v", err)
		}
		if polled.Operation.State != wantState || polled.Outcome == nil || polled.Outcome.Error != wantErr {
			t.Fatalf("unexpected polled status: %+v", polled)
		}
		if status := r.status(t, opID); status.Operation.State != wantState || status.Outcome == nil || status.Outcome.Error != wantErr {
			t.Fatalf("unexpected dispatch status: %+v", status)
		}
	}

	createUnlaunched := func(t *testing.T, state *store.Store, kind ops.Kind, planID, originalID, disposition, key string) string {
		t.Helper()
		ref, err := state.SaveSQLiteRetireInput(ctx, store.SQLiteRetireInput{
			Kind:                kind,
			App:                 "hello",
			PlanID:              planID,
			OriginalOperationID: originalID,
			Disposition:         disposition,
		})
		if err != nil {
			t.Fatal(err)
		}
		op, existing, err := state.CreateOperation(ctx, ops.Intent{
			Kind:       kind,
			App:        "hello",
			SecretRef:  ref,
			RecoveryOf: originalID,
		}, sqlitePrepRequester, key)
		if err != nil || existing {
			t.Fatalf("CreateOperation failed: %v existing=%v", err, existing)
		}
		return op.ID
	}

	prepareLaunchState := func(t *testing.T, state *store.Store, opID string, initialState ops.State) {
		t.Helper()
		if initialState == ops.LaunchUnknown {
			if err := state.TransitionOperation(ctx, opID, ops.Queued, ops.LaunchUnknown); err != nil {
				t.Fatal(err)
			}
		}
	}

	deadInactive := fakeSystemd("inactive", "dead")
	deadFailed := fakeSystemd("failed", "failed")

	type launchCase struct {
		name         string
		unlaunched   bool
		initialState ops.State
		sys          *systemd.Fake
		wantState    ops.State
		wantErr      result.Code
	}
	cases := []launchCase{
		{name: "queued_inactive_recovery", initialState: ops.Queued, sys: deadInactive, wantState: ops.RecoveryRequired, wantErr: result.RecoveryRequired},
		{name: "launch_unknown_inactive_recovery", initialState: ops.LaunchUnknown, sys: deadInactive, wantState: ops.RecoveryRequired, wantErr: result.RecoveryRequired},
		{name: "queued_before_launch_intent_failed", unlaunched: true, initialState: ops.Queued, sys: deadInactive, wantState: ops.Failed, wantErr: result.Conflict},
		{name: "queued_failed_unit_before_preflight", initialState: ops.Queued, sys: deadFailed, wantState: ops.Failed, wantErr: result.Conflict},
		{name: "launch_unknown_failed_unit_before_preflight", initialState: ops.LaunchUnknown, sys: deadFailed, wantState: ops.Failed, wantErr: result.Conflict},
	}

	for _, tc := range cases {
		t.Run("retire_"+tc.name, func(t *testing.T) {
			source := newUnclaimedRemovalHostRigSource(t, false, false)
			r := connectRemovalRig(t, source)
			p := r.plan(t)
			state := source.prep.state
			var opID string
			if tc.unlaunched {
				opID = createUnlaunched(t, state, ops.SQLiteRetire, p.PlanID, "", "", source.prep.key())
			} else {
				opID = r.apply(t, p).OperationID
				prepareLaunchState(t, state, opID, tc.initialState)
			}
			assertReconciledPollable(t, state, r, opID, tc.sys, tc.wantState, tc.wantErr)
		})

		t.Run("resolve_"+tc.name, func(t *testing.T) {
			source := newUnclaimedRemovalHostRigSource(t, false, false)
			source.service.Journal = removalInterrupt{Store: source.prep.state, stage: archive.Intent}
			r := connectRemovalRig(t, source)
			p := r.plan(t)
			original := r.apply(t, p)
			state := source.prep.state
			if err := r.runtime.Runner.Run(ctx, original.OperationID); err == nil {
				t.Fatal("expected simulated crash right after durable archive claim")
			}

			var opID string
			if tc.unlaunched {
				opID = createUnlaunched(t, state, ops.SQLiteRetireResolve, p.PlanID, original.OperationID, "abandon", source.prep.key())
			} else {
				opID = r.resolve(t, original.OperationID, "abandon").OperationID
				prepareLaunchState(t, state, opID, tc.initialState)
			}
			assertReconciledPollable(t, state, r, opID, tc.sys, tc.wantState, tc.wantErr)

			// Source retirement retains its claim and a follow-up resolver still completes cleanly.
			source.service.Journal = state
			followUp := r.resolve(t, original.OperationID, "abandon")
			if err := r.runtime.Runner.Run(ctx, followUp.OperationID); err != nil {
				t.Fatalf("follow-up resolver after %s: %v", tc.name, err)
			}
			r.checkResolved(t, original.OperationID, followUp.OperationID, "abandon")
		})
	}

	t.Run("definite_launch_failure_remains_pollable", func(t *testing.T) {
		source := newUnclaimedRemovalHostRigSource(t, false, false)
		r := connectRemovalRig(t, source)
		p := r.plan(t)
		state := source.prep.state
		opID := createUnlaunched(t, state, ops.SQLiteRetire, p.PlanID, "", "", source.prep.key())

		// Record the exact definite-launch-failure journal (launch intent + launch_failed + Failed, no outcome).
		if _, err := state.AppendEvent(ctx, opID, ops.Event{Kind: "launch", Payload: []byte(`{"outcome":"intent"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := state.AppendEvent(ctx, opID, ops.Event{Kind: "failure", Payload: []byte(`{"code":"launch_failed"}`)}); err != nil {
			t.Fatal(err)
		}
		if err := state.TransitionOperation(ctx, opID, ops.Queued, ops.Failed); err != nil {
			t.Fatal(err)
		}
		// Stale CAS against Queued must fail without clobbering definite launch failure.
		failedOp, err := state.GetOperation(ctx, opID)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.ReconcileSQLiteRetire(ctx, failedOp, ops.Queued, ops.RecoveryRequired, "recovery_required"); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("stale CAS succeeded on failed operation: %v", err)
		}

		jobsSvc := jobs.Service{Store: state, Requester: sqlitePrepRequester}
		polled, err := jobsSvc.Operation(ctx, opID, 0)
		if err != nil {
			t.Fatalf("jobs.Service.Operation failed on definite launch failure: %v", err)
		}
		if polled.Operation.State != ops.Failed || polled.Outcome != nil {
			t.Fatalf("unexpected definite launch failure status: %+v", polled)
		}
		if status := r.status(t, opID); status.Operation.State != ops.Failed || status.Outcome != nil {
			t.Fatalf("unexpected dispatch definite launch failure status: %+v", status)
		}
	})
}

type separateClaimantCase struct {
	name         string
	unlaunched   bool
	initialState ops.State
	activeState  string
	subState     string
}

func TestSQLiteRetireFailedBeforePreflightWithSeparateClaimant(t *testing.T) {
	cases := []separateClaimantCase{
		{name: "queued_before_launch_intent", unlaunched: true, initialState: ops.Queued, activeState: "inactive", subState: "dead"},
		{name: "queued_failed_unit", initialState: ops.Queued, activeState: "failed", subState: "failed"},
		{name: "launch_unknown_failed_unit", initialState: ops.LaunchUnknown, activeState: "failed", subState: "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSeparateClaimantFailureCase(t, tc)
		})
	}
}

func runSeparateClaimantFailureCase(t *testing.T, tc separateClaimantCase) {
	ctx := t.Context()
	source := newUnclaimedRemovalHostRigSource(t, false, false)
	source.service.Journal = removalInterrupt{Store: source.prep.state, stage: archive.Intent}
	r := connectRemovalRig(t, source)
	p := r.plan(t)
	state := source.prep.state
	first := r.apply(t, p)
	if err := r.runtime.Runner.Run(ctx, first.OperationID); err == nil {
		t.Fatal("expected simulated crash right after durable archive claim")
	}

	secondID := submitSeparateClaimantAttempt(t, r, state, p, source.prep.key(), tc)
	sys := &systemd.Fake{
		ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
			return systemd.Properties{ActiveState: tc.activeState, SubState: tc.subState}, nil
		},
		JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil },
	}
	report, err := (reconcile.Reconciler{Store: state, Systemd: sys}).Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile %s: %v", secondID, err)
	}
	if len(report.Outcomes) != 1 || report.Outcomes[0].OperationID != secondID || report.Outcomes[0].After != ops.Failed {
		t.Fatalf("unexpected reconcile report: %+v", report)
	}
	polled, err := (jobs.Service{Store: state, Requester: sqlitePrepRequester}).Operation(ctx, secondID, 0)
	if err != nil {
		t.Fatalf("jobs.Service.Operation failed: %v", err)
	}
	if polled.Operation.State != ops.Failed || polled.Outcome == nil || polled.Outcome.Error != result.Conflict {
		t.Fatalf("unexpected polled status: %+v", polled)
	}
	if status := r.status(t, secondID); status.Operation.State != ops.Failed || status.Outcome == nil || status.Outcome.Error != result.Conflict {
		t.Fatalf("unexpected dispatch status: %+v", status)
	}
	if status := r.status(t, first.OperationID); status.Operation.State != ops.RecoveryRequired {
		t.Fatalf("first claimant changed state: %+v", status)
	}
}

func submitSeparateClaimantAttempt(t *testing.T, r *connectedRemovalRig, state *store.Store, p apps.ConfigPlan, key string, tc separateClaimantCase) string {
	t.Helper()
	ctx := t.Context()
	if tc.unlaunched {
		ref, err := state.SaveSQLiteRetireInput(ctx, store.SQLiteRetireInput{Kind: ops.SQLiteRetire, App: "hello", PlanID: p.PlanID})
		if err != nil {
			t.Fatal(err)
		}
		op, existing, err := state.CreateOperation(ctx, ops.Intent{Kind: ops.SQLiteRetire, App: "hello", SecretRef: ref}, sqlitePrepRequester, key)
		if err != nil || existing {
			t.Fatalf("CreateOperation failed: %v existing=%v", err, existing)
		}
		return op.ID
	}
	id := r.apply(t, p).OperationID
	if tc.initialState == ops.LaunchUnknown {
		if err := state.TransitionOperation(ctx, id, ops.Queued, ops.LaunchUnknown); err != nil {
			t.Fatal(err)
		}
	}
	return id
}
