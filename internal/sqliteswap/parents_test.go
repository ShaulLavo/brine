package sqliteswap

import (
	"reflect"
	"testing"
)

func absentPrivateParent(l Layout, branch ParentBranch, from MissingFrom, inode uint64) Parent {
	return AbsentParent(ParentAbsence{Ancestor: testDirectory(inode), OperationID: l.OperationID, DatabaseID: l.DatabaseID, Branch: branch, From: from})
}

func TestClaimWithAbsentPrivateParentChains(t *testing.T) {
	for _, from := range []MissingFrom{MissingChanges, MissingOperation, MissingBranch} {
		checkAbsentClaim(t, from)
	}
}

func checkAbsentClaim(t *testing.T, from MissingFrom) {
	t.Helper()
	l := testLayout()
	l.Candidate = nil
	l.StagedParent = absentPrivateParent(l, StagingBranch, from, 40)
	l.PreservedParent = absentPrivateParent(l, PreservingBranch, from, 40)
	o := LayoutObservation{Live: ObserveBundle(l.LiveParent, l.Source), Staged: ObserveAbsent(l.StagedParent), Preserved: ObserveAbsent(l.PreservedParent)}
	if l.Validate() != nil || Classify(l, o) != OriginalLive {
		t.Fatal("untouched claim needs no private directory creation", from, l.Validate())
	}
	checkAbsentParentMismatches(t, l, o)
	l.StagedParent = ExistingParent(testDirectory(31))
	o.Staged = ObserveAbsent(l.StagedParent)
	if Classify(l, o) != OriginalLive {
		t.Fatal("partial private-parent construction refused", from)
	}
}

func checkAbsentParentMismatches(t *testing.T, l Layout, observed LayoutObservation) {
	t.Helper()
	parent := *l.StagedParent.Absence
	scalarMutations(reflect.ValueOf(parent), "", func(name string, change func(reflect.Value)) {
		changed := parent
		change(reflect.ValueOf(&changed).Elem())
		other := observed
		other.Staged = ObserveAbsent(AbsentParent(changed))
		if Classify(l, other) != Conflict {
			t.Fatal("missing parent observation mismatch ignored", name)
		}
	})
}

func TestMissingParentPathsAreDerivedFromAttemptAndDatabase(t *testing.T) {
	l := testLayout()
	for _, from := range []MissingFrom{MissingChanges, MissingOperation, MissingBranch} {
		parent := absentPrivateParent(l, StagingBranch, from, 40)
		path, err := parent.Absence.RelativePath()
		want := "staged/" + string(l.DatabaseID)
		if from != MissingBranch {
			want = l.OperationID + "/" + want
		}
		if from == MissingChanges {
			want = "sqlite-changes/" + want
		}
		if err != nil || path != want {
			t.Fatal(from, path, want, err)
		}
	}
}

func TestAbsentParentsBeforePreserveAndAfterCleanup(t *testing.T) {
	l := testLayout()
	l.PreservedParent = absentPrivateParent(l, PreservingBranch, MissingBranch, 40)
	o := testObservation(l, OriginalLive)
	if Classify(l, o) != OriginalLive {
		t.Fatal("staged candidate requires no preserved parent before preserve")
	}
	o = testObservation(l, OriginalPreserved)
	if Classify(l, o) != Conflict {
		t.Fatal("original bundle appeared below an absent parent")
	}
	l = testLayout()
	l.StagedParent = absentPrivateParent(l, StagingBranch, MissingBranch, 40)
	o = testObservation(l, TargetLive)
	if Classify(l, o) != TargetLive {
		t.Fatal("post-promotion cleanup of staged parent refused")
	}
	o = testObservation(l, OriginalLive)
	if Classify(l, o) != Conflict {
		t.Fatal("candidate appeared below an absent parent")
	}
}

func TestMissingParentValidationKeepsUnknownAndCrossedChainsRefused(t *testing.T) {
	for _, mutate := range []func(*Layout){
		func(l *Layout) { l.StagedParent = Parent{} },
		func(l *Layout) { l.StagedParent.Directory = testDirectory(31) },
		func(l *Layout) { l.LiveParent = l.StagedParent },
		func(l *Layout) { l.StagedParent.Absence.Ancestor = l.Source.Directory },
		func(l *Layout) { l.StagedParent.Absence.Ancestor = l.Candidate.Directory },
		func(l *Layout) { l.StagedParent.Absence.Ancestor = l.LiveParent.Directory },
		func(l *Layout) { l.StagedParent.Absence.From = MissingFrom("unknown") },
		func(l *Layout) { l.StagedParent.Absence.From = MissingBranch },
		func(l *Layout) { l.StagedParent.Absence.Branch = PreservingBranch },
		func(l *Layout) { l.StagedParent.Absence.OperationID = "foreign" },
		func(l *Layout) { l.StagedParent.Absence.DatabaseID = "66666666666666666666666666666666" },
		func(l *Layout) { l.StagedParent.Absence.Ancestor.MountID++ },
	} {
		checkInvalidMissingParent(t, mutate)
	}
}

func checkInvalidMissingParent(t *testing.T, mutate func(*Layout)) {
	t.Helper()
	l := testLayout()
	l.StagedParent = absentPrivateParent(l, StagingBranch, MissingChanges, 40)
	l.PreservedParent = absentPrivateParent(l, PreservingBranch, MissingChanges, 40)
	mutate(&l)
	if l.Validate() == nil {
		t.Fatal("invalid or crossed private parent accepted")
	}
}

func TestKnownAbsentParentStillRequiresLeafObservation(t *testing.T) {
	l := testLayout()
	l.Candidate = nil
	l.StagedParent = absentPrivateParent(l, StagingBranch, MissingChanges, 40)
	l.PreservedParent = absentPrivateParent(l, PreservingBranch, MissingChanges, 40)
	o := LayoutObservation{Live: ObserveBundle(l.LiveParent, l.Source), Preserved: ObserveAbsent(l.PreservedParent)}
	if Classify(l, o) != Conflict {
		t.Fatal("unknown leaf became absence")
	}
}
