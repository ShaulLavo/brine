//go:build linux

package store

import (
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
)

func operationInventoryApp(t *testing.T, state target.ControlInventory) target.ControlApp {
	t.Helper()
	for _, app := range state.Apps {
		if app.Name == "hello" {
			return app
		}
	}
	t.Fatal("hello missing from control", state.Apps)
	return target.ControlApp{}
}

// requireHead reports whether a read attaches hello's committed UDP head as Known.
func requireHead(t *testing.T, state target.ControlInventory, err error, want bool, create plan.Plan) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	app := operationInventoryApp(t, state)
	attached := app.Status == target.KnownStatus && app.UDP != nil && app.UDP.PlanID == create.Hash && app.PortReservation != nil
	if attached != want {
		t.Fatalf("committed head attached=%v, want %v: %+v", attached, want, app)
	}
}

func removalObservation(t *testing.T) (*Store, ops.Operation, plan.Plan, ops.Operation, plan.Plan) {
	t.Helper()
	s := openTest(t)
	in := udpStoreInput(t)
	created, create := saveUDPOperation(t, s, in, "create")
	if err := s.PrepareUDP(t.Context(), created.ID, create); err != nil {
		t.Fatal(err)
	}
	advanceRemoval(t, s, created.ID)
	head := udpStoredRelease(t, created, create, in.Desired)
	if err := s.CommitRelease(t.Context(), create.App, head); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(t.Context(), created.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	state, err := s.InventoryState(t.Context())
	requireHead(t, state, err, true, create)
	in = udpCommittedInput(t, s, in, head)
	removal, err := plan.BuildRemove(in)
	if err != nil || removal.Kind != plan.Update {
		t.Fatal(removal.Conflicts, err)
	}
	removing := saveBuiltUDPOperation(t, s, removal, in.Desired, "remove")

	return s, created, create, removing, removal
}

func TestOperationInventoryStateExemptsOnlyTheObservingFamily(t *testing.T) {
	s, created, create, removing, removal := removalObservation(t)

	state, err := s.InventoryState(t.Context())
	requireHead(t, state, err, false, create)
	if app := operationInventoryApp(t, state); app.Status != target.Unknown {
		t.Fatal("ordinary read lost the unfinished removal", app)
	}
	state, err = s.OperationInventoryState(t.Context(), removing.ID, removal.Hash)
	requireHead(t, state, err, true, create)

	for _, tc := range []struct{ name, id, plan string }{
		{"empty observer", "", removal.Hash},
		{"empty plan", removing.ID, ""},
		{"unknown operation", "01unknownoperation", removal.Hash},
		{"another plan", removing.ID, create.Hash},
		{"finished operation of the head", created.ID, removal.Hash},
		{"finished operation with its correct plan", created.ID, create.Hash},
	} {
		if _, err := s.OperationInventoryState(t.Context(), tc.id, tc.plan); err == nil {
			t.Fatal(tc.name, "was accepted as the observing operation")
		}
	}

	// The same plan accepted twice is still a concurrent, foreign mutation.
	twin, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: removal.Hash}, "udp-test", "remove-twin")
	if err != nil {
		t.Fatal(err)
	}
	state, err = s.OperationInventoryState(t.Context(), removing.ID, removal.Hash)
	requireHead(t, state, err, false, create)
	if err = s.SetOperationState(t.Context(), twin.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}
	global, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Reconcile}, "udp-test", "global")
	if err != nil {
		t.Fatal(err)
	}
	state, err = s.OperationInventoryState(t.Context(), removing.ID, removal.Hash)
	requireHead(t, state, err, false, create)
	if err = s.SetOperationState(t.Context(), global.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}

	// A resolution observes for its whole recovery chain, never for a sibling.
	for _, state := range []ops.State{ops.Preflight, ops.RecoveryRequired} {
		if err = s.SetOperationState(t.Context(), removing.ID, state); err != nil {
			t.Fatal(err)
		}
	}
	resolving, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, RecoveryOf: removing.ID, PlanID: removal.Hash}, "udp-test", "resolve")
	if err != nil {
		t.Fatal(err)
	}
	state, err = s.OperationInventoryState(t.Context(), resolving.ID, removal.Hash)
	requireHead(t, state, err, true, create)
	state, err = s.InventoryState(t.Context())
	requireHead(t, state, err, false, create)
}

func TestOperationInventoryRejectsFailedRootWithItsCorrectPlan(t *testing.T) {
	s, _, _, removing, removal := removalObservation(t)
	if err := s.SetOperationState(t.Context(), removing.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OperationInventoryState(t.Context(), removing.ID, removal.Hash); err == nil {
		t.Fatal("failed observer accepted with its stored plan")
	}
}

func TestOperationInventoryRejectsFailedResolverOverUnresolvedRemoval(t *testing.T) {
	s, _, create, removing, removal := removalObservation(t)
	if err := s.SetOperationState(t.Context(), removing.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	resolver, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, RecoveryOf: removing.ID, PlanID: removal.Hash}, "udp-test", "terminal-resolver")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(t.Context(), resolver.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}
	state, err := s.InventoryState(t.Context())
	requireHead(t, state, err, false, create)
	if _, err := s.OperationInventoryState(t.Context(), resolver.ID, removal.Hash); err == nil {
		t.Fatal("failed resolver accepted over unresolved removal")
	}
}

// addSecondUDPApp commits another UDP app next to hello and keeps both running.
func addSecondUDPApp(t *testing.T, s *Store) {
	t.Helper()
	in := udpStoreInput(t)
	head, err := s.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	in = udpCommittedInput(t, s, in, head)
	in.Desired.Name, in.Desired.Domains = "other", []spec.Domain{"other.example.com"}
	in.Desired.UDP.Grant.App = "other"
	in.Desired.UDP.Grant.HostPorts = policy.PortRange{Min: 4434, Max: 4434}
	op, p := saveUDPOperation(t, s, in, "create-other")
	if err := s.PrepareUDP(t.Context(), op.ID, p); err != nil {
		t.Fatal(err)
	}
	advanceUDPOpToCommitting(t, s, op.ID)
	if err := s.CommitRelease(t.Context(), p.App, udpStoredRelease(t, op, p, in.Desired)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperationState(t.Context(), op.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
}

// An operation hides its app's committed head until it is settled, not forever.
// Only a settled successor settles a recovery_required receipt.
func TestInventoryHidesTheCommittedHeadOnlyWhileUnsettled(t *testing.T) {
	s, _, create, removing, _ := removalObservation(t)
	if err := s.SetOperationState(t.Context(), removing.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}
	addSecondUDPApp(t, s)
	expect := func(step, want string) {
		t.Helper()
		state, err := s.InventoryState(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		visible := []string{}
		for _, app := range state.Apps {
			if app.Status == target.KnownStatus && app.UDP != nil && app.PortReservation != nil {
				visible = append(visible, app.Name)
			}
		}
		if got := strings.Join(visible, " "); got != want {
			t.Fatalf("%s: visible heads %q, want %q", step, got, want)
		}
	}
	start := func(intent ops.Intent, key string) ops.Operation {
		t.Helper()
		op, _, err := s.CreateOperation(t.Context(), intent, "udp-test", key)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	move := func(op ops.Operation, states ...ops.State) {
		t.Helper()
		for _, state := range states {
			if err := s.SetOperationState(t.Context(), op.ID, state); err != nil {
				t.Fatal(err)
			}
		}
	}

	expect("nothing pending", "hello other")
	source := start(ops.Intent{Kind: ops.Deploy, PlanID: create.Hash}, "interrupted")
	expect("open deploy", "other")
	move(source, ops.Preflight, ops.RecoveryRequired)
	expect("unresolved deploy", "other")
	first := start(ops.Intent{Kind: ops.Resolve, PlanID: create.Hash, RecoveryOf: source.ID}, "resolve-1")
	expect("open resolve", "other")
	move(first, ops.Preflight, ops.RecoveryRequired)
	expect("unresolved resolve", "other")
	second := start(ops.Intent{Kind: ops.Resolve, PlanID: create.Hash, RecoveryOf: first.ID}, "resolve-2")
	move(second, ops.Preflight, ops.Preparing, ops.RollingBack, ops.RolledBack)
	expect("settled family", "hello other")
	next := start(ops.Intent{Kind: ops.Deploy, PlanID: create.Hash}, "next")
	expect("new deploy after a settled family", "other")
	move(next, ops.Failed)

	global := start(ops.Intent{Kind: ops.Reconcile}, "reconcile")
	expect("open reconcile", "")
	move(global, ops.Preflight, ops.RecoveryRequired)
	expect("finished reconcile", "hello other")

	if _, err := s.db.Exec(`INSERT INTO operations(id,requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,input,input_hash)
		SELECT 'unreadable',requester,'unreadable',state,created_at,updated_at,'sqlite_prepare',app,'',CAST('{}' AS BLOB),'changed' FROM operations WHERE id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	expect("unreadable receipt", "other")
}

// A rolled back sibling settles the receipts, not the UDP move that another
// resolve of the same deploy still holds.
func TestInventoryHidesTheCommittedHeadWhileASiblingHoldsAUDPMove(t *testing.T) {
	s, _, create, removing, _ := removalObservation(t)
	if err := s.SetOperationState(t.Context(), removing.ID, ops.Failed); err != nil {
		t.Fatal(err)
	}
	head, err := s.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	in := udpCommittedInput(t, s, udpStoreInput(t), head)
	in.Desired.UDP.Grant.HostPorts = policy.PortRange{Min: 4434, Max: 4434}
	source, moved := saveUDPOperation(t, s, in, "move")
	resolve := func(key string) ops.Operation {
		t.Helper()
		op, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, PlanID: moved.Hash, RecoveryOf: source.ID}, "udp-test", key)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	move := func(op ops.Operation, states ...ops.State) {
		t.Helper()
		for _, state := range states {
			if err := s.SetOperationState(t.Context(), op.ID, state); err != nil {
				t.Fatal(err)
			}
		}
	}
	move(source, ops.Preflight, ops.RecoveryRequired)
	holder := resolve("holder")
	move(holder, ops.Preflight, ops.Preparing)
	if err := s.PrepareUDP(t.Context(), holder.ID, moved); err != nil {
		t.Fatal(err)
	}
	move(holder, ops.RecoveryRequired)
	move(resolve("sibling"), ops.Preflight, ops.Preparing, ops.RollingBack, ops.RolledBack)
	requireUDPState(t, s, holder, moved, "prepared")
	state, err := s.InventoryState(t.Context())
	requireHead(t, state, err, false, create)
}
