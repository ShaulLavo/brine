//go:build linux

package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestArchiveAbandonAtomicallyReleasesOnlyOwnFencesAndAllowsNewAttempt(t *testing.T) {
	ctx := context.Background()
	r := newRemovalFixture(t, false)
	s, p := r.fx.s, r.plan
	o := r.preparedArchive(r.claim())
	m, err := s.ReadArchiveManifest(ctx, p.ArchiveID)
	if err != nil {
		t.Fatal(err)
	}
	empty := archive.Disposition{}
	intent := archive.Disposition{ArchiveID: p.ArchiveID, Sequence: 1, Stage: archive.AbandonIntent}
	state, err := s.AdvanceArchiveDisposition(ctx, o, empty, intent)
	if err != nil {
		t.Fatal(err)
	}
	wrong := archive.Disposition{ArchiveID: p.ArchiveID, Sequence: 2, Stage: archive.Retired}
	if _, _, err = s.FinishRemoval(ctx, r.task.ID, o, state, wrong, r.guard); !errors.Is(err, ErrConflict) {
		t.Fatal("crossed disposition branches", err)
	}
	done := archive.Disposition{ArchiveID: p.ArchiveID, Sequence: 2, Stage: archive.Abandoned}
	if _, _, err = s.FinishRemoval(ctx, r.task.ID, o, state, done, r.guard); err != nil {
		t.Fatal(err)
	}
	if err = r.guard.Close(); err != nil {
		t.Fatal(err)
	}
	permit, err := s.ReadReplicaPermit(ctx, sqliteArchiveDatabase(t, p.Candidate.Databases[0]).Binding.DatabaseID)
	if err != nil || permit.FenceState != "unfenced" {
		t.Fatal("held fence after abandonment", err, permit)
	}
	retained, err := s.ReadArchiveManifest(ctx, p.ArchiveID)
	if err != nil || !reflect.DeepEqual(retained, m) {
		t.Fatal("lost preparation history", err)
	}
	if _, exists, err := s.ReadArchiveOperation(ctx, p.ID); err != nil || !exists {
		t.Fatal("released fence lost archive operation", err)
	}
	// A later removal gets a new archive identity while preserving this incarnation.
	r.fx.prepared(strings.Repeat("9", 32))
	r.savePlan()
	r.task = r.createTask(ops.SQLiteRetire, "", "")
	next := r.claim()
	if next.ID == o.ID {
		t.Fatal("abandonment prevented a later independent attempt")
	}
	if _, _, err = s.FinishRemoval(ctx, r.task.ID, o, state, done, r.guard); !errors.Is(err, ErrConflict) {
		t.Fatal("old abandonment released new ownership", err)
	}
}

func TestArchiveRetirementPreservesEvidenceAndRecreatesFreshIdentities(t *testing.T) {
	ctx := context.Background()
	r := newRemovalFixture(t, false)
	s, p := r.fx.s, r.plan
	genBefore, err := s.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	o := r.preparedArchive(r.claim())
	oldState := removalReadyToFinish(t, r, o)
	done := archive.Disposition{ArchiveID: p.ArchiveID, Sequence: oldState.Sequence + 1, Stage: archive.Retired}
	if _, _, err := s.FinishRemoval(ctx, r.task.ID, o, oldState, done, r.guard); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ArchiveCandidate(ctx, p.Candidate.App); err == nil {
		t.Fatal("retired incarnation still active")
	}
	reserved, err := s.ReserveDatabase(ctx, dataRequest())
	if err != nil {
		t.Fatal(err)
	}
	old := sqliteArchiveDatabase(t, p.Candidate.Databases[0])
	if reserved.Database.IncarnationID == old.Binding.IncarnationID || reserved.Database.DatabaseID == old.Binding.DatabaseID || reserved.Replica.BindingID == old.Binding.ReplicaBindingID || reserved.Replica.EpochID == old.Epochs[0].EpochID || reserved.Replica.RemotePrefix == old.Epochs[0].RemotePrefix || reserved.Database.RelativeDirectory == old.Binding.RelativeDirectory {
		t.Fatal("reused archived identity", reserved)
	}
	if _, _, err = s.FinishRemoval(ctx, r.task.ID, o, oldState, done, r.guard); !errors.Is(err, ErrConflict) {
		t.Fatal("stale retirement reached recreation", err)
	}
	permit, err := s.ReadReplicaPermit(ctx, old.Binding.DatabaseID)
	if err != nil || permit.FenceState != "held" {
		t.Fatal("archived startup fence released", err)
	}
	generation, err := s.Generation(ctx)
	if err != nil || generation != genBefore+1 {
		t.Fatal("retirement missing from generation", generation, genBefore, err)
	}
	read, exists, err := s.ReadArchiveDisposition(ctx, p.ArchiveID)
	if err != nil || !exists || read.Stage != archive.Retired {
		t.Fatal("retirement disposition missing", read, exists, err)
	}
	var retiredArchive string
	if err = s.db.QueryRowContext(ctx, "SELECT archive_id FROM apps WHERE id=? AND retired_at IS NOT NULL", p.Candidate.Incarnation).Scan(&retiredArchive); err != nil || retiredArchive != string(p.ArchiveID) {
		t.Fatal("retirement record missing from apps", retiredArchive, err)
	}
}

func TestArchivePublishedRetirementReleasesHeadAndInventoryForRecreation(t *testing.T) {
	ctx := context.Background()
	r := newRemovalFixture(t, false)
	s, p := r.fx.s, r.plan
	genBefore, err := s.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	o := r.preparedArchive(r.claim())
	if _, err = s.ReadWriterSchema(ctx, p.Candidate.Incarnation); !errors.Is(err, ErrConflict) {
		t.Fatal("ordinary writer bypassed archive fence", err)
	}
	if _, err = s.ReadArchiveWriterSchema(ctx, p.Candidate.Incarnation, o.ID); err != nil {
		t.Fatal("owner could not reverify declarations", err)
	}
	r.retire(o)
	if _, err = s.CurrentRelease(ctx, p.Candidate.App); !errors.Is(err, ErrNotFound) {
		t.Fatal("retired head retained", err)
	}
	inventory, err := s.InventoryState(ctx)
	if err != nil || len(inventory.Apps) != 1 || inventory.Apps[0].Status != target.Absent || len(inventory.Apps[0].RetiredPorts) != 1 || inventory.Generation != genBefore+1 {
		t.Fatal("retirement inventory not settled", inventory, err)
	}
	req := dataRequest()
	req.App = p.Candidate.App
	next, err := s.ReserveDatabase(ctx, req)
	if err != nil || next.Database.IncarnationID == p.Candidate.Incarnation {
		t.Fatal("recreation reused incarnation", err)
	}
	if _, err = s.ReleaseByID(ctx, p.Candidate.App, p.Candidate.ReleaseID); err != nil {
		t.Fatal("release history lost", err)
	}
}

func TestArchiveAbandonEveryStoredPreManifestBoundary(t *testing.T) {
	for sequence := uint64(1); sequence < 8; sequence++ {
		stage, _ := archive.StageAt(sequence)
		t.Run(string(stage), func(t *testing.T) {
			ctx := context.Background()
			r := newRemovalFixture(t, false)
			s, p := r.fx.s, r.plan
			o := r.claim()
			for o.Sequence < sequence {
				next, _ := archive.StageAt(o.Sequence + 1)
				var err error
				if next == archive.CoverageVerified {
					o, err = s.SaveArchiveCoverage(ctx, o, r.coverage())
				} else {
					o, err = s.AdvanceArchive(ctx, o, next)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			before := o
			before.Fences = append([]data.QuiescenceFence(nil), o.Fences...)
			for i := range before.Fences {
				before.Fences[i].State = data.FenceReleased
			}
			request := dataRequest()
			request.App = "other"
			unrelated, err := s.ReserveDatabase(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			foreign := holdTestFence(t, s, unrelated.Database.DatabaseID, request.App, "other-operation")
			retained, err := s.LoadArchivePlanByArchive(ctx, p.ArchiveID)
			if err != nil || !reflect.DeepEqual(retained, p) {
				t.Fatal("lost immutable plan", err)
			}
			intent := archive.Disposition{ArchiveID: p.ArchiveID, Sequence: 1, Stage: archive.AbandonIntent}
			intent, err = s.AdvanceArchiveDisposition(ctx, o, archive.Disposition{}, intent)
			if err != nil {
				t.Fatal(err)
			}
			// An interrupted abandonment resumes the same intent, never preparation.
			read, exists, err := s.ReadArchiveDisposition(ctx, p.ArchiveID)
			if err != nil || !exists || !reflect.DeepEqual(read, intent) {
				t.Fatal(err, read)
			}
			done := archive.Disposition{ArchiveID: p.ArchiveID, Sequence: 2, Stage: archive.Abandoned, CommittedAt: time.Now().UTC()}
			wrong := o
			wrong.ID = strings.Repeat("a", 32)
			if _, _, err = s.FinishRemoval(ctx, r.task.ID, wrong, intent, done, r.guard); !errors.Is(err, ErrConflict) {
				t.Fatal("foreign operation released fences", err)
			}
			own, err := s.ReadReplicaPermit(ctx, sqliteArchiveDatabase(t, p.Candidate.Databases[0]).Binding.DatabaseID)
			if err != nil || own.FenceState != "held" {
				t.Fatal("failed transaction changed fence", err)
			}
			if _, _, err = s.FinishRemoval(ctx, r.task.ID, o, intent, done, r.guard); err != nil {
				t.Fatal(err)
			}
			own, err = s.ReadReplicaPermit(ctx, sqliteArchiveDatabase(t, p.Candidate.Databases[0]).Binding.DatabaseID)
			if err != nil || own.FenceState != "unfenced" {
				t.Fatal("owned fence not released", err)
			}
			other, err := s.ReadReplicaPermit(ctx, unrelated.Database.DatabaseID)
			if err != nil || other.FenceState != "held" || len(other.Fences) != 1 || other.Fences[0] != foreign {
				t.Fatal("foreign fence changed", err)
			}
			after, exists, err := s.ReadArchiveOperation(ctx, p.ID)
			if err != nil || !exists || !reflect.DeepEqual(after, before) {
				t.Fatal("preparation history changed", err)
			}
			if _, err = s.ReadArchiveManifest(ctx, p.ArchiveID); err == nil {
				t.Fatal("invented manifest")
			}
			if _, err = s.ArchiveCandidate(ctx, p.Candidate.App); err != nil {
				t.Fatal("app remains blocked", err)
			}
		})
	}
}
