//go:build linux

package store

import (
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"testing"

	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func (r *changeFixture) beginConstruction() sqliteswap.ConstructionObservation {
	r.t.Helper()
	event, err := r.journal.Intent(r.t.Context(), sqliteswap.StageIntent)
	if err != nil {
		r.t.Fatal(err)
	}
	o := &r.physical.observation
	loc := o.Source.Directory
	stagedParent, staged, inputParent, input := loc, loc, loc, loc
	stagedParent.Inode, staged.Inode, inputParent.Inode, input.Inode = 42, 40, 44, 45
	o.Layout.StagedParent = sqliteswap.ExistingParent(stagedParent)
	o.Locations.Staged = sqliteswap.LocationObservation{}
	record := sqliteswap.ConstructionRecord{OperationID: r.op.ID, DatabaseID: r.manifest.Facts.DatabaseID, StageIntentSHA256: event.SHA256(), StageIntentSequence: event.Sequence(), BudgetSHA256: changeBudgetHash(r.manifest.Budget), StagedParent: stagedParent, StagedDirectory: staged, InputParent: inputParent, InputDirectory: input, Members: []sqliteswap.ConstructionMember{{Area: sqliteswap.ConstructionInput, Name: string(r.fx.reserved.Database.Filename), Device: loc.Device, Inode: 46}, {Area: sqliteswap.ConstructionInput, Name: string(r.fx.reserved.Database.Filename) + "-shm", Device: loc.Device, Inode: 47}, {Area: sqliteswap.ConstructionStaged, Name: string(r.fx.reserved.Database.Filename), Device: loc.Device, Inode: 41}}}
	raw, err := sqliteswap.EncodeConstructionRecord(record, r.fx.reserved.Database.Filename)
	if err != nil {
		r.t.Fatal(err)
	}
	c := sqliteswap.ConstructionObservation{RecordSHA256: sqliteHash(raw), Record: record, State: sqliteswap.Constructing, Child: sqliteswap.ConstructionChildDrained, StagedParent: stagedParent, StagedDirectory: staged, StagedPresence: sqliteswap.ConstructionPresent, InputParent: inputParent, InputDirectory: input, InputPresence: sqliteswap.ConstructionPresent}
	for _, member := range record.Members {
		c.Members = append(c.Members, sqliteswap.ConstructionMemberObservation{Member: member, Presence: sqliteswap.ConstructionPresent})
	}
	o.Construction = &c
	return c
}
func TestSQLiteChangeConstructionMissingRecordCannotSeal(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.stageCandidate()
	var count int
	if err := r.fx.s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM data_sqlite_change_constructions WHERE operation_id=?", r.op.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("staged without immutable construction ownership")
	}
}
func TestSQLiteChangeConstructionRequiresOriginalIntent(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := r.beginConstruction()
	if sqliteswap.Classify(r.physical.observation.Layout, r.physical.observation.Locations) != sqliteswap.Conflict {
		t.Fatal("unsealed construction classified as candidate or absent")
	}
	c.Record.StageIntentSHA256 = changeBudgetHash(r.manifest.Budget)
	raw, _ := sqliteswap.EncodeConstructionRecord(c.Record, r.fx.reserved.Database.Filename)
	c.RecordSHA256 = sqliteHash(raw)
	r.physical.observation.Construction = &c
	if _, err := r.journal.RecordConstruction(t.Context()); err == nil {
		t.Fatal("record-supplied event hash granted ownership")
	}
}

func (r *changeFixture) disposeConstruction() {
	r.t.Helper()
	c := r.physical.observation.Construction
	c.State = sqliteswap.ConstructionDisposed
	c.Child = sqliteswap.ConstructionChildDrained
	c.StagedPresence, c.InputPresence = sqliteswap.ConstructionAbsent, sqliteswap.ConstructionAbsent
	c.StagedDirectory, c.InputDirectory = sqliteprep.Location{}, sqliteprep.Location{}
	for i := range c.Members {
		c.Members[i].Presence = sqliteswap.ConstructionAbsent
	}
	r.physical.observation.Locations.Staged = sqliteswap.ObserveAbsent(r.physical.observation.Layout.StagedParent)
	r.physical.observation.Durability = SQLiteChangeSynced
	r.physical.observation.ConstructionAbsent = true
	if _, err := r.journal.RecordConstructionDisposal(r.t.Context()); err != nil {
		r.t.Fatal("record disposal", err)
	}
}
func TestSQLiteChangeConstructionDisposalAndLostReply(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := r.beginConstruction()
	id, err := r.journal.RecordConstruction(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := r.journal.RecordConstruction(t.Context())
	if err != nil || repeated != id {
		t.Fatal("lost ownership reply", err)
	}
	if _, err = r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err != nil {
		t.Fatal("owned constructing abandon", err)
	}
	if _, err = r.journal.Abandon(t.Context()); err == nil {
		t.Fatal("unsealed construction treated as absent")
	}
	r.disposeConstruction()
	if _, err = r.journal.RecordConstructionDisposal(t.Context()); err != nil {
		t.Fatal("lost disposal reply", err)
	}
	receipt, err := r.journal.Abandon(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.fx.s.ReadSQLiteChangeConstruction(t.Context(), r.op.ID, id)
	if err != nil || !sqliteSameJSON(got, c.Record) {
		t.Fatal("immutable construction readback", err)
	}
	if _, err = r.fx.s.ReadSQLiteChangeOutcome(t.Context(), receipt.OperationID); err != nil {
		t.Fatal("construction history", err)
	}
	if _, err = r.journal.RecordConstruction(t.Context()); err == nil {
		t.Fatal("completed claim granted construction")
	}
}
func TestSQLiteChangeConstructionRefusesForeignAndUnknown(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	original := r.beginConstruction()
	changes := []func(*sqliteswap.ConstructionObservation){
		func(c *sqliteswap.ConstructionObservation) { c.Record.OperationID = "op_foreign" },
		func(c *sqliteswap.ConstructionObservation) { c.Record.BudgetSHA256 = sqliteswap.EmptyNamesSHA256 },
		func(c *sqliteswap.ConstructionObservation) { c.Record.StageIntentSequence++ },
		func(c *sqliteswap.ConstructionObservation) { c.ForeignMemberCount = 1 },
		func(c *sqliteswap.ConstructionObservation) { c.Members[0].Member.Inode++ },
		func(c *sqliteswap.ConstructionObservation) {
			c.Record.Members[0].Inode = r.physical.observation.Source.DB.Inode
			c.Members[0].Member = c.Record.Members[0]
		},
	}
	for _, change := range changes {
		testSQLiteConstructionRefusal(t, r, original, change)
	}
	r.physical.observation.Construction = nil
	if _, err := r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err == nil {
		t.Fatal("unknown creation gap admitted")
	}
	r.physical.observation.Construction = &original
	if _, err := r.journal.RecordConstruction(t.Context()); err != nil {
		t.Fatal("control", err)
	}
	original.Child = sqliteswap.ConstructionChildRunning
	if _, err := r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err == nil {
		t.Fatal("cleanup admitted before child drain")
	}
}
func testSQLiteConstructionRefusal(t *testing.T, r *changeFixture, original sqliteswap.ConstructionObservation, change func(*sqliteswap.ConstructionObservation)) {
	t.Helper()
	o := cloneSQLiteChangeObservation(SQLiteChangeObservation{Construction: &original})
	change(o.Construction)
	raw, _ := sqliteswap.EncodeConstructionRecord(o.Construction.Record, r.fx.reserved.Database.Filename)
	o.Construction.RecordSHA256 = sqliteHash(raw)
	r.physical.observation.Construction = o.Construction
	if _, err := r.journal.RecordConstruction(t.Context()); err == nil {
		t.Fatal("foreign construction accepted")
	}
}
func TestSQLiteChangeConstructionNoResurrection(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	original := r.beginConstruction()
	if _, err := r.journal.RecordConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.disposeConstruction()
	r.physical.observation.Construction = &original
	r.physical.observation.Locations.Staged = sqliteswap.LocationObservation{}
	if _, err := r.journal.RecordConstruction(t.Context()); err == nil {
		t.Fatal("disposed ownership reused")
	}
	if _, err := r.journal.Intent(t.Context(), sqliteswap.AbandonIntent); err == nil {
		t.Fatal("disposed ownership resurrected")
	}
}

func TestSQLiteChangeConstructionBudgetCannotBeReused(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	original := r.beginConstruction()
	if _, err := r.journal.RecordConstruction(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.disposeConstruction()
	replacement := cloneSQLiteChangeObservation(SQLiteChangeObservation{Construction: &original}).Construction
	replacement.Record.StagedDirectory.Inode += 100
	replacement.StagedDirectory = replacement.Record.StagedDirectory
	replacement.Record.InputDirectory.Inode += 100
	replacement.InputDirectory = replacement.Record.InputDirectory
	for i := range replacement.Record.Members {
		replacement.Record.Members[i].Inode += 100
		replacement.Members[i].Member = replacement.Record.Members[i]
	}
	raw, err := sqliteswap.EncodeConstructionRecord(replacement.Record, r.fx.reserved.Database.Filename)
	if err != nil {
		t.Fatal(err)
	}
	replacement.RecordSHA256 = sqliteHash(raw)
	r.physical.observation.Construction = replacement
	r.physical.observation.Locations.Staged = sqliteswap.LocationObservation{}
	if _, err = r.journal.RecordConstruction(t.Context()); err == nil {
		t.Fatal("second construction spent the cumulative namespace budget again")
	}
}

func TestSQLiteChangeConstructionCannotSupplyClaimObservation(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.beginConstruction()
	r.physical.observation.Locations.Staged = sqliteswap.ObserveAbsent(r.physical.observation.Layout.StagedParent)
	if _, err := r.cap.check(t.Context(), sqliteswap.Claimed); err == nil {
		t.Fatal("construction value supplied claim authority")
	}
	if _, err := r.journal.RecordConstruction(t.Context()); err == nil {
		t.Fatal("present construction also classified absent")
	}
}
