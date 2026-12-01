package plan

import (
	"encoding/json"

	"github.com/ShaulLavo/brine/internal/target"
)

// DeploymentReviewHash binds every non-data release decision. Only the data
// observations and incarnation reservations produced by the reviewed workflow
// are excluded: their immutable plans and host admission validate them separately.
func DeploymentReviewHash(in Input) (string, error) {
	desired, err := in.Desired.CanonicalBytes()
	if err != nil {
		return "", err
	}
	snapshot, err := target.Encode(in.Snapshot)
	if err != nil {
		return "", err
	}
	if err = json.Unmarshal(snapshot, &in.Snapshot); err != nil {
		return "", err
	}
	in.Snapshot.PersistentData = nil
	in = projectUDP(in)
	if in.State.UDP != nil && len(in.State.DataIncarnations) > 0 {
		in.State.UDP = stripUnreleasedDataIncarnations(in.State.UDP, in.State.DataIncarnations, in.State.Releases)
	}
	in.State.DataIncarnations = nil
	facts, err := canonicalDecisionFacts(in)
	if err != nil {
		return "", err
	}
	state, err := canonicalState(in.State)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(struct {
		Desired  json.RawMessage
		Snapshot json.RawMessage
		State    json.RawMessage
		Image    Image
	}{desired, facts, state, in.Image})
	if err != nil {
		return "", err
	}
	return hash(raw), nil
}

func stripUnreleasedDataIncarnations(udp *UDPState, dataIncarnations []DataIncarnation, releases []CurrentRelease) *UDPState {
	released := make(map[string]bool, len(releases))
	for _, r := range releases {
		released[r.App] = true
	}
	unreleased := make(map[string]bool, len(dataIncarnations))
	for _, d := range dataIncarnations {
		if !released[d.App] {
			unreleased[d.App] = true
		}
	}
	if len(unreleased) == 0 {
		return udp
	}
	copyState := *udp
	filtered := make([]AppIncarnation, 0, len(udp.Incarnations))
	for _, item := range udp.Incarnations {
		if unreleased[item.App] {
			continue
		}
		filtered = append(filtered, item)
	}
	copyState.Incarnations = filtered
	return &copyState
}
