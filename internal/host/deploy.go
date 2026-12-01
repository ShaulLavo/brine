package host

import (
	"context"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

// DeploymentState distinguishes missing allocation from unknown live evidence.
// Unknown observations never become permission to initialize or skip a step.
func (s Service) DeploymentState(ctx context.Context, app spec.App) (dispatch.DeploymentState, error) {
	out := dispatch.DeploymentState{Databases: []dispatch.DeploymentDatabase{}}
	if s.Requester == "" || s.Store == nil {
		return out, result.New(result.DispatchOperationRefused, nil)
	}
	pol, desired, err := s.normalizeReviewApp(ctx, app)
	if err != nil {
		return out, err
	}
	review, err := s.Store.BeginDeploymentStateReview(ctx, string(desired.Name), deploymentReservations(desired))
	if err != nil {
		return out, mapReviewError(err)
	}
	input, err := s.observeCoherentReview(ctx, pol, desired, review.Cursor)
	if err != nil {
		return out, err
	}
	out.ReviewHash, err = plan.DeploymentReviewHash(input)
	if err != nil {
		return out, err
	}
	for i, declaration := range desired.Databases {
		item, err := projectDeploymentDatabase(string(declaration.Name), review.Databases[i], input.Snapshot.PersistentData)
		if err != nil {
			return out, err
		}
		out.Databases = append(out.Databases, item)
	}
	return out, nil
}

func (s Service) normalizeReviewApp(ctx context.Context, app spec.App) (policy.Policy, policy.Desired, error) {
	if s.Store == nil || s.Inventory == nil || s.Policy == nil || s.Images == nil {
		return policy.Policy{}, policy.Desired{}, result.New(result.DependencyMissing, nil)
	}
	pol, err := s.Policy.Load(ctx)
	if err != nil {
		var refused *policy.Refusal
		if errors.As(err, &refused) {
			return policy.Policy{}, policy.Desired{}, err
		}
		return policy.Policy{}, policy.Desired{}, result.New(result.DependencyMissing, err)
	}
	desired, err := policy.Normalize(app, pol)
	if err != nil {
		return policy.Policy{}, policy.Desired{}, err
	}
	return pol, desired, nil
}

func (s Service) observeCoherentReview(ctx context.Context, pol policy.Policy, desired policy.Desired, cursor store.ReviewCursor) (plan.Input, error) {
	snap, err := s.Inventory.Collect(ctx)
	if err != nil {
		return plan.Input{}, err
	}
	if snap.Generation.Status != target.KnownStatus || snap.Generation.Value == nil || *snap.Generation.Value != cursor.Generation {
		return plan.Input{}, result.New(result.Conflict, nil)
	}
	image, err := s.Images.Resolve(ctx, desired.Image, target.Platform{OS: "linux", Arch: snap.Arch})
	if err != nil {
		return plan.Input{}, err
	}
	if len(desired.Databases) > 0 {
		observation, err := s.observeDeploymentData(ctx, desired)
		if err != nil {
			return plan.Input{}, err
		}
		snap.PersistentData = &observation
	}
	state, err := s.Store.FinishDeploymentReview(ctx, string(desired.Name), cursor, snap.Identity)
	if err != nil {
		return plan.Input{}, mapReviewError(err)
	}
	if _, err := routingFacts(state, pol, snap); err != nil {
		return plan.Input{}, err
	}
	return plan.Input{Desired: desired, Snapshot: snap, State: state, Image: image}, nil
}

func (s Service) observeDeploymentData(ctx context.Context, desired policy.Desired) (target.Observation[[]target.PersistentDatabase], error) {
	if s.Data == nil {
		return target.Observation[[]target.PersistentDatabase]{Status: target.Unknown}, nil
	}
	return s.Data.Collect(ctx, desired)
}

func deploymentReservations(desired policy.Desired) []store.DataReservation {
	reservations := make([]store.DataReservation, 0, len(desired.Databases))
	for _, declaration := range desired.Databases {
		reservations = append(reservations, store.DataReservation{
			App:         string(desired.Name),
			PolicyHash:  desired.PolicyHash,
			Database:    declaration,
			Destination: findBackupDestination(desired.BackupDestinations, declaration.BackupDestination),
		})
	}
	return reservations
}

func findBackupDestination(destinations []data.Destination, reference data.BackupDestinationRef) data.Destination {
	for _, candidate := range destinations {
		if candidate.Reference == reference {
			return candidate
		}
	}
	return data.Destination{}
}

func projectDeploymentDatabase(name string, review store.DeploymentDatabaseReview, observed *target.Observation[[]target.PersistentDatabase]) (dispatch.DeploymentDatabase, error) {
	item := dispatch.DeploymentDatabase{Name: name}
	if !review.Found || review.Proof == nil || review.Proof.RootProof == nil || review.Proof.MappingProof == nil {
		return item, nil
	}
	if observed == nil || observed.Status != target.KnownStatus || observed.Value == nil {
		return item, result.New(result.Conflict, nil)
	}
	for _, d := range *observed.Value {
		if d.Database.DatabaseID != review.Reserved.Database.DatabaseID {
			continue
		}
		if d.Schema.State == data.Unknown {
			return item, result.New(result.Conflict, nil)
		}
		item.Prepared = true
		item.Initialized = d.Schema.State == data.VerifiedSchema
		item.Credentials = d.Credentials.Status == target.KnownStatus && d.Credentials.Value != nil
		item.Fenced = d.Fenced
		return item, nil
	}
	return item, result.New(result.Conflict, nil)
}

func mapReviewError(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return result.New(result.Conflict, err)
	}
	return err
}

func (s Service) DeploymentOperation(ctx context.Context, query dispatch.DeploymentOperationQuery) (dispatch.DeploymentOperation, error) {
	if s.Requester == "" || s.Store == nil {
		return dispatch.DeploymentOperation{}, result.New(result.DispatchOperationRefused, nil)
	}
	id, err := s.Store.FindDeploymentOperation(ctx, s.Requester, query.Kind, query.PlanID, query.Key)
	return dispatch.DeploymentOperation{OperationID: id}, err
}
