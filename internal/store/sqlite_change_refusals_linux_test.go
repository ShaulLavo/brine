//go:build linux

package store

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func TestSQLiteChangeClaimObservationRefusals(t *testing.T) {
	cases := map[string]func(*changeFixture){
		"writer":  func(r *changeFixture) { r.physical.observation.Host.WritersStopped = false },
		"job":     func(r *changeFixture) { r.physical.observation.Host.JobsAbsent = false },
		"owner":   func(r *changeFixture) { r.physical.observation.Host.Owned = false },
		"replica": func(r *changeFixture) { r.physical.observation.Host.Replica = sqliteprep.Running },
		"schema":  func(r *changeFixture) { r.physical.observation.Host.Schema.Marker = "foreign" },
		"stopped": func(r *changeFixture) { r.physical.observation.Stopped.DB.MtimeNS++ },
		"prefix":  func(r *changeFixture) { r.physical.observation.NewPrefix.Prefix += "foreign/" },
		"access":  func(r *changeFixture) { r.physical.observation.NewPrefix.AccessID = strings.Repeat("a", 64) },
		"target":  func(r *changeFixture) { r.cap.target = strings.Repeat("b", 64) },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) { testChangeClaimObservationRefusal(t, edit) })
	}
}
func testChangeClaimObservationRefusal(t *testing.T, edit func(*changeFixture)) {
	r := newChangeFixture(t)
	edit(r)
	if _, err := r.journal.Claim(t.Context()); err == nil {
		t.Fatal("unqualified observation claimed")
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_attempts") != 0 || r.fx.count("SELECT count(*) FROM data_sqlite_point_consumers WHERE preparation_id=?", r.manifest.Safety.PreparationID) != 0 {
		t.Fatal("refusal left a claim")
	}
}
func TestSQLiteChangeAtomicClaimRace(t *testing.T) {
	r := newChangeFixture(t)
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go claimSQLiteChangeRace(r, start, results, &wait)
	}
	close(start)
	wait.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		}
	}
	if wins != 1 || r.fx.count("SELECT count(*) FROM data_sqlite_change_attempts") != 1 || r.fx.count("SELECT count(*) FROM data_sqlite_change_events") != 1 {
		t.Fatal("claim race", wins)
	}
}
func claimSQLiteChangeRace(r *changeFixture, start <-chan struct{}, results chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	<-start
	_, err := r.journal.Claim(context.Background())
	results <- err
}
func TestSQLiteChangeSecondHandleRevisionExclusion(t *testing.T) {
	r := newChangeFixture(t)
	before, err := r.fx.s.ReadReplicaPermit(t.Context(), r.manifest.Facts.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	after := before.Replica
	after.ConfigContent = "dbs: [cadence]\n"
	after.ConfigSHA256 = sqliteHash([]byte(after.ConfigContent))
	after.ConfigFile = filepath.Join(r.fx.s.dir, "replication", string(after.BindingID), "configs", after.ConfigSHA256+".yml")
	after.UnitSHA256 = strings.Repeat("9", 64)
	revision := data.ReplicaRevision{ID: "sha256:" + strings.Repeat("8", 64), App: r.fx.app, Before: before.Replica, After: after, Stage: data.RevisionStored}
	if revision.Validate() != nil {
		t.Fatal("invalid control revision")
	}
	if _, err = r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = r.cap.Close(); err != nil {
		t.Fatal(err)
	}
	if err = r.physical.guard.Release(); err != nil {
		t.Fatal(err)
	}
	second, err := OpenContext(t.Context(), r.fx.s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	if err = second.WriteReplicaRevision(t.Context(), "", revision); err == nil {
		t.Fatal("released process locks bypassed durable exclusion")
	}
}
func TestSQLiteChangePendingRevisionPreventsClaim(t *testing.T) {
	r := newChangeFixture(t)
	before, err := r.fx.s.ReadReplicaPermit(t.Context(), r.manifest.Facts.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	after := before.Replica
	after.ConfigContent = "dbs: [stored]\n"
	after.ConfigSHA256 = sqliteHash([]byte(after.ConfigContent))
	after.ConfigFile = filepath.Join(r.fx.s.dir, "replication", string(after.BindingID), "configs", after.ConfigSHA256+".yml")
	after.UnitSHA256 = strings.Repeat("9", 64)
	revision := data.ReplicaRevision{ID: "sha256:" + strings.Repeat("8", 64), App: r.fx.app, Before: before.Replica, After: after, Stage: data.RevisionStored}
	if err = r.fx.s.WriteReplicaRevision(t.Context(), "", revision); err != nil {
		t.Fatal("control pending revision", err)
	}
	if _, err = r.journal.Claim(t.Context()); err == nil {
		t.Fatal("plan-to-claim revision race admitted")
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_attempts") != 0 {
		t.Fatal("failed claim survived rollback")
	}
}
func TestSQLiteChangeForeignStoreAndReleasedGuardRefuse(t *testing.T) {
	r := newChangeFixture(t)
	other := openTest(t)
	if _, err := other.BindSQLiteChangeSource(t.Context(), r.op.ID, r.physical.guard, r.physical, r.pol, r.manifest.Facts.TargetSHA256); err == nil {
		t.Fatal("foreign guard accepted")
	}
	if err := r.physical.guard.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.journal.Claim(t.Context()); err == nil {
		t.Fatal("released host guard accepted")
	}
}
func TestSQLiteChangePreserveRequiresRecordedCandidate(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.stageCandidate()
	r.physical.observation.Locations.Staged = sqliteswap.ObserveAbsent(r.physical.observation.Layout.StagedParent)
	if _, err := r.journal.Intent(t.Context(), sqliteswap.PreserveIntent); err == nil {
		t.Fatal("preserve authorized a missing candidate")
	}
}
