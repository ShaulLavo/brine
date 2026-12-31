package apply

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

var rollbackSteps = []string{"rollback_quiesce", "check_compatibility", "rollback_route", "rollback_unit", "rollback_reload", "rollback_start", "rollback_check", "rollback_udp_check", "rollback_udp", "revert_udp"}

// repeatableRollbackSteps may run again after a failed or unknown outcome. A
// restore validates and reloads again from whichever generation is current.
// Starting a stopped service and probing health repeat no finished change.
var repeatableRollbackSteps = []string{"rollback_route", "rollback_start", "rollback_check"}

// unsettledPublication reports a publication after which Caddy may serve either
// generation. Compensation did not start, because it needs unchanged files.
func unsettledPublication(step stepPayload) bool {
	return step.Step == "publish_route" && step.Outcome == "failed" && step.Code == "rollback_failed"
}

func rolledBackEvents(events []Event) bool {
	return slices.ContainsFunc(events, func(event Event) bool {
		var step stepPayload
		return event.Kind == "step" && json.Unmarshal(event.Payload, &step) == nil && (slices.Contains(rollbackSteps, step.Step) || unsettledPublication(step))
	})
}

// rollbackHistory is a journal prefix that ends inside a rollback, or right
// before one that a publication needs.
type rollbackHistory struct {
	// boundary is the forward step that the rollback started from.
	boundary           string
	started, published bool
	completed          map[string]bool
	last               stepPayload
}

// readRollback accepts only the step order that fail produces for this plan.
func readRollback(events []Event, p plan.Plan, d policy.Desired) (rollbackHistory, bool) {
	h := rollbackHistory{completed: map[string]bool{}}
	forward := deploymentSteps(p, d)
	index, undone := 0, 0
	var path []string
	for _, event := range events {
		if event.Kind != "step" {
			continue
		}
		var step stepPayload
		if ops.ValidateEvent(event) != nil || json.Unmarshal(event.Payload, &step) != nil {
			return h, false
		}
		h.last = step
		if !slices.Contains(rollbackSteps, step.Step) {
			if path != nil || index >= len(forward) || step.Step != forward[index] {
				return h, false
			}
			h.boundary = step.Step
			h.published = h.published || unsettledPublication(step)
			if step.Outcome == "completed" {
				h.published = h.published || step.Step == "publish_route"
				index++
			}
			continue
		}
		if path == nil {
			at, start := slices.Index(forward, h.boundary), slices.Index(forward, "start_unit")
			// A refused writer permit fails start_unit before anything starts.
			h.started = at > start || at == start && step.Step == "rollback_quiesce"
			path = h.path(p, forward)
		}
		if undone >= len(path) || step.Step != path[undone] {
			return h, false
		}
		if step.Outcome != "completed" {
			continue
		}
		if step.Step == "check_compatibility" && !slices.Contains([]string{"stateless_compatible", "compatibility_verified"}, step.Code) {
			return h, false
		}
		h.completed[step.Step] = true
		undone++
	}
	h.started = h.started || unsettledPublication(h.last)
	return h, path != nil || unsettledPublication(h.last)
}

func (h rollbackHistory) path(p plan.Plan, forward []string) []string {
	at := slices.Index(forward, h.boundary)
	if at < slices.Index(forward, "quiesce_old") {
		return []string{"revert_udp"}
	}
	path := []string{}
	if h.started {
		path = append(path, "rollback_quiesce")
	}
	if h.started && p.Kind != plan.Create {
		path = append(path, "check_compatibility")
	}
	if h.published {
		path = append(path, "rollback_route")
	}
	if at >= slices.Index(forward, "install_unit") {
		path = append(path, "rollback_unit", "rollback_reload")
	}
	if p.Kind != plan.Create {
		path = append(path, "rollback_start", "rollback_check")
	}
	if p.UDP != nil {
		path = append(path, "rollback_udp_check")
	}
	if udpPreparationNeeded(p) {
		path = append(path, "rollback_udp")
	}
	return path
}

// inspectRollback continues a rollback after its last finished step. Every
// finished step is proven again from live state and never repeated. An unknown
// or failed step continues only when repeating it is safe.
func (e *Executor) inspectRollback(ctx context.Context, op Operation, p plan.Plan, d policy.Desired, events []Event, r Recovery) (Recovery, error) {
	if op.State.IsTerminal() || p.Hash != op.PlanID || !desiredMatches(p, d) || len(p.Conflicts) != 0 || p.Image.ManifestDigest.Value == nil || e.Facts == nil || e.Releases == nil || e.Units == nil || e.Systemd == nil || e.Podman == nil || e.Health == nil {
		return r, nil
	}
	h, valid := readRollback(events, p, d)
	r.Step = h.last.Step
	if !valid || h.last.Outcome != "completed" && !slices.Contains(repeatableRollbackSteps, h.last.Step) && !unsettledPublication(h.last) {
		return r, nil
	}
	x := &execution{executor: e, id: op.ID, plan: p, desired: d, state: op.State, recoveryRollback: h.completed, writerStartOwners: r.resolutionOwners}
	r.execution = x
	forward := deploymentSteps(p, d)
	at := slices.Index(forward, h.boundary)
	evidence, cancel := context.WithTimeout(ctx, e.effectTimeout())
	defer cancel()
	var err error
	x.facts, err = e.Facts.Read(evidence, FactsPurposeRecovery)
	if err != nil {
		return r, err
	}
	if !x.decisionCurrent() {
		return r, nil
	}
	x.previous, x.hasPrevious, err = e.Releases.CurrentRelease(evidence, p.App)
	if err != nil {
		return r, err
	}
	if (p.Kind == plan.Create) == x.hasPrevious {
		return r, nil
	}
	if known, err := x.loadPrevious(evidence); err != nil || !known {
		return r, err
	}
	if x.unit, err = quadlet.Render(d, p, *p.Image.ManifestDigest.Value); err != nil {
		return r, nil
	}
	if x.service, err = systemd.ParseUnit(p.App + ".service"); err != nil {
		return r, nil
	}
	x.quiesced = x.hasPrevious && at >= slices.Index(forward, "quiesce_old")
	x.installed = at >= slices.Index(forward, "install_unit")
	x.started = h.started
	if !x.rollbackUnitObserved() || !x.rollbackRouteObserved(evidence, h) {
		return r, nil
	}
	if !x.rollbackWriterObserved(ctx, evidence, &r) {
		return r, nil
	}
	r.Action = RestorePrevious
	return r, nil
}

// decisionCurrent reports whether the policy, target and generation are still
// the ones that the plan was approved with.
func (x *execution) decisionCurrent() bool {
	p, in := x.plan, x.facts.Input
	return in.Desired.PolicyHash == p.PolicyHash && in.Desired.PolicyVersion == p.PolicyVersion &&
		p.ObservedGeneration.Status == target.KnownStatus && p.ObservedGeneration.Value != nil && in.State.Generation == *p.ObservedGeneration.Value &&
		reflect.DeepEqual(p.Target, in.State.Target)
}

// loadPrevious loads the exact input of the release that a rollback restores.
func (x *execution) loadPrevious(ctx context.Context) (bool, error) {
	if !x.hasPrevious {
		return true, nil
	}
	if x.executor.Plans == nil {
		return false, nil
	}
	previous, desired, err := x.executor.Plans.LoadPlan(ctx, x.previous.PlanID)
	if err != nil {
		return false, err
	}
	if previous.Hash != x.previous.PlanID || !desiredMatches(previous, desired) || desired.Health.StartupDeadlineSeconds < 1 || desired.Health.StartupDeadlineSeconds > spec.MaxStartupDeadlineSeconds {
		return false, nil
	}
	x.previousDesired = desired
	return true, nil
}

func (x *execution) rollbackUnitObserved() bool {
	hash, known := observedUnitHash(x.facts, x.plan.App, x.unit.Name())
	if !known {
		return false
	}
	if x.installed && !x.recoveryRollback["rollback_unit"] {
		return hash != "" && (hash == x.unit.Hash() || hash == x.previousUnitHash())
	}
	return hash == x.previousUnitHash()
}

// rollbackRouteObserved requires the committed route on disk. A published route
// that was not restored yet needs both of its generations unchanged.
func (x *execution) rollbackRouteObserved(ctx context.Context, h rollbackHistory) bool {
	if !h.published || h.completed["rollback_route"] {
		return x.verifyRoutingFacts() == nil
	}
	routes, ok := x.executor.Routes.(RouteRecovery)
	if !ok {
		return false
	}
	installed, previous, err := routes.Interrupted(ctx, x.facts.Routing, x.plan, x.desired)
	if err != nil {
		return false
	}
	x.route, x.facts.Routing, x.published = installed, previous, true
	return true
}

// rollbackWriterObserved settles manager jobs and compares the writer with the
// finished steps. A start with an unknown outcome counts as finished only when
// the restored release runs and is healthy.
func (x *execution) rollbackWriterObserved(ctx, evidence context.Context, r *Recovery) bool {
	writer := x.waitWriter(evidence)
	completed := x.recoveryRollback
	if completed["rollback_start"] {
		return writer == writerRunning
	}
	if r.Step == "rollback_start" && writer == writerRunning {
		if x.reconcileUnknown(ctx, r.Step) != applied {
			return false
		}
		completed["rollback_start"] = true
		r.resolved = true
		return true
	}
	if completed["rollback_quiesce"] || x.quiesced && !x.started {
		return writer == writerStopped
	}
	return writer == writerStopped || writer == writerRunning
}
