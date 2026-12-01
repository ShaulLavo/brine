package plan

import (
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/target"
)

func TestDeploymentReviewBindsCommittedReleaseAndAdmissionFacts(t *testing.T) {
	in := fixture(t, "one-app")
	baseline, err := DeploymentReviewHash(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct {
		name   string
		mutate func(*Input)
	}{
		{"committed release", func(in *Input) { in.State.Releases[0].ID = "another-release" }},
		{"target", func(in *Input) { in.Snapshot.Identity.ID = "another-host"; in.State.Target = in.Snapshot.Identity }},
		{"generation", func(in *Input) {
			in.Snapshot.Generation = target.Known(*in.Snapshot.Generation.Value + 1)
			in.State.Generation++
		}},
		{"image resolution", func(in *Input) { in.Image.Platform.Arch = "amd64" }},
		{"disk admission", func(in *Input) { in.Snapshot.FreeDiskBytes = target.Known(uint64(0)) }},
	} {
		t.Run(change.name, func(t *testing.T) {
			next := fixture(t, "one-app")
			change.mutate(&next)
			hash, err := DeploymentReviewHash(next)
			if err != nil || hash == baseline {
				t.Fatal("decision change was not bound", hash, err)
			}
		})
	}
}
func TestDeploymentReviewExcludesOnlyExpectedDataWorkflowChanges(t *testing.T) {
	in := fixture(t, "ready-arm64")
	baseline, err := DeploymentReviewHash(in)
	if err != nil {
		t.Fatal(err)
	}
	observation := target.Observation[[]target.PersistentDatabase]{Status: target.Unknown}
	in.Snapshot.PersistentData = &observation
	in.State.DataIncarnations = []DataIncarnation{{App: string(in.Desired.Name), ID: "new-reservation"}}
	hash, err := DeploymentReviewHash(in)
	if err != nil || hash != baseline {
		t.Fatal("expected data preparation invalidated review", hash, err)
	}
}

func TestDeploymentReviewPortScopeBetweenDataSteps(t *testing.T) {
	in := fixture(t, "ready-arm64")
	before, err := DeploymentReviewHash(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, ports := range [][]target.Port{{25103, 40972}, {45006, 55650}, {}} {
		in.Snapshot.UsedPorts = target.Known(ports)
		observation := target.Observation[[]target.PersistentDatabase]{Status: target.Unknown}
		in.Snapshot.PersistentData = &observation
		in.State.DataIncarnations = []DataIncarnation{{App: string(in.Desired.Name), ID: "prepared-reservation"}}
		after, err := DeploymentReviewHash(in)
		if err != nil || after != before {
			t.Fatal("UDP churn between data steps invalidated deployment review", err)
		}
	}
	for _, port := range []target.Port{20000, 20999, 443} {
		in.Snapshot.UsedPorts = target.Known([]target.Port{port})
		after, err := DeploymentReviewHash(in)
		if err != nil || after == before {
			t.Fatalf("listener %d not bound to deployment review: %v", port, err)
		}
	}
}

func TestDeploymentReviewUDPUnreleasedIncarnationAndPreservedEvidence(t *testing.T) {
	incarnation := strings.Repeat("a", 32)
	base := udpInput(t, false)
	noIncarnationHash, err := DeploymentReviewHash(base)
	if err != nil {
		t.Fatal(err)
	}

	preSecret := udpInput(t, false)
	preSecret.State.UDP.Incarnations = []AppIncarnation{{App: string(preSecret.Desired.Name), ID: incarnation}}
	beforeDataHash, err := DeploymentReviewHash(preSecret)
	if err != nil {
		t.Fatal(err)
	}
	if beforeDataHash != noIncarnationHash {
		t.Fatalf("secret-founded unreleased incarnation changed review hash: %s vs %s", beforeDataHash, noIncarnationHash)
	}

	afterData := udpInput(t, false)
	afterData.State.UDP.Incarnations = []AppIncarnation{{App: string(afterData.Desired.Name), ID: incarnation}}
	afterData.State.DataIncarnations = []DataIncarnation{{App: string(afterData.Desired.Name), ID: incarnation}}
	afterDataHash, err := DeploymentReviewHash(afterData)
	if err != nil {
		t.Fatal(err)
	}
	if afterDataHash != beforeDataHash {
		t.Fatalf("first database reservation changed review hash: %s vs %s", afterDataHash, beforeDataHash)
	}

	p, err := Build(afterData)
	if err != nil || p.Kind == Conflict || p.UDP == nil || p.UDP.Incarnation != incarnation {
		t.Fatalf("execution plan lost bound incarnation: kind=%s udp=%+v err=%v", p.Kind, p.UDP, err)
	}

	withReservation := udpInput(t, false)
	withReservation.State.UDP.Reservations = []UDPReservation{{
		ID:          "udp-other",
		App:         "other",
		Incarnation: strings.Repeat("b", 32),
		State:       "active",
		Endpoint:    UDPEndpoint{Family: "ipv4", BindAddress: "192.0.2.10", HostPort: 4433},
	}}
	reservedHash, err := DeploymentReviewHash(withReservation)
	if err != nil || reservedHash == beforeDataHash {
		t.Fatalf("UDP reservation change not bound to review hash: %s err=%v", reservedHash, err)
	}

	withSocket := udpInput(t, false)
	withSocket.Snapshot.UDPSockets = target.Known([]target.UDPSocket{{Address: "192.0.2.10", Port: 4433}})
	socketHash, err := DeploymentReviewHash(withSocket)
	if err != nil || socketHash == beforeDataHash {
		t.Fatalf("UDP socket change not bound to review hash: %s err=%v", socketHash, err)
	}

	released := udpInput(t, true)
	releasedHash, err := DeploymentReviewHash(released)
	if err != nil {
		t.Fatal(err)
	}
	releasedChanged := udpInput(t, true)
	releasedChanged.State.UDP.Incarnations[0].ID = strings.Repeat("d", 32)
	releasedChangedHash, err := DeploymentReviewHash(releasedChanged)
	if err != nil || releasedChangedHash == releasedHash {
		t.Fatalf("released app incarnation change not bound to review hash: %s err=%v", releasedChangedHash, err)
	}
}
