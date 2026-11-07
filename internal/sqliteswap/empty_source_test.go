package sqliteswap

import (
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"reflect"
	"testing"
	"time"
)

func TestNeverWrittenPreparationBundle(t *testing.T) {
	l := testLayout()
	absent := sqliteprep.Member{Presence: sqliteprep.Absent}
	stopped := sqliteprep.StoppedBundle{Location: l.Source.Directory, DB: absent, WAL: absent, SHM: absent, Journal: absent}
	if err := stopped.Validate(); err != nil {
		t.Fatal("invalid delivered preparation fixture", err)
	}
	r := testPrepared()
	if err := r.Validate(); err != nil {
		t.Fatal("invalid verified-empty prepared reference", err)
	}
	if err := reviewEmptyPreparedPoint(r, stopped).Validate(); err != nil {
		t.Fatal("invalid delivered empty prepared point", err)
	}
	l.Source = BundleSeal{
		Directory: stopped.Location,
		DB:        MemberSeal{Kind: Absent}, WAL: MemberSeal{Kind: Absent},
		SHM: MemberSeal{Kind: Absent}, Journal: MemberSeal{Kind: Absent},
		Metadata: MemberSeal{Kind: Absent}, OtherNamesSHA256: EmptyNamesSHA256,
	}
	if got := Classify(l, testObservation(l, OriginalLive)); got != OriginalLive {
		t.Fatalf("valid never-written preparation has no source layout: got %s; seal validation=%v", got, l.Source.Validate())
	}
}

func reviewEmptyPreparedPoint(r PreparedRef, stopped sqliteprep.StoppedBundle) sqliteprep.PreparedPoint {
	source := r.Source.RestoreSource()
	at := r.PreparedAt.Add(time.Second)
	schema := r.Source.Point.Schema
	receipt := restore.SQLiteReceipt{
		OperationID: "prepare-empty", Source: source, ToolVersion: restore.SnapshotToolVersion,
		ObservedAt: at, IntegrityCheck: "passed", ForeignKeyCheck: "passed", InvariantCheck: "unknown",
		Schema:     restore.SQLiteSchemaObservation{State: restore.SchemaState(schema.State), Marker: schema.Marker, CatalogSHA256: schema.CatalogSHA256},
		Coverage:   &restore.CoverageEvidence{Source: source, CoveredThrough: r.Source.Cutoff},
		LossWindow: restore.LossWindow{State: restore.LossBounded, From: r.Source.Cutoff, To: at, Reason: "Independent source-bound coverage proof bounds possible loss; later writes may be absent."},
	}
	return sqliteprep.PreparedPoint{PreparationID: r.PreparationID, IntentSHA256: proof, Source: r.Source, Stopped: stopped, Verification: receipt, PreparedAt: at, ExpiresAt: at.Add(sqliteprep.PointLifetime)}
}

func TestAbsentSourceDatabaseRequiresOtherMembersAbsent(t *testing.T) {
	l := testLayout()
	empty := BundleSeal{Directory: l.Source.Directory, DB: MemberSeal{Kind: Absent}, WAL: MemberSeal{Kind: Absent}, SHM: MemberSeal{Kind: Absent}, Journal: MemberSeal{Kind: Absent}, Metadata: MemberSeal{Kind: Absent}, OtherNamesSHA256: EmptyNamesSHA256}
	for _, name := range []string{"WAL", "SHM", "Journal", "Metadata"} {
		checkPartialEmptyBundle(t, empty, l.Source, name)
	}
	empty.OtherCount, empty.OtherNamesSHA256 = 1, proof
	if empty.Validate() == nil {
		t.Fatal("absent database accepted unknown members")
	}
}
func checkPartialEmptyBundle(t *testing.T, empty, written BundleSeal, name string) {
	t.Helper()
	value := reflect.ValueOf(&empty).Elem()
	value.FieldByName(name).Set(reflect.ValueOf(written).FieldByName(name))
	if empty.Validate() == nil {
		t.Fatal("absent database accepted present member", name)
	}
}
