package sqliteswap

import (
	"testing"
	"time"
)

var allStages = []Stage{Claimed, StageIntent, Staged, PreserveIntent, Preserved, PromoteIntent, Promoted, UnitsIntent, UnitsInstalled, Completed, AbandonIntent, RevertIntent, Reverted, Abandoned, "", "foreign"}

func TestEveryEdge(t *testing.T) {
	allowed := map[Stage][]Stage{
		Claimed: {StageIntent, AbandonIntent}, StageIntent: {Staged, AbandonIntent},
		Staged: {PreserveIntent, AbandonIntent}, PreserveIntent: {Preserved, AbandonIntent},
		Preserved: {PromoteIntent, AbandonIntent}, PromoteIntent: {Promoted, AbandonIntent},
		Promoted: {UnitsIntent}, UnitsIntent: {UnitsInstalled}, UnitsInstalled: {Completed},
		AbandonIntent: {RevertIntent, Abandoned}, RevertIntent: {Reverted}, Reverted: {Abandoned},
	}
	for _, purpose := range []Purpose{MigrateSchema, LiveRestore, "", "foreign"} {
		checkEveryEdge(t, purpose, allowed)
	}
}

func checkEveryEdge(t *testing.T, p Purpose, allowed map[Stage][]Stage) {
	t.Helper()
	for _, from := range allStages {
		checkOutgoing(t, p, from, allowed[from])
	}
}
func checkOutgoing(t *testing.T, p Purpose, from Stage, allowed []Stage) {
	t.Helper()
	for _, to := range allStages {
		want := containsStage(allowed, to) && (p == MigrateSchema || p == LiveRestore)
		if Next(p, from, to) != want {
			t.Fatalf("%s: %s -> %s, want %v", p, from, to, want)
		}
	}
}
func containsStage(stages []Stage, want Stage) bool {
	for _, s := range stages {
		if s == want {
			return true
		}
	}
	return false
}

func TestAbandonLayoutMatrix(t *testing.T) {
	allowed := map[Stage][]LayoutState{
		Claimed: {OriginalLive}, StageIntent: {OriginalLive}, Staged: {OriginalLive},
		PreserveIntent: {OriginalLive, OriginalPreserved}, Preserved: {OriginalPreserved}, PromoteIntent: {OriginalPreserved},
	}
	for _, from := range allStages {
		checkAbandonLayouts(t, from, allowed[from])
	}
}
func checkAbandonLayouts(t *testing.T, from Stage, allowed []LayoutState) {
	t.Helper()
	for _, layout := range []LayoutState{OriginalLive, OriginalPreserved, TargetLive, Conflict, ""} {
		want := false
		for _, v := range allowed {
			want = want || layout == v
		}
		if CanAbandon(MigrateSchema, from, layout) != want || CanAbandon(LiveRestore, from, layout) != want || CanAbandon("foreign", from, layout) {
			t.Fatalf("abandon %s in %s, want %v", from, layout, want)
		}
	}
}

func TestIllegalAbandonAfterPromoted(t *testing.T) {
	a := testAttempt()
	for _, event := range testHistory(t, a)[6:] {
		_, err := RecordAbandon(a, event, OriginalLive, proof, event.At().Add(time.Second))
		if err == nil {
			t.Fatalf("abandon accepted after %s", event.Stage())
		}
	}
}

func TestInterruptedPromoteIsForwardOnlyWhenTargetLive(t *testing.T) {
	a := testAttempt()
	last := testHistory(t, a)[5]
	if _, err := RecordAbandon(a, last, TargetLive, proof, last.At()); err == nil {
		t.Fatal("already promoted directory allowed abandon before journal settlement")
	}
}

func TestAbandonPaths(t *testing.T) {
	for _, p := range []Purpose{MigrateSchema, LiveRestore} {
		a := testAttempt()
		a.Purpose = p
		for _, last := range testHistory(t, a)[:6] {
			checkAbandonPath(t, a, last)
		}
	}
}
func checkAbandonPath(t *testing.T, a Attempt, last Event) {
	t.Helper()
	layout := OriginalLive
	if last.Stage() == Preserved || last.Stage() == PromoteIntent {
		layout = OriginalPreserved
	}
	checkAbandonFrom(t, a, last, layout)
	if last.Stage() == PreserveIntent {
		checkAbandonFrom(t, a, last, OriginalPreserved)
	}
}
func checkAbandonFrom(t *testing.T, a Attempt, last Event, layout LayoutState) {
	t.Helper()
	abandon, err := RecordAbandon(a, last, layout, proof, last.At())
	if err != nil {
		t.Fatal(err)
	}
	assertRoundTrip(t, a, &last, abandon)
	if layout == OriginalPreserved {
		if _, err = Settle(a, abandon, Abandoned, proof, OriginalLive, abandon.At()); err == nil {
			t.Fatal("preserved source skipped journaled revert")
		}
		intent := testAdvance(t, a, abandon, RevertIntent)
		assertRoundTrip(t, a, &abandon, intent)
		abandon = testAdvance(t, a, intent, Reverted)
		assertRoundTrip(t, a, &intent, abandon)
	}
	final := testAdvance(t, a, abandon, Abandoned)
	if !final.Terminal() || final.Pending() {
		t.Fatal("abandon not terminal")
	}
	assertRoundTrip(t, a, &abandon, final)
}
