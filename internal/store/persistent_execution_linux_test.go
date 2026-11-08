//go:build linux

package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
)

func persistentDeploy(t *testing.T, s *Store, p plan.Plan, key string) Operation {
	t.Helper()
	op, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, prepRequester, key)
	if err != nil {
		t.Fatal(err)
	}
	return op
}
func persistentState(t *testing.T, s *Store, id string, states ...ops.State) {
	t.Helper()
	for _, state := range states {
		if err := s.SetOperationState(t.Context(), id, state); err != nil {
			t.Fatal(err)
		}
	}
}
func persistentStep(t *testing.T, s *Store, id, step, outcome string) {
	t.Helper()
	raw, _ := json.Marshal(ops.StepPayload{Step: step, Outcome: outcome})
	if _, err := s.AppendEvent(t.Context(), id, ops.Event{Kind: "step", Payload: raw}); err != nil {
		t.Fatal(err)
	}
}
func persistentResolve(t *testing.T, s *Store, p plan.Plan, parent Operation, key string) Operation {
	t.Helper()
	persistentState(t, s, parent.ID, ops.RecoveryRequired)
	op, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: parent.ID}, prepRequester, key)
	if err != nil {
		t.Fatal(err)
	}
	return op
}
func persistentContext(executor, source Operation) data.PersistentExecution {
	return data.PersistentExecution{ExecutingOperationID: executor.ID, SourceOperationID: source.ID}
}
func persistentRecoveryFixture(t *testing.T) (sqliteRootStoreFixture, plan.Plan, Operation, Operation) {
	t.Helper()
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	p := sqliteRootDeploymentFixture(t, f)
	o := persistentDeploy(t, f.s, p, "original")
	persistentState(t, f.s, o.ID, ops.Preflight)
	persistentStep(t, f.s, o.ID, "preflight", "intent")
	persistentStep(t, f.s, o.ID, "preflight", "completed")
	r := persistentResolve(t, f.s, p, o, "resolver")
	return f, p, o, r
}
func persistentFreshQualification(t *testing.T, f sqliteRootStoreFixture, p plan.Plan, o, r Operation) data.SQLiteRootQualification {
	t.Helper()
	persistentState(t, f.s, r.ID, ops.Preflight, ops.Preparing)
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	execution := persistentContext(r, o)
	allowed, err := f.s.SQLiteRootQualificationProducer(t.Context(), execution, p, f.d)
	if err != nil || !allowed {
		t.Fatal("genuine fresh producer refused", err)
	}
	q, err := f.s.RecordSQLiteDeploymentQualification(t.Context(), execution, f.receipt.DatabaseID, sqliteRootFreshObservation(f))
	if err != nil {
		t.Fatal(err)
	}
	if q.OperationID != r.ID || q.SourceOperationID != o.ID {
		t.Fatal("probe ownership lost", q)
	}
	return q
}

func TestPersistentExecutionLiveInspectionAndOwnedProducer(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	execution := persistentContext(r, o)
	for _, state := range []ops.State{ops.Queued, ops.LaunchUnknown} {
		persistentState(t, f.s, r.ID, state)
		b, err := f.s.ReadPersistentPreparationBasis(t.Context(), execution, p, f.d)
		if err != nil || b.Attempted() {
			t.Fatal("live untouched inspection", state, b, err)
		}
	}
	before, err := f.s.EventsAfter(t.Context(), r.ID, 0, 1024)
	if err != nil {
		t.Fatal(err)
	}
	q := persistentFreshQualification(t, f, p, o, r)
	if q.ProbeIntentSequence <= uint64(len(before)) {
		t.Fatal("adopted prefix used as probe intent")
	}
	recorded, err := f.s.ReadPersistentPreparationBasis(t.Context(), execution, p, f.d)
	if err != nil || recorded.ProducerOperationID() != r.ID || recorded.IntentSequence() != q.ProbeIntentSequence || recorded.IntentSHA256() != q.ProbeIntentSHA256 {
		t.Fatal("owned basis", recorded, err)
	}
	raw, _ := q.CanonicalBytes()
	again, err := f.s.RecordSQLiteDeploymentQualification(t.Context(), execution, f.receipt.DatabaseID, q.Observation)
	canonical, _ := again.CanonicalBytes()
	if err != nil || !bytes.Equal(raw, canonical) {
		t.Fatal("lost acknowledgement changed result", err)
	}
	changed := q.Observation
	changed.DirectoryKey.HandleHex = "2202030405060708"
	if _, err = f.s.RecordSQLiteDeploymentQualification(t.Context(), execution, f.receipt.DatabaseID, changed); err == nil {
		t.Fatal("changed duplicate accepted")
	}
	r2 := persistentResolve(t, f.s, p, r, "resolver-two")
	b, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r2, o), p, f.d)
	if err != nil || b.ProducerOperationID() != r.ID {
		t.Fatal("copied prefix became a new producer", b, err)
	}
	if _, err = f.s.ReadSQLiteRootQualification(t.Context(), r.ID, f.receipt.DatabaseID); err != nil {
		t.Fatal("terminal producer history", err)
	}
	persistentState(t, f.s, r2.ID, ops.Preflight, ops.Preparing)
	persistentStep(t, f.s, r2.ID, "prepare_data", "intent")
	if allowed, err := f.s.SQLiteRootQualificationProducer(t.Context(), persistentContext(r2, o), p, f.d); err == nil || allowed {
		t.Fatal("inherited intent became fresh authority", err)
	}
	if _, err = f.s.RecordSQLiteDeploymentQualification(t.Context(), persistentContext(r2, o), f.receipt.DatabaseID, sqliteRootFreshObservation(f)); err == nil {
		t.Fatal("inherited observation relabeled")
	}
}

func TestPersistentExecutionFreshSecondResolverAndFailedSibling(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	persistentState(t, f.s, r.ID, ops.Failed)
	sibling, _, err := f.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: o.ID}, prepRequester, "accepted-after-failed")
	if err != nil {
		t.Fatal(err)
	}
	r2 := persistentResolve(t, f.s, p, sibling, "fresh-r2")
	q := persistentFreshQualification(t, f, p, o, r2)
	if q.OperationID == r.ID || q.OperationID == sibling.ID {
		t.Fatal("wrong producer")
	}
	if _, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r2, sibling), p, f.d); err == nil {
		t.Fatal("intermediate accepted as founding deploy")
	}
}

func TestPersistentExecutionScopeRefusals(t *testing.T) {
	for _, name := range []string{"zero", "source", "requester", "app", "plan", "target", "policy", "runtime", "secret", "action", "receipt", "prefix", "cycle", "live-branch", "success-branch"} {
		t.Run(name, persistentScopeRefusal)
	}
}
func persistentScopeRefusal(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	execution := persistentContext(r, o)
	name := t.Name()[strings.LastIndex(t.Name(), "/")+1:]
	switch name {
	case "zero":
		execution = data.PersistentExecution{}
	case "source":
		execution.SourceOperationID = f.operation.ID
	case "target":
		p.Target.ID = "crossed"
	case "policy":
		p.PolicyHash = "sha256:" + strings.Repeat("c", 64)
	case "runtime":
		p.Runtime = &data.RuntimeIdentity{UID: 20001, GID: 20001}
	case "action":
		p.Lifecycle = plan.RemoveApp
	case "requester":
		persistentState(t, f.s, r.ID, ops.Failed)
		foreign, _, err := f.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Resolve, PlanID: p.Hash, RecoveryOf: o.ID}, "foreign-requester", "foreign-requester")
		if err != nil {
			t.Fatal(err)
		}
		execution.ExecutingOperationID = foreign.ID
	case "app", "plan", "secret", "cycle":
		persistentCorruptOperation(t, f.s, r, o, name)
	case "receipt", "prefix":
		persistentCorruptPrefix(t, f.s, r, name)
	case "live-branch", "success-branch":
		persistentCompetingBranch(t, f.s, r, name)
	}
	if _, err := f.s.ReadPersistentPreparationBasis(t.Context(), execution, p, f.d); err == nil {
		t.Fatal("crossed persistent context accepted")
	}
	var count int
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM data_sqlite_root_qualifications WHERE operation_id=?", r.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("refusal produced qualification", err)
	}
}
func persistentCorruptOperation(t *testing.T, s *Store, r, o Operation, name string) {
	t.Helper()
	field, value := "requester", "foreign"
	switch name {
	case "app":
		field, value = "app", "foreign"
	case "plan":
		field, value = "plan_id", o.ID
	case "secret":
		field, value = "secret_ref", "foreign"
	case "cycle":
		field, value = "recovery_of", r.ID
	}
	if name == "plan" {
		value = o.PlanID + "crossed"
	}
	if name == "secret" {
		if _, err := s.db.ExecContext(t.Context(), "DROP TRIGGER operation_identity; UPDATE operations SET plan_id=NULL,secret_ref='foreign' WHERE id=?", r.ID); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := s.db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF; DROP TRIGGER operation_identity"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE operations SET "+field+"=? WHERE id=?", value, r.ID); err != nil {
		t.Fatal(err)
	}
}
func persistentCorruptPrefix(t *testing.T, s *Store, r Operation, name string) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), "DROP TRIGGER events_no_update"); err != nil {
		t.Fatal(err)
	}
	seq, raw := 1, `{"operation_id":"crossed"}`
	if name == "prefix" {
		seq, raw = 2, `{"step":"preflight","outcome":"intent","code":"interrupted"}`
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE events SET payload=? WHERE operation_id=? AND seq=?", []byte(raw), r.ID, seq); err != nil {
		t.Fatal(err)
	}
}
func persistentCompetingBranch(t *testing.T, s *Store, r Operation, name string) {
	t.Helper()
	state := ops.Queued
	if name == "success-branch" {
		state = ops.Succeeded
	}
	if _, err := s.db.ExecContext(t.Context(), "DROP INDEX unresolved_source"); err != nil {
		t.Fatal(err)
	}
	_, err := s.db.ExecContext(t.Context(), `INSERT INTO operations SELECT id||'competing',plan_id,requester,idempotency_key||'competing',?,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?`, state, r.ID)
	if err != nil {
		t.Fatal(err)
	}
}

func TestPersistentExecutionUnknownAndTerminalHistory(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	persistentState(t, f.s, r.ID, ops.Preflight, ops.Preparing)
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	persistentStep(t, f.s, r.ID, "prepare_data", "unknown")
	r2 := persistentResolve(t, f.s, p, r, "unknown-r2")
	b, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r2, o), p, f.d)
	if err != nil || b.ProducerOperationID() != r.ID {
		t.Fatal("missing result erased attempt", err)
	}
	if _, err = f.s.ReadSQLiteRootQualification(t.Context(), r.ID, f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(o, o), p, f.d); err == nil {
		t.Fatal("terminal original accepted as live executor")
	}
	if _, err = f.s.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID); err != nil {
		t.Fatal("exact original allocation history lost", err)
	}
}

func TestPersistentExecutionQualifiedResolverCommit(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	fx := &prepFixture{t: t, s: f.s, reserved: ReservedDatabase{Database: f.proposal.Database, Replica: f.proposal.Replica}}
	fx.commitReplica()
	q := persistentFreshQualification(t, f, p, o, r)
	if _, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal("uncommitted resolver selected", err)
	}
	release := sqliteRootRelease(p, r.ID)
	if err := f.s.CommitRelease(t.Context(), p.App, release); err == nil {
		t.Fatal("Preparing was treated as Committing")
	}
	persistentStep(t, f.s, r.ID, "prepare_data", "completed")
	persistentState(t, f.s, r.ID, ops.Starting, ops.Checking, ops.Committing)
	if err := f.s.CommitRelease(t.Context(), p.App, release); err == nil {
		t.Fatal("missing owned commit intent accepted")
	}
	persistentStep(t, f.s, r.ID, "commit", "intent")
	if err := f.s.CommitRelease(t.Context(), p.App, release); err != nil {
		t.Fatal("fresh resolver commit", err)
	}
	// Deliberately no outer commit completion or success, as on lost acknowledgement.
	h, err := f.s.ReadSQLiteStorageHistory(t.Context(), f.receipt.DatabaseID)
	if err != nil || h.RootQualification.OperationID != r.ID || h.RootQualification.SourceOperationID != o.ID {
		t.Fatal("fresh resolver baseline selection", err)
	}
	if err = f.s.CommitRelease(t.Context(), p.App, release); err != nil {
		t.Fatal("exact commit readback", err)
	}
	r2 := persistentResolve(t, f.s, p, r, "post-commit-r2")
	if _, err = f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r2, o), p, f.d); err != nil {
		t.Fatal(err)
	}
	read, err := f.s.ReadSQLiteReleaseRootQualification(t.Context(), p.App, r.ID, f.receipt.DatabaseID)
	raw, _ := q.CanonicalBytes()
	actual, _ := read.CanonicalBytes()
	if err != nil || !bytes.Equal(raw, actual) {
		t.Fatal("historical exact release changed", err)
	}
	if _, err = f.s.ReadSQLiteRootQualification(t.Context(), r2.ID, f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal("later resolver borrowed baseline", err)
	}
}

func TestPersistentExecutionDepthBound(t *testing.T) {
	f, p, o, current := persistentRecoveryFixture(t)
	for i := 0; i < 62; i++ {
		current = persistentResolve(t, f.s, p, current, fmt.Sprintf("depth-%d", i))
	}
	if _, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(current, o), p, f.d); err != nil {
		t.Fatal("64-operation chain refused", err)
	}
	current = persistentResolve(t, f.s, p, current, "overflow")
	if _, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(current, o), p, f.d); err == nil {
		t.Fatal("65-operation chain accepted")
	}
}

func TestPersistentExecutionCopiedTimestampsAndTruncatedPrefix(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER events_no_update; UPDATE events SET created_at='2000-01-01T00:00:00Z' WHERE operation_id=? AND kind='step'", r.ID); err != nil {
		t.Fatal(err)
	}
	if b, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r, o), p, f.d); err != nil || b.Attempted() {
		t.Fatal("copied timestamps treated as owned probe time", err)
	}
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER events_no_delete; DELETE FROM events WHERE operation_id=? AND seq=3", r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r, o), p, f.d); err == nil {
		t.Fatal("truncated adoption accepted")
	}
}

func TestPersistentExecutionAdoptionEventBound(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	p := sqliteRootDeploymentFixture(t, f)
	o := persistentDeploy(t, f.s, p, "bounded-journal")
	persistentState(t, f.s, o.ID, ops.Preflight)
	tx, err := f.s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for range 4096 {
		if _, err = appendEvent(t.Context(), tx, o.ID, ops.Event{Kind: "step", Payload: []byte(`{"step":"preflight","outcome":"intent"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := persistentResolve(t, f.s, p, o, "bounded-resolver")
	if b, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r, o), p, f.d); err != nil || b.Attempted() {
		t.Fatal("4096-event copied prefix refused", err)
	}
	// An appended owned event crosses the same filtered-event bound even though
	// it could otherwise be a fresh, pending preparation under this resolver.
	persistentState(t, f.s, r.ID, ops.Preflight, ops.Preparing)
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	if _, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r, o), p, f.d); err == nil {
		t.Fatal("4097-event prefix accepted")
	}
}

func TestPersistentExecutionResolverRollbackIsNotForwardCommit(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	persistentFreshQualification(t, f, p, o, r)
	persistentStep(t, f.s, r.ID, "prepare_data", "completed")
	persistentState(t, f.s, r.ID, ops.Starting, ops.Checking, ops.Committing)
	persistentStep(t, f.s, r.ID, "rollback_start", "intent")
	persistentStep(t, f.s, r.ID, "commit", "intent")
	if err := f.s.CommitRelease(t.Context(), p.App, sqliteRootRelease(p, r.ID)); err == nil {
		t.Fatal("rollback history counted as forward commit")
	}
}

func TestPersistentExecutionQualifiedCommitRequiresOwnedPreparationCompletion(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	persistentFreshQualification(t, f, p, o, r)
	persistentState(t, f.s, r.ID, ops.Starting, ops.Checking, ops.Committing)
	persistentStep(t, f.s, r.ID, "commit", "intent")
	if err := f.s.CommitRelease(t.Context(), p.App, sqliteRootRelease(p, r.ID)); err == nil {
		t.Fatal("unfinished preparation became a forward commit")
	}
}

func TestPersistentExecutionFreshProbeRequiresOwnPendingStep(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	persistentState(t, f.s, r.ID, ops.Preflight, ops.Preparing)
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	persistentStep(t, f.s, r.ID, "stage_unit", "intent")
	if allowed, err := f.s.SQLiteRootQualificationProducer(t.Context(), persistentContext(r, o), p, f.d); err == nil || allowed {
		t.Fatal("another pending step supplied preparation authority")
	}
}

func TestPersistentExecutionRepeatedIntentKeepsFirstAndNeverQualifiesFresh(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	persistentState(t, f.s, r.ID, ops.Preflight, ops.Preparing)
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	e := persistentContext(r, o)
	first, err := f.s.ReadPersistentPreparationBasis(t.Context(), e, p, f.d)
	if err != nil {
		t.Fatal(err)
	}
	persistentStep(t, f.s, r.ID, "prepare_data", "unknown")
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	again, err := f.s.ReadPersistentPreparationBasis(t.Context(), e, p, f.d)
	if err != nil || !again.RequiresCursorContinuation() || again.ProducerOperationID() != r.ID || again.IntentSequence() != first.IntentSequence() || again.IntentSHA256() != first.IntentSHA256() {
		t.Fatal("first producer/intent changed", again, err)
	}
	if fresh, err := f.s.SQLiteRootQualificationProducer(t.Context(), e, p, f.d); err == nil || fresh {
		t.Fatal("repeat admitted fresh probes", err)
	}
	if _, err = f.s.RecordSQLiteDeploymentQualification(t.Context(), e, f.receipt.DatabaseID, sqliteRootFreshObservation(f)); err == nil {
		t.Fatal("missing qualification became replay authority")
	}
	persistentStep(t, f.s, r.ID, "prepare_data", "completed")
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	if _, err = f.s.ReadPersistentPreparationBasis(t.Context(), e, p, f.d); err == nil {
		t.Fatal("completed preparation gained replay exception")
	}
}

func TestPersistentExecutionOwnedSettlementKeepsInheritedIntent(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	persistentState(t, f.s, r.ID, ops.Preflight, ops.Preparing)
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	first, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r, o), p, f.d)
	if err != nil {
		t.Fatal(err)
	}
	persistentStep(t, f.s, r.ID, "prepare_data", "unknown")
	r2 := persistentResolve(t, f.s, p, r, "settling-resolver")
	persistentState(t, f.s, r2.ID, ops.Preflight, ops.Preparing)
	// Recover may settle the copied intent without issuing a new owned intent.
	persistentStep(t, f.s, r2.ID, "prepare_data", "completed")
	basis, err := f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r2, o), p, f.d)
	if err != nil || basis.ProducerOperationID() != r.ID || basis.IntentSequence() != first.IntentSequence() || basis.IntentSHA256() != first.IntentSHA256() {
		t.Fatal("settlement relabeled inherited preparation", err)
	}
	persistentStep(t, f.s, r2.ID, "prepare_data", "intent")
	if _, err = f.s.ReadPersistentPreparationBasis(t.Context(), persistentContext(r2, o), p, f.d); err == nil {
		t.Fatal("successful inherited preparation gained replay exception")
	}
}

func TestPersistentExecutionRepeatedIntentRetainsQualificationHistory(t *testing.T) {
	f, p, o, r := persistentRecoveryFixture(t)
	original := persistentFreshQualification(t, f, p, o, r)
	persistentStep(t, f.s, r.ID, "prepare_data", "unknown")
	persistentStep(t, f.s, r.ID, "prepare_data", "intent")
	read, err := f.s.ReadSQLiteRootQualification(t.Context(), r.ID, f.receipt.DatabaseID)
	before, _ := original.CanonicalBytes()
	after, _ := read.CanonicalBytes()
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("continuation replaced first probe history", err)
	}
	persistentStep(t, f.s, r.ID, "prepare_data", "completed")
	if _, err = f.s.ReadSQLiteRootQualification(t.Context(), r.ID, f.receipt.DatabaseID); err != nil {
		t.Fatal("settled repeated history lost first probe", err)
	}
}
