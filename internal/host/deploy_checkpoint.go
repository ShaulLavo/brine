package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
)

// DeploymentCheckpoint never treats a private client checkpoint as authority.
// Saved plans are read in a bounded coherent review and bound to the requested
// app, pinned host identity, and current normalized desired input. A step
// reviewed under another policy still has to match all of these apart from what
// the policy contributed, and is reported as such.
func (s Service) DeploymentCheckpoint(ctx context.Context, app spec.App, q dispatch.DeploymentCheckpointArgs) (dispatch.DeploymentCheckpoint, error) {
	out := dispatch.DeploymentCheckpoint{PlanID: q.PlanID}
	if s.Requester == "" || s.Store == nil {
		return out, result.New(result.DispatchOperationRefused, nil)
	}
	if q.Step != "preparation" && q.Step != "release" && q.Step != "initialization" && q.Step != "credentials" {
		return out, result.New(result.InvalidUsage, nil)
	}
	pol, desired, err := s.normalizeReviewApp(ctx, app)
	if err != nil {
		return out, err
	}
	review, err := s.Store.BeginDeploymentCheckpointReview(ctx, store.DeploymentCheckpointQuery{
		App:      string(desired.Name),
		Step:     q.Step,
		PlanID:   q.PlanID,
		Database: q.Database,
	})
	if err != nil {
		return out, mapCheckpointBeginError(q.Step, err)
	}
	input, err := s.observeCoherentReview(ctx, pol, desired, review.Cursor)
	if err != nil {
		return out, err
	}
	out.ReviewHash, err = plan.DeploymentReviewHash(input)
	if err != nil {
		return out, err
	}
	return s.validateCheckpointReview(app, q, input, review, out)
}

func mapCheckpointBeginError(step string, err error) error {
	if errors.Is(err, store.ErrConflict) {
		return result.New(result.Conflict, err)
	}
	if step == "initialization" || step == "credentials" {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalid) {
			return result.New(result.Conflict, err)
		}
	}
	return err
}

func (s Service) validateCheckpointReview(app spec.App, q dispatch.DeploymentCheckpointArgs, input plan.Input, review store.DeploymentCheckpointReview, out dispatch.DeploymentCheckpoint) (dispatch.DeploymentCheckpoint, error) {
	desiredBytes, err := input.Desired.CanonicalBytes()
	if err != nil {
		return out, err
	}
	identity, err := json.Marshal(input.Snapshot.Identity)
	if err != nil {
		return out, err
	}
	digest := sha256.Sum256(identity)
	targetHash := "sha256:" + hex.EncodeToString(digest[:])

	switch q.Step {
	case "preparation", "release":
		planned, policyChanged, err := checkReviewedRelease(q.PlanID, app, input, desiredBytes, review.Plan, review.Desired, q.Step == "preparation")
		if err != nil {
			return out, err
		}
		out.Planned, out.PolicyChanged = planned, policyChanged
		return out, nil
	case "initialization":
		p := review.InitPlan
		if p == nil || p.Requester.String() != s.Requester || p.Request.App != string(app.Name) || p.Database.Name != data.DatabaseName(q.Database) || p.TargetHash != targetHash || !slices.Contains(app.SchemaArtifacts, data.SchemaArtifact{Definition: p.Definition, Digest: p.Request.Artifact}) {
			return out, result.New(result.Conflict, nil)
		}
		_, policyChanged, err := checkReviewedRelease(p.Request.FirstReleasePlan, app, input, desiredBytes, review.Plan, review.Desired, true)
		if err != nil {
			return out, err
		}
		out.PolicyChanged = policyChanged || p.PolicyHash != input.Desired.PolicyHash
		return out, nil
	case "credentials":
		return validateCredentialCheckpoint(s.Requester, app, q, input.Desired.PolicyHash, targetHash, review, out)
	default:
		return out, result.New(result.InvalidUsage, nil)
	}
}

func checkReviewedRelease(id string, app spec.App, input plan.Input, desiredBytes []byte, p *plan.Plan, d *policy.Desired, preparation bool) (*dispatch.Planned, bool, error) {
	if p == nil || d == nil {
		return nil, false, result.New(result.Conflict, nil)
	}
	if p.App != string(app.Name) || p.Target != input.Snapshot.Identity || (p.Lifecycle == plan.PrepareData) != preparation || (!preparation && p.Lifecycle != "") {
		return nil, false, result.New(result.Conflict, nil)
	}
	recorded, policyChanged := *d, d.PolicyHash != input.Desired.PolicyHash
	if policyChanged {
		recorded = d.UnderPolicyOf(input.Desired, app)
	}
	raw, err := recorded.CanonicalBytes()
	if err != nil {
		return nil, false, err
	}
	if !bytes.Equal(raw, desiredBytes) {
		return nil, false, result.New(result.Conflict, nil)
	}
	return &dispatch.Planned{PlanID: id, Kind: p.Kind, Diff: p.Diff, SchemaArtifacts: p.SchemaArtifacts, Conflicts: p.Conflicts}, policyChanged, nil
}

func validateCredentialCheckpoint(requester string, app spec.App, q dispatch.DeploymentCheckpointArgs, policyHash, targetHash string, review store.DeploymentCheckpointReview, out dispatch.DeploymentCheckpoint) (dispatch.DeploymentCheckpoint, error) {
	record := review.CredentialRecord
	if record == nil || record.Kind != "plan" || record.PlanID != q.PlanID || record.Requester != requester || record.App != string(app.Name) || record.TargetHash != targetHash {
		return out, result.New(result.Conflict, nil)
	}
	for _, scope := range review.CredentialScopes {
		if string(scope.Database.Name) == q.Database && scope.Database.ReplicaBindingID == record.BindingID && scope.Replica.EpochID == record.EpochID && scope.Replica.Destination.Reference == record.Destination && scope.Replica.Destination.CredentialRef == record.CredentialRef {
			out.PolicyChanged = record.PolicyHash != policyHash
			return out, nil
		}
	}
	return out, result.New(result.Conflict, nil)
}
