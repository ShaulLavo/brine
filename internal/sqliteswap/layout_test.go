package sqliteswap

import (
	"reflect"
	"testing"

	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

func TestLayoutTable(t *testing.T) {
	l := testLayout()
	for _, state := range []LayoutState{OriginalLive, OriginalPreserved, TargetLive} {
		if got := Classify(l, testObservation(l, state)); got != state {
			t.Fatalf("%s classified as %s", state, got)
		}
	}
	live := testObservation(l, OriginalLive)
	live.Staged = ObserveAbsent(l.StagedParent)
	if Classify(l, live) != OriginalLive {
		t.Fatal("original live with disposed or not yet created staging refused")
	}
	l.Candidate = nil
	if Classify(l, live) != OriginalLive || Classify(l, testObservation(testLayout(), TargetLive)) != Conflict {
		t.Fatal("unsealed candidate accepted or original claim refused")
	}
	if Classify(Layout{}, LayoutObservation{}) != Conflict {
		t.Fatal("zero values are not proof of absence")
	}
}

func TestEveryLayoutCombination(t *testing.T) {
	l := testLayout()
	for live := range 4 {
		checkLayoutCombination(t, l, live)
	}
}
func checkLayoutCombination(t *testing.T, l Layout, live int) {
	t.Helper()
	for staged := range 4 {
		checkPreservedCombinations(t, l, live, staged)
	}
}
func checkPreservedCombinations(t *testing.T, l Layout, live, staged int) {
	t.Helper()
	for preserved := range 4 {
		o := LayoutObservation{Live: locationChoice(l, live, l.LiveParent), Staged: locationChoice(l, staged, l.StagedParent), Preserved: locationChoice(l, preserved, l.PreservedParent)}
		want := expectedLayout(live, staged, preserved)
		if got := Classify(l, o); got != want {
			t.Fatalf("layout %d/%d/%d: %s, want %s", live, staged, preserved, got, want)
		}
	}
}

func locationChoice(l Layout, choice int, parent sqliteprep.Location) LocationObservation {
	switch choice {
	case 1:
		return ObserveAbsent(parent)
	case 2:
		return ObserveBundle(parent, l.Source)
	case 3:
		return ObserveCandidate(parent, *l.Candidate)
	default:
		return LocationObservation{}
	}
}
func expectedLayout(live, staged, preserved int) LayoutState {
	if live == 2 && (staged == 1 || staged == 3) && preserved == 1 {
		return OriginalLive
	}
	if live == 1 && staged == 3 && preserved == 2 {
		return OriginalPreserved
	}
	if live == 3 && staged == 1 && preserved == 2 {
		return TargetLive
	}
	return Conflict
}

// Mutate each scalar independently. Equality must cover every recorded member,
// including SHM, which sqliteprep.StoppedBundle.Matches deliberately ignores.
func scalarMutations(value reflect.Value, prefix string, visit func(string, func(reflect.Value))) {
	for n := range value.NumField() {
		field := value.Field(n)
		name := prefix + value.Type().Field(n).Name
		walkScalar(field, n, name, visit)
	}
}
func walkScalar(field reflect.Value, n int, name string, visit func(string, func(reflect.Value))) {
	if field.Kind() != reflect.Struct {
		visit(name, func(root reflect.Value) { changeScalar(root.Field(n)) })
		return
	}
	scalarMutations(field, name+"/", func(path string, change func(reflect.Value)) {
		visit(path, func(root reflect.Value) { change(root.Field(n)) })
	})
}
func changeScalar(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(v.String() + "x")
	case reflect.Uint, reflect.Uint32, reflect.Uint64:
		v.SetUint(v.Uint() + 1)
	case reflect.Int64:
		v.SetInt(v.Int() + 1)
	default:
		panic("unsupported scalar mutation")
	}
}

func TestEverySourceSealMemberMismatch(t *testing.T) {
	l := testLayout()
	scalarMutations(reflect.ValueOf(l.Source), "", func(name string, change func(reflect.Value)) {
		changed := l.Source
		change(reflect.ValueOf(&changed).Elem())
		assertSourceMismatch(t, name, l, changed)
	})
}
func assertSourceMismatch(t *testing.T, name string, l Layout, changed BundleSeal) {
	t.Helper()
	for _, state := range []LayoutState{OriginalLive, OriginalPreserved, TargetLive} {
		o := testObservation(l, state)
		if state == OriginalLive {
			o.Live = ObserveBundle(l.LiveParent, changed)
		} else {
			o.Preserved = ObserveBundle(l.PreservedParent, changed)
		}
		if Classify(l, o) != Conflict {
			t.Fatalf("%s in %s was not detected", name, state)
		}
	}
}

func TestEveryCandidateSealMemberMismatch(t *testing.T) {
	l := testLayout()
	scalarMutations(reflect.ValueOf(*l.Candidate), "", func(name string, change func(reflect.Value)) {
		changed := *l.Candidate
		change(reflect.ValueOf(&changed).Elem())
		assertCandidateMismatch(t, name, l, changed)
	})
}
func assertCandidateMismatch(t *testing.T, name string, l Layout, changed CandidateSeal) {
	t.Helper()
	for _, state := range []LayoutState{OriginalLive, OriginalPreserved, TargetLive} {
		o := testObservation(l, state)
		if state == TargetLive {
			o.Live = ObserveCandidate(l.LiveParent, changed)
		} else {
			o.Staged = ObserveCandidate(l.StagedParent, changed)
		}
		if Classify(l, o) != Conflict {
			t.Fatalf("candidate %s in %s was not detected", name, state)
		}
	}
}

func TestEveryParentMemberMismatch(t *testing.T) {
	l := testLayout()
	parents := []sqliteprep.Location{l.LiveParent, l.StagedParent, l.PreservedParent}
	for position, parent := range parents {
		checkParentFields(t, l, position, parent)
	}
}
func checkParentFields(t *testing.T, l Layout, position int, parent sqliteprep.Location) {
	t.Helper()
	scalarMutations(reflect.ValueOf(parent), "", func(name string, change func(reflect.Value)) {
		changed := parent
		change(reflect.ValueOf(&changed).Elem())
		o := testObservation(l, TargetLive)
		locations := []*LocationObservation{&o.Live, &o.Staged, &o.Preserved}
		locations[position].parent = changed
		if Classify(l, o) != Conflict {
			t.Fatalf("parent %d/%s mismatch accepted", position, name)
		}
	})
}

func TestWrongPreservedInode(t *testing.T) {
	l := testLayout()
	o := testObservation(l, TargetLive)
	o.Preserved.bundle.Directory.Inode++
	if Classify(l, o) != Conflict {
		t.Fatal("wrong preserved inode accepted")
	}
}

func TestSealValidation(t *testing.T) {
	l := testLayout()
	if l.Validate() != nil {
		t.Fatal("valid fixture rejected")
	}
	for _, member := range []string{"WAL", "SHM", "Journal", "Metadata"} {
		copy := l.Source
		reflect.ValueOf(&copy).Elem().FieldByName(member).Set(reflect.ValueOf(MemberSeal{Kind: Absent}))
		if copy.Validate() != nil {
			t.Fatalf("absent %s rejected", member)
		}
	}
	bad := []func(*Layout){
		func(l *Layout) { l.Source.DB.Kind = Absent },
		func(l *Layout) { l.Source.SHM.Kind = Absent },
		func(l *Layout) { l.Source.DB.Size = -1 },
		func(l *Layout) { l.Source.DB.Size = 1<<40 + 1 },
		func(l *Layout) { l.Source.OtherCount = MaxOtherMembers + 1 },
		func(l *Layout) { l.Source.OtherNamesSHA256 = proof },
		func(l *Layout) { l.Source.OtherCount = 1 },
		func(l *Layout) { l.Source.WAL.Inode = l.Source.DB.Inode },
		func(l *Layout) { l.Candidate.DB.Inode = l.Source.SHM.Inode },
		func(l *Layout) { l.Candidate.Directory = l.Source.Directory },
		func(l *Layout) { l.Candidate.Directory = l.LiveParent },
		func(l *Layout) { l.Candidate.Directory.Device++ },
		func(l *Layout) { l.Candidate.Directory.MountID++ },
		func(l *Layout) { l.Candidate.Directory.UID++ },
		func(l *Layout) { l.Candidate.DB.Size = 0 },
		func(l *Layout) { l.Candidate.CtimeNS = 0 },
		func(l *Layout) { l.Candidate.SHA256 = "" },
		func(l *Layout) { l.LiveParent = l.Source.Directory },
		func(l *Layout) { l.StagedParent = l.LiveParent },
	}
	for n, mutate := range bad {
		copy := testLayout()
		mutate(&copy)
		if copy.Validate() == nil || Classify(copy, testObservation(copy, TargetLive)) != Conflict {
			t.Fatalf("invalid seal %d accepted", n)
		}
	}
}
