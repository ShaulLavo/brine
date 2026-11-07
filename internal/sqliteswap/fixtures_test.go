package sqliteswap

import (
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

var testTime = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
var proof = strings.Repeat("a", 64)

func testAttempt() Attempt {
	return Attempt{Purpose: MigrateSchema, PlanID: "sha256:" + proof, OperationID: "op-swap", PreparationID: "11111111111111111111111111111111", PreparedSHA256: proof, ConsumerSHA256: proof, FenceID: "22222222222222222222222222222222", FenceOwnerOpID: "op-prepare", BindingID: "33333333333333333333333333333333", SourceEpochID: "44444444444444444444444444444444", NewEpochID: "55555555555555555555555555555555", SourceSealSHA256: proof, ClaimedAt: testTime}
}

func testDirectory(inode uint64) sqliteprep.Location {
	return sqliteprep.Location{Device: 1, Inode: inode, MountID: 2, UID: 1000, GID: 1000, Mode: 0700}
}

func testMember(inode uint64) MemberSeal {
	return MemberSeal{Kind: Regular, Device: 1, Inode: inode, UID: 1000, GID: 1000, Mode: 0600, Links: 1, Size: 4096, MtimeNS: 1234}
}

func testLayout() Layout {
	metadata := testMember(16)
	metadata.Kind, metadata.Mode, metadata.Links = Directory, 0700, 2
	candidate := CandidateSeal{Directory: testDirectory(20), DB: testMember(21), CtimeNS: 2000, SHA256: proof}
	return Layout{OperationID: testAttempt().OperationID, DatabaseID: testFacts().DatabaseID, Source: BundleSeal{Directory: testDirectory(10), DB: testMember(11), WAL: testMember(12), SHM: testMember(13), Journal: testMember(14), Metadata: metadata, OtherNamesSHA256: EmptyNamesSHA256}, Candidate: &candidate, LiveParent: ExistingParent(testDirectory(30)), StagedParent: ExistingParent(testDirectory(31)), PreservedParent: ExistingParent(testDirectory(32))}
}

func testObservation(l Layout, state LayoutState) LayoutObservation {
	switch state {
	case OriginalLive:
		return LayoutObservation{Live: ObserveBundle(l.LiveParent, l.Source), Staged: ObserveCandidate(l.StagedParent, *l.Candidate), Preserved: ObserveAbsent(l.PreservedParent)}
	case OriginalPreserved:
		return LayoutObservation{Live: ObserveAbsent(l.LiveParent), Staged: ObserveCandidate(l.StagedParent, *l.Candidate), Preserved: ObserveBundle(l.PreservedParent, l.Source)}
	case TargetLive:
		return LayoutObservation{Live: ObserveCandidate(l.LiveParent, *l.Candidate), Staged: ObserveAbsent(l.StagedParent), Preserved: ObserveBundle(l.PreservedParent, l.Source)}
	default:
		panic("invalid test layout")
	}
}

func testHistory(t *testing.T, a Attempt) []Event {
	t.Helper()
	first, err := Begin(a)
	if err != nil {
		t.Fatal(err)
	}
	events := []Event{first}
	for _, next := range []Stage{StageIntent, Staged, PreserveIntent, Preserved, PromoteIntent, Promoted, UnitsIntent, UnitsInstalled, Completed} {
		events = append(events, testAdvance(t, a, events[len(events)-1], next))
	}
	return events
}

func testAdvance(t *testing.T, a Attempt, last Event, stage Stage) Event {
	t.Helper()
	at := last.At().Add(time.Second)
	var next Event
	var err error
	if pending(stage) {
		next, err = RecordIntent(a, last, stage, at)
	} else {
		next, err = Settle(a, last, stage, proof, settledLayout(stage), at)
	}
	if err != nil {
		t.Fatalf("%s -> %s: %v", last.Stage(), stage, err)
	}
	return next
}

func testFacts() Facts {
	return Facts{App: "notes", IncarnationID: "66666666666666666666666666666666", DatabaseID: "77777777777777777777777777777777", BindingID: "33333333333333333333333333333333", EpochID: "88888888888888888888888888888888", ReleaseID: "release-1", Generation: 1, GenerationID: "99999999999999999999999999999999", DesiredSHA256: proof, PolicySHA256: proof, TargetSHA256: proof}
}

func testPrepared() PreparedRef {
	point := data.SQLiteRestorePoint{ID: "00000000000000000000000000000000", BindingID: "33333333333333333333333333333333", EpochID: "88888888888888888888888888888888", Kind: data.RestorePointSnapshot, Schema: data.SQLiteSchemaObservation{DatabaseID: "77777777777777777777777777777777", State: data.VerifiedEmpty, Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256, ObservedAt: testTime}, Snapshot: &data.RestoreSnapshotPoint{ObjectKey: "epoch/restore-points/origin/snapshot.sqlite", SHA256: proof, Size: 4096}, RecordedAt: testTime}
	return PreparedRef{PreparationID: "ffffffffffffffffffffffffffffffff", PreparedSHA256: proof, Source: sqliteprep.RemoteSource{Origin: "00000000000000000000000000000000", Point: point, Cutoff: testTime, UploadedAt: testTime}, FenceID: "22222222222222222222222222222222", FenceOwnerOpID: "owner", StoppedSHA256: proof, PreparedAt: testTime, VerifiedAt: testTime, ExpiresAt: testTime.Add(sqliteprep.PointLifetime)}
}
