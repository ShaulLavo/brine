//go:build linux

package store

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func (r *changeFixture) stageCandidate() {
	r.t.Helper()
	construction := r.beginConstruction()
	if _, err := r.journal.RecordConstruction(r.t.Context()); err != nil {
		r.t.Fatal("construction", err)
	}
	source := r.physical.observation.Source
	dir := source.Directory
	dir.Inode = 40
	candidate := sqliteswap.CandidateSeal{Directory: dir, DB: sqliteswap.MemberSeal{Kind: sqliteswap.Regular, Device: dir.Device, Inode: 41, UID: dir.UID, GID: dir.GID, Mode: 0600, Links: 1, Size: 16384, MtimeNS: 200}, CtimeNS: 201, SHA256: strings.Repeat("f", 64)}
	staged, preserved := dir, dir
	staged.Inode, preserved.Inode = 42, 43
	o := &r.physical.observation
	construction.State = sqliteswap.ConstructionSealed
	construction.Child = sqliteswap.ConstructionChildDrained
	construction.InputPresence = sqliteswap.ConstructionAbsent
	construction.InputDirectory = sqliteprep.Location{}
	for i := range construction.Members {
		if construction.Members[i].Member.Area == sqliteswap.ConstructionInput {
			construction.Members[i].Presence = sqliteswap.ConstructionAbsent
		}
	}
	o.Construction = &construction
	o.Candidate = &candidate
	o.Layout.Candidate = &candidate
	o.Layout.StagedParent = sqliteswap.ExistingParent(staged)
	o.Layout.PreservedParent = sqliteswap.ExistingParent(preserved)
	o.Locations.Staged = sqliteswap.ObserveCandidate(o.Layout.StagedParent, candidate)
	o.Locations.Preserved = sqliteswap.ObserveAbsent(o.Layout.PreservedParent)
	o.Durability = SQLiteChangeSynced
	o.CandidateSchema = data.SQLiteSchemaObservation{DatabaseID: r.manifest.Facts.DatabaseID, State: data.VerifiedSchema, Marker: r.manifest.Destination.Marker, CatalogSHA256: r.manifest.Destination.CatalogSHA256, ObservedAt: time.Now().UTC()}
	if _, err := r.journal.Settle(r.t.Context(), sqliteswap.Staged); err != nil {
		r.t.Fatal("staged", err)
	}
	o.Construction = nil
}
func (r *changeFixture) installCandidate() data.ReplicaBinding {
	r.t.Helper()
	r.stageCandidate()
	if _, err := r.journal.Intent(r.t.Context(), sqliteswap.PreserveIntent); err != nil {
		r.t.Fatal("preserve intent", err)
	}
	o := &r.physical.observation
	o.Locations.Live = sqliteswap.ObserveAbsent(o.Layout.LiveParent)
	o.Locations.Preserved = sqliteswap.ObserveBundle(o.Layout.PreservedParent, o.Source)
	if _, err := r.journal.Settle(r.t.Context(), sqliteswap.Preserved); err != nil {
		r.t.Fatal("preserved", err)
	}
	if _, err := r.journal.Intent(r.t.Context(), sqliteswap.PromoteIntent); err != nil {
		r.t.Fatal("promote intent", err)
	}
	o.Locations.Live = sqliteswap.ObserveCandidate(o.Layout.LiveParent, *o.Candidate)
	o.Locations.Staged = sqliteswap.ObserveAbsent(o.Layout.StagedParent)
	if _, err := r.journal.Settle(r.t.Context(), sqliteswap.Promoted); err != nil {
		r.t.Fatal("promoted", err)
	}
	if _, err := r.journal.Intent(r.t.Context(), sqliteswap.UnitsIntent); err != nil {
		r.t.Fatal("units intent", err)
	}
	permit, err := r.fx.s.ReadReplicaPermit(r.t.Context(), r.manifest.Facts.DatabaseID)
	if err != nil {
		r.t.Fatal(err)
	}
	next := permit.Replica
	next.EpochID, next.RemotePrefix = r.manifest.NewEpoch, r.manifest.NewPrefix
	next.ConfigContent = "dbs: [new-epoch]\n"
	next.ConfigSHA256 = sqliteHash([]byte(next.ConfigContent))
	next.ConfigFile = filepath.Join(r.fx.s.dir, "replication", string(next.BindingID), "configs", next.ConfigSHA256+".yml")
	next.UnitSHA256 = strings.Repeat("7", 64)
	access, _, err := readSQLiteEpochAccess(r.t.Context(), r.fx.s.db, o.NewPrefix.AccessID)
	if err != nil {
		r.t.Fatal(err)
	}
	next.CredentialVersion = access.Version
	next.CredentialFile = filepath.Join(r.fx.s.dir, "credentials", "s3", next.Destination.CredentialRef, "v"+strconv.FormatUint(next.CredentialVersion, 10)+".env")
	o.UnitSHA256 = next.UnitSHA256
	o.ConstructionAbsent = true
	if _, err = r.journal.Settle(r.t.Context(), sqliteswap.UnitsInstalled); err != nil {
		r.t.Fatal("units installed", err)
	}
	return next
}
func TestSQLiteChangeEpochActivationAndOverlay(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	during, err := r.fx.s.ReadReplicaPermit(t.Context(), r.manifest.Facts.DatabaseID)
	if err != nil || during.SourceSettled {
		t.Fatal("pending attempt settled", err)
	}
	next := r.installCandidate()
	if err = r.fx.s.CommitReplicaBinding(t.Context(), next); err == nil {
		t.Fatal("legacy commit changed epoch")
	}
	receipt, err := r.journal.Complete(t.Context(), next, SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1})
	if err != nil {
		t.Fatal("forward completion", err)
	}
	after, err := r.fx.s.ReadReplicaPermit(t.Context(), next.DatabaseID)
	if err != nil || !after.SourceSettled || !after.AllowsReplica(next.BindingID, next.EpochID, next.ConfigSHA256) || after.AllowsReplica(during.Replica.BindingID, during.Replica.EpochID, during.Replica.ConfigSHA256) {
		t.Fatal("epoch permits", after, err)
	}
	overlay, err := r.fx.s.ReadPreparationEvidence(t.Context(), next.DatabaseID)
	if err != nil || overlay.DirectoryInode != r.physical.observation.Candidate.Directory.Inode {
		t.Fatal("overlay", overlay, err)
	}
	var original string
	if err = r.fx.s.db.QueryRowContext(t.Context(), "SELECT json_extract(canonical,'$.directory_inode') FROM data_allocations WHERE database_id=?", next.DatabaseID).Scan(&original); err != nil || original != "9" {
		t.Fatal("rewrote historical allocation", original, err)
	}
	readback, err := r.fx.s.ReadSQLiteChangeOutcome(t.Context(), receipt.OperationID)
	if err != nil || readback == nil {
		t.Fatal("lost completion readback", err)
	}
	if _, err = r.journal.Complete(t.Context(), next, SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1}); err == nil {
		t.Fatal("second activation accepted")
	}
	credential, err := r.fx.s.CredentialReceipt(t.Context(), next.BindingID, next.CredentialVersion)
	if err != nil || credential.EpochID != next.EpochID || credential.ChangeReviewID != r.planID {
		t.Fatal("qualified delivery", err)
	}
}

func TestSQLiteChangeEpochMovedPredecessorRefuses(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := r.installCandidate()
	if _, err := r.fx.s.db.ExecContext(t.Context(), "DROP TRIGGER data_sqlite_epochs_no_update; UPDATE data_sqlite_epochs SET predecessor=? WHERE epoch_id=?", prepID("e"), r.manifest.NewEpoch); err != nil {
		t.Fatal(err)
	}
	state, err := r.fx.s.ReadSQLiteChangeAttempt(t.Context(), r.op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.journal.admitEpoch(t.Context(), r.fx.s.db, state, next, r.physical.observation.NewPrefix.AccessID, r.fx.s.changeNow()); err == nil {
		t.Fatal("moved predecessor passed admission")
	}
	if _, err = r.journal.Complete(t.Context(), next, SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1}); err == nil {
		t.Fatal("moved predecessor activated")
	}
	if r.fx.count("SELECT count(*) FROM data_sqlite_change_completions") != 0 {
		t.Fatal("predecessor refusal settled")
	}
}
