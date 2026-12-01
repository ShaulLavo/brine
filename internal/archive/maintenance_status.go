package archive

import (
	"context"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

type MaintenanceAdmission struct {
	TargetHash        string
	PolicyHash        string
	RetentionAdmitted bool
}

type MaintenanceJournal interface {
	LoadArchivePlanByArchive(context.Context, data.ArchiveID) (Plan, error)
	ReadArchiveDisposition(context.Context, data.ArchiveID) (Disposition, bool, error)
	ReadArchiveManifest(context.Context, data.ArchiveID) (Manifest, error)
}

type MaintenanceHost interface {
	ArchiveMaintenanceAdmission(context.Context, Plan, Disposition) (MaintenanceAdmission, error)
	ArchiveCredentialHealth(context.Context, Plan) ([]CredentialHealth, error)
}

type MaintenanceService struct {
	Journal   MaintenanceJournal
	Host      MaintenanceHost
	Requester string
	Authorize func(context.Context) error
	Lock      func(context.Context) (func() error, error)
	Now       func() time.Time
}

func (s MaintenanceService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s MaintenanceService) guard(ctx context.Context) (func() error, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if s.Journal == nil || s.Host == nil || s.Authorize == nil || s.Lock == nil || !requesterName.MatchString(s.Requester) {
		return nil, ErrRefused
	}
	if err := s.Authorize(ctx); err != nil {
		return nil, err
	}
	return s.Lock(ctx)
}

func (s MaintenanceService) retained(ctx context.Context, id data.ArchiveID) (Plan, Disposition, Manifest, error) {
	if !data.ValidID(string(id)) {
		return Plan{}, Disposition{}, Manifest{}, ErrRefused
	}
	p, err := s.Journal.LoadArchivePlanByArchive(ctx, id)
	if err != nil || !p.Valid() || p.ArchiveID != id || p.Requester != s.Requester {
		return Plan{}, Disposition{}, Manifest{}, ErrRefused
	}
	d, exists, err := s.Journal.ReadArchiveDisposition(ctx, id)
	if err != nil || !exists || d.Stage != Retired || d.ArchiveID != id || !d.RetainUntil.Equal(d.CommittedAt.Add(30*24*time.Hour)) {
		return Plan{}, Disposition{}, Manifest{}, ErrRefused
	}
	m, err := s.Journal.ReadArchiveManifest(ctx, id)
	if err != nil || !m.Valid() || m.Plan.ID != p.ID || m.Plan.ArchiveID != id {
		return Plan{}, Disposition{}, Manifest{}, ErrRefused
	}
	return p, d, m, nil
}

// CredentialHealth contains metadata only, never environment bytes or values.
type CredentialHealth struct {
	BindingID     data.ReplicaBindingID `json:"binding_id"`
	EpochID       data.ReplicaEpochID   `json:"epoch_id"`
	ReceivedAt    time.Time             `json:"received_at"`
	AgeSeconds    int64                 `json:"age_seconds"`
	ExpiresAt     *time.Time            `json:"expires_at,omitempty"`
	Missing       bool                  `json:"missing"`
	Expired       bool                  `json:"expired"`
	RenewalNeeded bool                  `json:"renewal_needed"`
}

type MaintenanceStatus struct {
	ArchiveID   data.ArchiveID     `json:"archive_id"`
	State       string             `json:"state"`
	ObservedAt  time.Time          `json:"observed_at"`
	RetiredAt   time.Time          `json:"retired_at"`
	RetainUntil time.Time          `json:"retain_until"`
	Reason      string             `json:"reason,omitempty"`
	Credentials []CredentialHealth `json:"credentials,omitempty"`
}

// Status never contacts the provider or refreshes evidence.
func (s MaintenanceService) Status(ctx context.Context, id data.ArchiveID) (out MaintenanceStatus, err error) {
	release, err := s.guard(ctx)
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, release()) }()
	p, d, _, err := s.retained(ctx, id)
	if err != nil {
		return out, err
	}
	out = MaintenanceStatus{ArchiveID: id, State: "retained", ObservedAt: s.now(), RetiredAt: d.CommittedAt, RetainUntil: d.RetainUntil}
	if !out.ObservedAt.Before(d.RetainUntil) {
		out.State = "expired"
		return out, nil
	}
	admission, admissionErr := s.Host.ArchiveMaintenanceAdmission(ctx, p, d)
	out.Credentials, err = s.Host.ArchiveCredentialHealth(ctx, p)
	if err != nil || !credentialHealthMatches(p, out.Credentials, out.ObservedAt) {
		out.State = "degraded"
		out.Reason = "credential_observation_refused"
		return out, nil
	}
	for _, health := range out.Credentials {
		if health.Missing || health.Expired || health.RenewalNeeded {
			out.State = "degraded"
			out.Reason = "credential_renewal_required"
			return out, nil
		}
	}
	if admissionErr != nil || verifyArchiveAllocations(p) != nil {
		out.State = "degraded"
		out.Reason = "current_admission_refused"
		return out, nil
	}
	for _, database := range p.Candidate.Databases {
		if database.Written() && !admission.RetentionAdmitted {
			out.State = "degraded"
			out.Reason = "destination_retention_unknown"
			return out, nil
		}
	}
	for _, tree := range p.Trees {
		if data.VerifyArchivedTree(tree, p.Candidate.Incarnation, id) != nil {
			out.State = "degraded"
			out.Reason = "archive_identity_refused"
			return out, nil
		}
	}
	return out, nil
}

func verifyArchiveAllocations(p Plan) error {
	for _, d := range p.Candidate.Databases {
		if err := verifyDatabaseAllocation(d, p.ArchiveID, true); err != nil {
			return err
		}
	}
	return nil
}

func credentialHealthMatches(p Plan, health []CredentialHealth, now time.Time) bool {
	type scope struct {
		binding data.ReplicaBindingID
		epoch   data.ReplicaEpochID
	}
	expected := map[scope]bool{}
	for _, database := range p.Candidate.Databases {
		if !database.Written() {
			continue
		}
		for _, binding := range database.ArchiveBindings() {
			expected[scope{binding.BindingID, binding.EpochID}] = true
		}
	}
	if len(expected) != len(health) {
		return false
	}
	for _, item := range health {
		key := scope{item.BindingID, item.EpochID}
		if !expected[key] {
			return false
		}
		delete(expected, key)
		if !item.Missing && (item.ReceivedAt.IsZero() || now.Before(item.ReceivedAt) || item.AgeSeconds < 0) {
			return false
		}
		if item.ExpiresAt != nil && (!now.Before(*item.ExpiresAt) != item.Expired || !now.Add(3*time.Minute).Before(*item.ExpiresAt) && !item.RenewalNeeded) {
			return false
		}
	}
	return len(expected) == 0
}
