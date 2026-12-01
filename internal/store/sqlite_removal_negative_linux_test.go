//go:build linux

package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

func TestSQLiteRetireClaimRefusesCrossedAuthorityWithoutRows(t *testing.T) {
	for _, name := range []string{"requester", "input", "plan", "policy", "target", "credential", "location", "expiry", "changed_source", "closed", "arbitrary"} {
		t.Run(name, func(t *testing.T) { checkRemovalClaimNegative(t, name) })
	}
}

func checkRemovalClaimNegative(t *testing.T, name string) {
	r := newRemovalFixture(t, false)
	r.preflight()
	r.hold()
	p, task, hold := r.plan, r.task.ID, archive.SourceHold(r.guard)
	ref := p.Removal.Points[0]
	switch name {
	case "requester":
		id, _ := data.NewID()
		op, _, err := r.fx.s.CreateOperation(t.Context(), ops.Intent{Kind: ops.SQLiteRetire, App: r.fx.app, SecretRef: r.task.SecretRef}, "deploy:"+strings.Repeat("c", 64), id)
		if err != nil {
			t.Fatal(err)
		}
		if err = r.fx.s.TransitionOperation(t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
			t.Fatal(err)
		}
		task = op.ID
	case "input":
		if _, err := r.fx.s.db.ExecContext(t.Context(), "UPDATE operations SET secret_ref=? WHERE id=?", strings.Repeat("f", 64), task); err != nil {
			t.Fatal(err)
		}
	case "plan":
		p.ID = "sha256:" + strings.Repeat("e", 64)
	case "policy":
		req := dataRequest()
		req.App, req.PolicyHash = r.fx.app, "sha256:"+strings.Repeat("e", 64)
		if _, err := r.fx.s.ReserveDatabase(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	case "target":
		r.guard.authority.Load().target = "sha256:" + strings.Repeat("c", 64)
	case "credential":
		if _, err := r.fx.s.db.ExecContext(t.Context(), "UPDATE secrets SET artifact=CAST(json_set(CAST(artifact AS TEXT),'$.version',2) AS BLOB) WHERE database_id=? AND kind='active_credential'", r.fx.reserved.Database.DatabaseID); err != nil {
			t.Fatal(err)
		}
	case "location":
		if _, err := r.fx.s.db.ExecContext(t.Context(), "UPDATE databases SET allocation=CAST(json_set(CAST(allocation AS TEXT),'$.directory_inode',999) AS BLOB) WHERE id=?", ref.DatabaseID); err != nil {
			t.Fatal(err)
		}
	case "expiry":
		expired := *p.Removal
		expired.ExpiresAt = p.CreatedAt.Add(-time.Second)
		p.Removal = &expired
		p.ID, _ = p.Fingerprint()
	case "changed_source":
		r.changeWAL()
	case "closed":
		_ = r.guard.Close()
	case "arbitrary":
		hold = arbitraryRemovalHold{}
	}
	if _, err := r.fx.s.ClaimRemoval(t.Context(), p, task, hold); err == nil {
		t.Fatal("crossed authority admitted", name)
	}
	if r.fx.count("SELECT count(*) FROM operations WHERE archive_id IS NOT NULL") != 0 || r.fx.count("SELECT count(*) FROM plans WHERE kind=? AND id=? AND json_extract(CAST(canonical AS TEXT),'$.consumer') IS NOT NULL", sqlitePrepPlanKind, sqlitePrepKey(ref.PreparationID)) != 0 {
		t.Fatal("refusal left a partial claim")
	}
}

type arbitraryRemovalHold struct{}

func (arbitraryRemovalHold) Recheck(context.Context) error { return nil }
func (arbitraryRemovalHold) Close() error                  { return nil }

func TestSQLiteRetireCompetitionAndGenericCompletionRefuse(t *testing.T) {
	r := newRemovalFixture(t, false)
	r.preflight()
	other := r.createTask(ops.SQLiteRetire, "", "")
	if err := r.fx.s.TransitionOperation(t.Context(), other.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	r.hold()
	if _, err := r.fx.s.ClaimRemoval(t.Context(), r.plan, r.task.ID, r.guard); err == nil {
		t.Fatal("competing preflight task admitted")
	}
	if err := r.fx.s.FailUnclaimedSQLiteRetire(t.Context(), other, "conflict"); err != nil {
		t.Fatal(err)
	}
	o, err := r.fx.s.ClaimRemoval(t.Context(), r.plan, r.task.ID, r.guard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.fx.s.ClaimRemoval(t.Context(), r.plan, r.task.ID, r.guard); err == nil {
		t.Fatal("second claim admitted")
	}
	if err = r.fx.s.FailUnclaimedSQLiteRetire(t.Context(), r.task, "conflict"); err == nil {
		t.Fatal("claimed task failed as unclaimed")
	}
	for _, state := range []ops.State{ops.Failed, ops.Succeeded} {
		if err = r.fx.s.CompleteTask(t.Context(), r.task.ID, state, ops.TaskOutcome{Error: "conflict"}); err == nil {
			t.Fatal("generic task completion bypassed joins", state)
		}
	}
	r.abandon(o)
}

func TestSQLiteRetireAbandonRechecksInsideFinalTransaction(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "before", true: "precommit"}[late], func(t *testing.T) { checkRemovalAbandonChange(t, late) })
	}
}

func checkRemovalAbandonChange(t *testing.T, late bool) {
	r := newRemovalFixture(t, false)
	o := r.claim()
	old, err := r.fx.s.AdvanceArchiveDisposition(t.Context(), o, archive.Disposition{}, archive.Disposition{ArchiveID: r.plan.ArchiveID, Sequence: 1, Stage: archive.AbandonIntent})
	if err != nil {
		t.Fatal(err)
	}
	if !late {
		r.changeWAL()
	}
	calls := 0
	r.hosts[0].onCall = func(name string) {
		if name == "recheck" {
			calls++
		}
		if late && calls == 3 {
			r.changeWAL()
		}
	}
	_, _, err = r.fx.s.FinishRemoval(t.Context(), r.task.ID, o, old, archive.Disposition{ArchiveID: r.plan.ArchiveID, Sequence: 2, Stage: archive.Abandoned}, r.guard)
	if err == nil {
		t.Fatal("changed WAL released original fence")
	}
	if r.fx.count("SELECT count(*) FROM events WHERE kind=?", archiveCompletionEvent) != 0 {
		t.Fatal("abandon partially committed")
	}
	ref := r.plan.Removal.Points[0]
	assertSQLiteFenceProtected(t, r.fx, ref.Fence)
}

func TestSQLiteRetireAbandonDoesNotNeedRemoteCredentials(t *testing.T) {
	r := newRemovalFixture(t, false)
	o := r.claim()
	if _, err := r.fx.s.db.ExecContext(t.Context(), "UPDATE secrets SET artifact=CAST(json_set(CAST(artifact AS TEXT),'$.expires_at','2000-01-01T00:00:00Z') AS BLOB) WHERE kind='active_credential'"); err != nil {
		t.Fatal(err)
	}
	receipt := r.abandon(o)
	r.assertSuccess(receipt)
}

func TestSQLiteRetireConsumerRawSQLAndProtectedReadCorruption(t *testing.T) {
	r := newRemovalFixture(t, false)
	r.preflight()
	ref := r.plan.Removal.Points[0]
	r.hold()
	if _, err := r.fx.s.ClaimRemoval(t.Context(), r.plan, r.task.ID, r.guard); err != nil {
		t.Fatal(err)
	}
	rec, _, _, err := readSQLitePrepRecord(t.Context(), r.fx.s.db, ref.PreparationID)
	if err != nil || rec.Consumer == nil {
		t.Fatal("missing preparation consumer", err)
	}
	rec.Consumer.Requester = "deploy:" + strings.Repeat("b", 64)
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.fx.s.db.ExecContext(t.Context(), "UPDATE plans SET canonical=?,content_hash=? WHERE id=? AND kind=?", raw, digest(raw), sqlitePrepKey(ref.PreparationID), sqlitePrepPlanKind); err != nil {
		t.Fatal(err)
	}
	if _, err = readSQLitePreparation(t.Context(), r.fx.s.db, ref.PreparationID); err == nil {
		t.Fatal("protected reader trusted crossed consumer despite complete SQL rows")
	}
}

func TestSQLiteRetireImmutableMappingsRefuseReplaceUpdateDelete(t *testing.T) {
	r := newRemovalFixture(t, false)
	o := r.claim()
	receipt := r.abandon(o)
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fx.s.CompleteTask(t.Context(), r.task.ID, ops.Succeeded, ops.TaskOutcome{Receipt: raw}); !errors.Is(err, ErrConflict) {
		t.Fatal("generic success overwrote protected success", err)
	}
	r.assertSuccess(receipt)
}

func TestSQLiteRemovalGuardRejectsForeignClosedAndDuplicateSources(t *testing.T) {
	r := newRemovalFixture(t, false)
	r.hold()
	child, err := r.guard.Child(r.fx.reserved.Database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = child.HoldSource(t.Context()); err == nil {
		t.Fatal("second lifetime capability minted")
	}
	foreign := newPrepFixture(t)
	foreignGuard, err := foreign.s.AcquireSQLiteMutationGuard(t.Context(), foreign.reserved.Database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreignGuard.Release() }()
	foreignHold, err := foreignGuard.HoldSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreignHold.Release() }()
	source := &prepSource{guard: &prepGuard{host: newPrepHostStopped(foreign), guard: foreignGuard}, hold: foreignHold}
	if err = r.guard.AttachSource(t.Context(), r.fx.reserved.Database.DatabaseID, source); err == nil {
		t.Fatal("foreign source attached")
	}
	if err = child.source.Load().Release(); err != nil {
		t.Fatal(err)
	}
	if err = r.guard.Recheck(t.Context()); err == nil {
		t.Fatal("closed child admitted")
	}
}

func TestSQLiteRetireClaimComparesOriginalBundleNotNewHoldBaseline(t *testing.T) {
	r := newRemovalFixture(t, false)
	r.fx.bundle.WAL.Inode++
	r.preflight()
	r.hold()
	if _, err := r.fx.s.ClaimRemoval(t.Context(), r.plan, r.task.ID, r.guard); err == nil {
		t.Fatal("newly observed changed WAL replaced the protected preparation bundle")
	}
}

func TestSQLiteRetireClosedChildCannotFinishRetirement(t *testing.T) {
	r := newRemovalFixture(t, false)
	o := r.preparedArchive(r.claim())
	old := removalReadyToFinish(t, r, o)
	if err := r.guard.children[0].guard.source.Load().Release(); err != nil {
		t.Fatal(err)
	}
	_, _, err := r.fx.s.FinishRemoval(t.Context(), r.task.ID, o, old, archive.Disposition{ArchiveID: r.plan.ArchiveID, Sequence: old.Sequence + 1, Stage: archive.Retired}, r.guard)
	if err == nil {
		t.Fatal("closed child finished retirement")
	}
}

func TestSQLiteRetireDirectContinuationExpiresAtFiveMinutes(t *testing.T) {
	r := newRemovalFixture(t, false)
	o := r.preparedArchive(r.claim())
	old := removalReadyToFinish(t, r, o)
	after := time.Now().UTC().Add(6 * time.Minute)
	r.fx.s.removalClock = func() time.Time { return after }
	_, _, err := r.fx.s.FinishRemoval(t.Context(), r.task.ID, o, old, archive.Disposition{ArchiveID: r.plan.ArchiveID, Sequence: old.Sequence + 1, Stage: archive.Retired}, r.guard)
	if err == nil {
		t.Fatal("direct continuation bypassed fresh-restore recovery")
	}
}

func removalReadyToFinish(t *testing.T, r *removalFixture, o archive.Operation) archive.Disposition {
	t.Helper()
	old := archive.Disposition{}
	for i, stage := range []archive.DispositionStage{archive.CleanupIntent, archive.RuntimeRetired, archive.RenameIntent, archive.Renamed} {
		var err error
		old, err = r.fx.s.AdvanceArchiveDisposition(t.Context(), o, old, archive.Disposition{ArchiveID: r.plan.ArchiveID, Sequence: uint64(i + 1), Stage: stage})
		if err != nil {
			t.Fatal(err)
		}
	}
	return old
}

func TestSQLiteRetireFreshTTLDoesNotResetOriginalAges(t *testing.T) {
	for _, name := range []string{"backup", "verification"} {
		t.Run(name, func(t *testing.T) { checkRemovalOriginalAge(t, name) })
	}
}

func checkRemovalOriginalAge(t *testing.T, name string) {
	backup, verified := uint32(1), uint32(300)
	if name == "verification" {
		backup, verified = 86400, 1
	}
	r := newRemovalFixtureBounds(t, false, true, backup, verified)
	r.preflight()
	r.hold()
	at := r.plan.CreatedAt.Add(2 * time.Second)
	r.fx.s.removalClock = func() time.Time { return at }
	if !at.Before(r.plan.Removal.Points[0].ExpiresAt) {
		t.Fatal("fixture TTL is not fresh")
	}
	if _, err := r.fx.s.ClaimRemoval(t.Context(), r.plan, r.task.ID, r.guard); err == nil {
		t.Fatal("fresh TTL reset original source age", name)
	}
}

func TestSQLiteRemovalCandidateRejectsExpiredConsumedAndUnsettledPoints(t *testing.T) {
	for _, name := range []string{"expired", "consumed", "unrelated_fence"} {
		t.Run(name, func(t *testing.T) { checkRemovalCandidateNegative(t, name) })
	}
}

func checkRemovalCandidateNegative(t *testing.T, name string) {
	r := newRemovalFixtureMode(t, false, name != "unrelated_fence")
	switch name {
	case "expired":
		after := r.plan.Removal.Points[0].ExpiresAt.Add(time.Second)
		r.fx.s.removalClock = func() time.Time { return after }
	case "consumed":
		o := r.claim()
		r.abandon(o)
		_ = r.guard.Close()
	case "unrelated_fence":
		holdTestFence(t, r.fx.s, r.fx.reserved.Database.DatabaseID, r.fx.app, "unrelated-owner")
	}
	if _, _, err := r.fx.s.RemovalCandidate(t.Context(), r.fx.app); err == nil {
		t.Fatal("unavailable point admitted", name)
	}
}

func TestSQLiteRemovalCandidateRefusesClaimedPreparationWithoutPoint(t *testing.T) {
	fx := newPrepFixture(t)
	host := newPrepHost(fx, true)
	journal := &faultJournal{SQLitePreparationJournal: fx.journal(), before: sqliteprep.Verified}
	if _, _, err := fx.prepare(host, journal, prepID("1"), ""); err == nil {
		t.Fatal("fault did not interrupt before point")
	}
	if _, _, err := fx.s.RemovalCandidate(t.Context(), fx.app); err == nil {
		t.Fatal("recovery-required preparation without point admitted")
	}
}

func TestSQLiteRetireProtectedReadRejectsCrossedTaskInputClaimCompletion(t *testing.T) {
	for _, name := range []string{"task", "input", "claim", "completion"} {
		t.Run(name, func(t *testing.T) { checkRemovalReadCorruption(t, name) })
	}
}

func checkRemovalReadCorruption(t *testing.T, name string) {
	r := newRemovalFixture(t, false)
	r.abandon(r.claim())
	switch name {
	case "task":
		if _, err := r.fx.s.db.ExecContext(t.Context(), "UPDATE operations SET requester=? WHERE id=?", "deploy:"+strings.Repeat("c", 64), r.task.ID); err != nil {
			t.Fatal(err)
		}
	case "input":
		if _, err := r.fx.s.db.ExecContext(t.Context(), "UPDATE operations SET input=CAST(json_set(CAST(input AS TEXT),'$.app','other') AS BLOB) WHERE id=?", r.task.ID); err != nil {
			t.Fatal(err)
		}
	case "claim":
		attempt, err := readArchiveAttemptByArchive(t.Context(), r.fx.s.db, r.plan.ArchiveID)
		if err != nil || len(attempt.Claims) == 0 {
			t.Fatal(err)
		}
		attempt.Claims[0].OriginalFenceOwner = "other"
		raw, err := json.Marshal(archiveClaimRecord{Fences: attempt.Fences, Claims: attempt.Claims})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.fx.s.db.ExecContext(t.Context(), "UPDATE operations SET archive_claim=? WHERE id=?", raw, attempt.TaskOperationID); err != nil {
			t.Fatal(err)
		}
	case "completion":
		attempt, err := readArchiveAttemptByArchive(t.Context(), r.fx.s.db, r.plan.ArchiveID)
		if err != nil {
			t.Fatal(err)
		}
		comp, err := readArchiveCompletion(t.Context(), r.fx.s.db, attempt.TaskOperationID)
		if err != nil || comp == nil {
			t.Fatal(err)
		}
		comp.CompletingOperationID = r.fx.preparation(r.plan.Removal.Points[0].PreparationID).intent.Task.OperationID
		raw, err := json.Marshal(*comp)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.fx.s.db.ExecContext(t.Context(), "UPDATE events SET payload=? WHERE operation_id=? AND kind=?", raw, attempt.TaskOperationID, archiveCompletionEvent); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := r.fx.s.ReadSQLiteRetireSuccess(t.Context(), r.task); err == nil {
		t.Fatal("crossed protected join trusted by success reader", name)
	}
}

func TestSQLiteRemovalGuardPartialLifetimeFailureCleansOwnedResources(t *testing.T) {
	r := newRemovalFixture(t, true)
	ids := []data.DatabaseID{r.databases[0].reserved.Database.DatabaseID, r.databases[1].reserved.Database.DatabaseID}
	slices.Sort(ids)
	var first, second *prepFixture
	for _, database := range r.databases {
		if database.reserved.Database.DatabaseID == ids[0] {
			first = database
		} else {
			second = database
		}
	}
	foreign, err := replication.AcquireLifetimeLock(t.Context(), filepath.Join(r.fx.s.dir, "replica-locks", string(second.reserved.Replica.BindingID)+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreign.Release() }()
	r.guard, err = r.fx.s.AcquireSQLiteRemovalGuard(t.Context(), ids)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.guard.Close() })
	r.attach(first)
	child, err := r.guard.Child(ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if _, err = child.HoldSource(t.Context()); err == nil {
		t.Fatal("foreign lifetime lock did not refuse")
	}
	if err = r.guard.Close(); err != nil {
		t.Fatal(err)
	}
	held, err := replication.AcquireLifetimeLock(t.Context(), filepath.Join(r.fx.s.dir, "replica-locks", string(first.reserved.Replica.BindingID)+".lock"))
	if err != nil {
		t.Fatal("owned lifetime lock leaked after partial failure", err)
	}
	if err = held.Release(); err != nil {
		t.Fatal(err)
	}
	host, err := r.fx.s.AcquireHostLock(t.Context())
	if err != nil {
		t.Fatal("outer host lock leaked", err)
	}
	if err = host.Release(); err != nil {
		t.Fatal(err)
	}
	if held, err = replication.AcquireLifetimeLock(t.Context(), filepath.Join(r.fx.s.dir, "replica-locks", string(second.reserved.Replica.BindingID)+".lock")); err == nil {
		_ = held.Release()
		t.Fatal("cleanup released the foreign owner's lifetime lock")
	}
}
