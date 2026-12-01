package plan

import (
	"bytes"
	"testing"

	"github.com/ShaulLavo/brine/internal/target"
)

func TestCommittedPortWithdrawalChangesDecisionFreshness(t *testing.T) {
	in := committedPortFixture(t)
	withReservation, err := canonicalDecisionFacts(in)
	if err != nil {
		t.Fatal(err)
	}
	(*in.Snapshot.Apps.Value)[0].CommittedPortReservation = nil
	withoutReservation, err := canonicalDecisionFacts(in)
	if err != nil || bytes.Equal(withReservation, withoutReservation) {
		t.Fatal("withdrawn reservation did not invalidate plan freshness", err)
	}
}

func committedPortFixture(t *testing.T) Input {
	t.Helper()
	in := installed(t)
	app := &(*in.Snapshot.Apps.Value)[0]
	app.AllocatedHostPort = target.Observation[target.Port]{Status: target.Unknown}
	app.QuadletUnits = target.Known([]target.Unit{})
	head := in.State.Releases[0]
	app.CommittedPortReservation = &target.CommittedPortReservation{ReleaseID: head.ID, Port: head.HostPort}
	return in
}
