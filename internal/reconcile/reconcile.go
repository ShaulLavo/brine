// Package reconcile resolves abandoned operations without launching replacement jobs.
package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/apply"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/systemd"
)

const EventPageSize = 128
const MaxEvents = 4096

type Store interface {
	TryAcquireHostLock(context.Context) (ops.Lock, error)
	AcquireLaunchLock(context.Context) (ops.Lock, error)
	ListUnfinished(context.Context) ([]ops.Operation, error)
	GetOperation(context.Context, string) (ops.Operation, error)
	EventsAfter(context.Context, string, uint64, int) ([]ops.Event, error)
	LoadPlan(context.Context, string) (plan.Plan, policy.Desired, error)
	AppendEvent(context.Context, string, ops.Event) (uint64, error)
	TransitionOperation(context.Context, string, ops.State, ops.State) error
	FailOperation(context.Context, string, ops.State, ops.State, ops.Event) error
	CompleteTask(context.Context, string, ops.State, ops.TaskOutcome) error
}
type RunnerInspector interface {
	Show(context.Context, systemd.Unit) (systemd.Properties, error)
	JobPending(context.Context, systemd.Unit) (bool, error)
}

// After is a projected terminal target in a dry-run, not a health guarantee.
// A live reconcile replaces it with the actual durable executor state.
type Outcome struct {
	OperationID string    `json:"operation_id"`
	Before      ops.State `json:"before"`
	After       ops.State `json:"after"`
	Action      string    `json:"action"`
	Code        string    `json:"code,omitempty"`
	Step        string    `json:"step,omitempty"`
}
type Report struct {
	ControlState string    `json:"control_state,omitempty"`
	DryRun       bool      `json:"dry_run"`
	Outcomes     []Outcome `json:"outcomes"`
}
type Reconciler struct {
	SecretResolution func(context.Context, ops.Operation, []ops.Event) (ops.State, error)
	Store            Store
	Systemd          RunnerInspector
	Executor         *apply.Executor
	// ExecutorFor binds fresh facts and policy input to each operation. It must
	// only construct adapters, never stage or execute effects. It takes priority
	// over Executor, which is useful for a single-operation host or tests.
	ExecutorFor  func(context.Context, ops.Operation, plan.Plan, policy.Desired) (*apply.Executor, error)
	ExcludeID    string // Trusted detached recovery runner; never requester-controlled.
	LockTimeout  time.Duration
	ProbeTimeout time.Duration
}

func (r Reconciler) Reconcile(ctx context.Context) (Report, error) { return r.withLock(ctx, false) }
func (r Reconciler) DryRun(ctx context.Context) (Report, error)    { return r.dryRun(ctx) }
func (r Reconciler) dryRun(ctx context.Context) (Report, error) {
	if r.Store == nil || r.Systemd == nil {
		return Report{DryRun: true, Outcomes: []Outcome{}}, errors.New("reconcile: dependencies missing")
	}
	return r.reconcileUnderLocks(ctx, nil, nil, r.ExcludeID, true, false, false)
}
func (r Reconciler) withLock(ctx context.Context, dry bool) (report Report, err error) {
	if r.Store == nil || r.Systemd == nil {
		return report, errors.New("reconcile: dependencies missing")
	}
	bound := r.LockTimeout
	if bound <= 0 {
		bound = 100 * time.Millisecond
	}
	wait, cancel := context.WithTimeout(ctx, bound)
	launch, lock, err := r.acquireLocks(wait)
	cancel()
	if err != nil {
		return report, errors.Join(ops.ErrLockUnavailable, err)
	}
	defer func() {
		if launch != nil {
			err = errors.Join(err, launch.Release())
		}
	}()
	defer func() { err = errors.Join(err, lock.Release()) }()
	// Only launch-state settlement needs the fence. Do not hold it through a
	// potentially long resumed deployment or rollback.
	report, err = r.reconcileUnderLocks(ctx, lock, launch, r.ExcludeID, dry, true, false)
	if err != nil {
		return report, err
	}
	releaseErr := launch.Release()
	launch = nil
	if releaseErr != nil {
		return report, releaseErr
	}
	rest, err := r.reconcileUnderLocks(ctx, lock, nil, r.ExcludeID, dry, false, true)
	report.Outcomes = append(report.Outcomes, rest.Outcomes...)
	return report, err
}

// Never wait on the host lock while holding the launch fence. Every attempt
// takes launch before host; both are released before the next attempt.
func (r Reconciler) acquireLocks(ctx context.Context) (ops.Lock, ops.Lock, error) {
	for {
		launch, err := r.Store.AcquireLaunchLock(ctx)
		if err != nil {
			return nil, nil, err
		}
		host, err := r.Store.TryAcquireHostLock(ctx)
		if err == nil {
			return launch, host, nil
		}
		if releaseErr := launch.Release(); releaseErr != nil {
			return nil, nil, errors.Join(err, releaseErr)
		}
		if !errors.Is(err, ops.ErrLockUnavailable) {
			return nil, nil, err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// RecoverAppUnderLock is for run-op after acquiring its host lock and before
// loading or executing its own operation self. It settles only self's app's
// other unfinished operations. When another app's or a host-wide operation
// needs recovery, it changes nothing and returns *ops.RecoveryPendingError:
// host-wide recovery belongs to the explicit reconcile command (D16).
// The caller retains and releases the lock; this method never launches a job.
// Queued/launch-unknown records are deferred. Taking their launch fence while
// already holding the host lock would reverse the required lock order.
func (r Reconciler) RecoverAppUnderLock(ctx context.Context, lock ops.Lock, self ops.Operation) (Report, error) {
	report := Report{Outcomes: []Outcome{}}
	if lock == nil || r.Store == nil || r.Systemd == nil {
		return report, errors.New("reconcile: lock and dependencies required")
	}
	unfinished, err := r.Store.ListUnfinished(ctx)
	if err != nil {
		return report, err
	}
	own := []ops.Operation{}
	foreign := []ops.Operation{}
	for _, listed := range unfinished {
		if listed.ID == self.ID {
			continue
		}
		if listed.App == self.App {
			own = append(own, listed)
			continue
		}
		foreign = append(foreign, listed)
	}
	blockers, err := r.blockers(ctx, foreign)
	if err != nil {
		return report, err
	}
	if len(blockers) != 0 {
		return report, &ops.RecoveryPendingError{Blockers: blockers}
	}
	return r.settle(ctx, lock, nil, own, false, false, false)
}

// blockers lists foreign operations a host-wide reconcile would change now.
// Queued and launch-unknown records wait behind the held lock or for the
// launch fence, and live units are still running; neither blocks.
func (r Reconciler) blockers(ctx context.Context, foreign []ops.Operation) ([]ops.RecoveryBlockerPayload, error) {
	blockers := []ops.RecoveryBlockerPayload{}
	for _, listed := range foreign {
		op, err := r.Store.GetOperation(ctx, listed.ID)
		if err != nil {
			return nil, err
		}
		if op.State.IsTerminal() || op.State == ops.Queued || op.State == ops.LaunchUnknown {
			continue
		}
		out, _, settled, err := r.assessUnit(ctx, op)
		if err != nil {
			return nil, err
		}
		if settled && (out.Action == "running" || out.Action == "unchanged") {
			continue
		}
		blockers = append(blockers, ops.RecoveryBlockerPayload{OperationID: op.ID, App: op.App})
	}
	return blockers, nil
}

func (r Reconciler) reconcileUnderLocks(ctx context.Context, lock, launch ops.Lock, excludeID string, dry, launchOnly, skipLaunch bool) (Report, error) {
	if (!dry && lock == nil) || r.Store == nil || r.Systemd == nil {
		return Report{DryRun: dry, Outcomes: []Outcome{}}, errors.New("reconcile: lock and dependencies required")
	}
	unfinished, err := r.Store.ListUnfinished(ctx)
	if err != nil {
		return Report{DryRun: dry, Outcomes: []Outcome{}}, err
	}
	selected := make([]ops.Operation, 0, len(unfinished))
	for _, listed := range unfinished {
		if listed.ID != excludeID {
			selected = append(selected, listed)
		}
	}
	return r.settle(ctx, lock, launch, selected, dry, launchOnly, skipLaunch)
}

func (r Reconciler) settle(ctx context.Context, lock, launch ops.Lock, unfinished []ops.Operation, dry, launchOnly, skipLaunch bool) (Report, error) {
	report := Report{DryRun: dry, Outcomes: []Outcome{}}
	for _, listed := range unfinished {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		// Launcher settlement may happen without the mutation lock. Always use a
		// fresh state and compare-and-set; never overwrite another runner's outcome.
		op, err := r.Store.GetOperation(ctx, listed.ID)
		if err != nil {
			return report, err
		}
		if op.State.IsTerminal() {
			continue
		}
		launchState := op.State == ops.Queued || op.State == ops.LaunchUnknown
		if (launchOnly && !launchState) || (skipLaunch && launchState) {
			continue
		}
		if !dry && launch == nil && launchState {
			report.Outcomes = append(report.Outcomes, Outcome{OperationID: op.ID, Before: op.State, After: op.State, Action: "unchanged"})
			continue
		}
		outcome, recovery, err := r.inspect(ctx, op)
		if err != nil {
			return report, err
		}
		if !dry && outcome.Action != "running" && outcome.Action != "unchanged" {
			if recovery != nil && recovery.assessment.Action != apply.RequireRecovery {
				runErr := recovery.executor.Recover(ctx, recovery.assessment)
				current, readErr := r.Store.GetOperation(ctx, op.ID)
				if readErr != nil {
					return report, errors.Join(runErr, readErr)
				}
				outcome.After = current.State
				if current.State == ops.RecoveryRequired {
					outcome.Action, outcome.Code = "recovery_required", "recovery_required"
				}
				if runErr != nil && !current.State.IsTerminal() {
					return report, runErr
				}
			} else if op.Kind == ops.Resolve && op.PlanID == "" && outcome.After != ops.RecoveryRequired {
				if err := r.RunResolution(ctx, lock, op.ID); err != nil {
					return report, err
				}
				current, err := r.Store.GetOperation(ctx, op.ID)
				if err != nil {
					return report, err
				}
				outcome.After = current.State
			} else if isSQLiteRetireReconcileSettlement(op, outcome) || (op.Kind.IsTask() && op.State == ops.Preflight) {
				if err := r.completeTaskRecovery(ctx, op, outcome); err != nil {
					return report, err
				}
			} else if err := r.settleFailure(ctx, op, &outcome); err != nil {
				return report, err
			}
		}
		report.Outcomes = append(report.Outcomes, outcome)
	}
	return report, nil
}

// settleFailure journals reconcile's failure code and terminal state in one
// conditional write. A worker or launcher that moved the operation after it
// was inspected wins: reconcile reports that state and adds no event.
func (r Reconciler) settleFailure(ctx context.Context, op ops.Operation, outcome *Outcome) error {
	payload, _ := json.Marshal(ops.FailurePayload{Code: outcome.Code})
	err := r.Store.FailOperation(ctx, op.ID, op.State, outcome.After, ops.Event{Kind: "failure", Payload: payload})
	var conflict *ops.StateConflictError
	if !errors.As(err, &conflict) || conflict.Current == op.State {
		return err
	}
	outcome.After, outcome.Action, outcome.Code = conflict.Current, "unchanged", ""
	return nil
}

type sqliteRetireReconcileStore interface {
	ReconcileSQLiteRetire(context.Context, ops.Operation, ops.State, ops.State, string) error
}

func isSQLiteRetireKind(kind ops.Kind) bool {
	return kind == ops.SQLiteRetire || kind == ops.SQLiteRetireResolve
}

func isSQLiteRetireReconcileSettlement(op ops.Operation, outcome Outcome) bool {
	if !isSQLiteRetireKind(op.Kind) || (outcome.After != ops.RecoveryRequired && outcome.After != ops.Failed) {
		return false
	}
	return op.State == ops.Queued || op.State == ops.LaunchUnknown || op.State == ops.Preflight
}

func (r Reconciler) completeTaskRecovery(ctx context.Context, op ops.Operation, outcome Outcome) error {
	if !isSQLiteRetireKind(op.Kind) {
		return r.Store.CompleteTask(ctx, op.ID, outcome.After, ops.TaskOutcome{Error: result.Code(outcome.Code)})
	}
	retireStore, ok := r.Store.(sqliteRetireReconcileStore)
	if !ok {
		return errors.New("reconcile: sqlite retire recovery store required")
	}
	code := outcome.Code
	if code == "" {
		code = string(outcome.After)
	}
	return retireStore.ReconcileSQLiteRetire(ctx, op, op.State, outcome.After, code)
}

type continuation struct {
	executor   *apply.Executor
	assessment apply.Recovery
}

// assessUnit probes the operation's transient unit. settled reports that the
// returned outcome is final without reading the journal: the operation is
// running, deferred, or its unit is not provably dead. unitFailed reports a
// unit systemd shows as failed.
func (r Reconciler) assessUnit(ctx context.Context, op ops.Operation) (out Outcome, unitFailed, settled bool, err error) {
	out = Outcome{OperationID: op.ID, Before: op.State, After: ops.RecoveryRequired, Action: "recovery_required", Code: "recovery_required"}
	// Synchronous secret assignments are not detached deployment jobs and have
	// no plan. Never replay them through systemd or the deployment executor.
	if op.Kind == ops.SecretSet {
		if op.State == ops.Queued {
			out.After, out.Action, out.Code = op.State, "unchanged", ""
		}
		return out, false, true, nil
	}
	id, err := systemd.ParseOperationID(op.ID)
	if err != nil {
		return out, false, true, err
	}
	unit, err := systemd.ParseUnit("brine-op-" + id.String() + ".service")
	if err != nil {
		return out, false, true, err
	}
	bound := r.ProbeTimeout
	if bound <= 0 {
		bound = 5 * time.Second
	}
	probe, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	properties, showErr := r.Systemd.Show(probe, unit)
	pending, pendingErr := r.Systemd.JobPending(probe, unit)
	var missing *localexec.Error
	absent := errors.As(showErr, &missing) && missing.Kind == localexec.NotFound
	if pendingErr == nil && pending || showErr == nil && (properties.ActiveState == "active" && properties.SubState == "running" || properties.ActiveState == "activating" || properties.ActiveState == "deactivating" || pendingErr == nil && pending) {
		out.After, out.Action, out.Code = op.State, "running", ""
		return out, false, true, nil
	}
	dead := absent || showErr == nil && pendingErr == nil && !pending && (properties.ActiveState == "inactive" && properties.SubState == "dead" || properties.ActiveState == "failed" && properties.SubState == "failed" || properties.ActiveState == "active" && properties.SubState == "exited")
	if op.Kind.IsTask() && op.State == ops.Preflight && (!dead || pendingErr != nil) {
		out.After, out.Action, out.Code = op.State, "unchanged", ""
		return out, false, true, nil
	}
	unitFailed = showErr == nil && properties.ActiveState == "failed"
	return out, unitFailed, !dead, nil
}

func (r Reconciler) inspect(ctx context.Context, op ops.Operation) (Outcome, *continuation, error) {
	out, unitFailed, settled, err := r.assessUnit(ctx, op)
	if err != nil || settled {
		return out, nil, err
	}
	if op.Kind.IsTask() && op.State == ops.Preflight {
		if op.Kind == ops.RestoreTest {
			out.After, out.Action, out.Code = ops.Failed, "failed", string(result.Interrupted)
		}
		return out, nil, nil
	}
	events, err := r.events(ctx, op.ID)
	if err != nil {
		return out, nil, err
	}
	if op.Kind == ops.Resolve && op.PlanID == "" {
		source, e := r.Store.GetOperation(ctx, op.RecoveryOf)
		if e != nil || source.State != ops.RecoveryRequired || source.App != op.App || source.SecretRef != op.SecretRef || source.Kind != ops.SecretSet && source.Kind != ops.Resolve {
			return out, nil, nil
		}
		if r.SecretResolution == nil {
			return out, nil, nil
		}
		state, e := r.SecretResolution(ctx, op, events)
		if e != nil {
			return out, nil, nil
		}
		out.After = state
		out.Action = string(state)
		out.Code = ""
		if state == ops.RecoveryRequired {
			out.Code = "recovery_required"
		}
		if state == ops.Failed {
			out.Code = "executor_failed"
		}
		return out, nil, nil
	}
	launch := false
	steps := false
	for _, event := range events {
		launch = launch || event.Kind == "launch"
		steps = steps || event.Kind == "step"
	}
	if op.State == ops.Queued && !launch && !steps {
		out.After, out.Action, out.Code = ops.Failed, "failed", "launch_failed"
		return out, nil, nil
	}
	if (op.State == ops.Queued || op.State == ops.LaunchUnknown) && !steps {
		// Collected or absent transient units cannot disprove an uncertain launch.
		if unitFailed {
			out.After, out.Action, out.Code = ops.Failed, "failed", "executor_failed"
		}
		return out, nil, nil
	}
	// Interrupted recovery jobs are receipts, not deployment plans. Never replay
	// their recovery request or interpret them as a forward-effect prefix.
	if op.Kind == ops.Reconcile {
		return out, nil, nil
	}
	if r.Executor == nil && r.ExecutorFor == nil {
		return out, nil, nil
	}

	p, d, err := r.Store.LoadPlan(ctx, op.PlanID)
	if err != nil {
		return out, nil, nil
	}
	executor := r.Executor
	if r.ExecutorFor != nil {
		executor, err = r.ExecutorFor(ctx, op, p, d)
		if err != nil || executor == nil {
			return out, nil, nil
		}
	}
	var recovery apply.Recovery
	if op.Kind == ops.Resolve {
		source, e := r.Store.GetOperation(ctx, op.RecoveryOf)
		if e != nil {
			return out, nil, e
		}
		recovery, err = executor.InspectResolution(ctx, op, source, p, d, events)
	} else {
		recovery, err = executor.InspectRecovery(ctx, op, p, d, events)
	}
	if err != nil {
		return out, nil, nil
	}
	out.Action, out.Step = string(recovery.Action), recovery.Step
	switch recovery.Action {
	case apply.ResumeForward:
		out.After, out.Code = ops.Succeeded, ""
	case apply.RestorePrevious:
		out.After, out.Code = ops.RolledBack, "stale_plan"
	case apply.FinishSucceeded:
		out.After, out.Code = ops.Succeeded, ""
	}
	return out, &continuation{executor: executor, assessment: recovery}, nil
}

func (r Reconciler) events(ctx context.Context, id string) ([]ops.Event, error) {
	events := []ops.Event{}
	var cursor uint64
	for {
		page, err := r.Store.EventsAfter(ctx, id, cursor, EventPageSize)
		if err != nil {
			return nil, err
		}
		for _, event := range page {
			if event.Sequence <= cursor || ops.ValidateEvent(event) != nil {
				return nil, ops.ErrInvalidEvent
			}
			cursor = event.Sequence
			events = append(events, event)
			if len(events) > MaxEvents {
				return nil, errors.New("reconcile: journal limit exceeded")
			}
		}
		if len(page) < EventPageSize {
			return events, nil
		}
	}
}
