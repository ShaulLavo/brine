//go:build linux

package store

import (
	"testing"

	"github.com/ShaulLavo/brine/internal/archive"
)

func TestSQLiteRemovalUDPAdmissionAndReleasedHistory(t *testing.T) {
	for _, state := range []string{"staged", "active", "releasing", "released"} {
		t.Run(state, func(t *testing.T) { checkRemovalUDP(t, state) })
	}
}

func checkRemovalUDP(t *testing.T, state string) {
	r := newRemovalFixture(t, false)
	setArchiveUDPRow(t, r.fx.s, r.fx.app, state)
	_, _, candidateErr := r.fx.s.RemovalCandidate(t.Context(), r.fx.app)
	r.preflight()
	r.hold()
	o, claimErr := r.fx.s.ClaimRemoval(t.Context(), r.plan, r.task.ID, r.guard)
	if state != "released" {
		if candidateErr == nil || claimErr == nil {
			t.Fatal("live UDP reservation admitted", state, candidateErr, claimErr)
		}
		return
	}
	if candidateErr != nil || claimErr != nil {
		t.Fatal("released UDP history refused", candidateErr, claimErr)
	}
	r.retire(r.preparedArchive(o))
}

func TestSQLiteRemovalUDPChangeAtTerminalRefuses(t *testing.T) {
	r := newRemovalFixture(t, false)
	o := r.preparedArchive(r.claim())
	old := removalReadyToFinish(t, r, o)
	setArchiveUDPRow(t, r.fx.s, r.fx.app, "active")
	_, _, err := r.fx.s.FinishRemoval(t.Context(), r.task.ID, o, old, archive.Disposition{ArchiveID: r.plan.ArchiveID, Sequence: old.Sequence + 1, Stage: archive.Retired}, r.guard)
	if err == nil {
		t.Fatal("late active UDP bypassed terminal guard")
	}
}
