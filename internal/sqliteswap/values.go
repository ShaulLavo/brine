package sqliteswap

import (
	"errors"
	"math"
	"regexp"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

var ErrRecord = errors.New("invalid SQLite swap record")
var ErrLimit = errors.New("SQLite swap record limit exceeded")

var operationID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
var appName = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Facts describes control state for comparison, not an authority token.
// Their authenticity and freshness come from the caller's protected store joins.
type Facts struct {
	App           string                `json:"app"`
	IncarnationID data.AppIncarnationID `json:"incarnation_id"`
	DatabaseID    data.DatabaseID       `json:"database_id"`
	BindingID     data.ReplicaBindingID `json:"binding_id"`
	EpochID       data.ReplicaEpochID   `json:"epoch_id"`
	ReleaseID     string                `json:"release_id"`
	Generation    uint64                `json:"generation"`
	GenerationID  string                `json:"generation_id"`
	DesiredSHA256 string                `json:"desired_sha256"`
	PolicySHA256  string                `json:"policy_sha256"`
	TargetSHA256  string                `json:"target_sha256"`
}

func (f Facts) Validate() error {
	if !appName.MatchString(f.App) || !data.ValidID(string(f.IncarnationID)) || !data.ValidID(string(f.DatabaseID)) || !data.ValidID(string(f.BindingID)) || !data.ValidID(string(f.EpochID)) || !operationID.MatchString(f.ReleaseID) || f.Generation > math.MaxInt64 || !data.ValidID(f.GenerationID) || !digest(f.DesiredSHA256) || !digest(f.PolicySHA256) || !digest(f.TargetSHA256) {
		return ErrRecord
	}
	return nil
}

type PreparedRef struct {
	PreparationID  string                  `json:"preparation_id"`
	PreparedSHA256 string                  `json:"prepared_sha256"`
	Source         sqliteprep.RemoteSource `json:"source"`
	FenceID        data.FenceID            `json:"fence_id"`
	FenceOwnerOpID string                  `json:"fence_owner_op_id"`
	StoppedSHA256  string                  `json:"stopped_sha256"`
	PreparedAt     time.Time               `json:"prepared_at"`
	VerifiedAt     time.Time               `json:"verified_at"`
	ExpiresAt      time.Time               `json:"expires_at"`
}

func (r PreparedRef) Validate() error {
	if !data.ValidID(r.PreparationID) || !digest(r.PreparedSHA256) || r.Source.Validate() != nil || !data.ValidID(string(r.FenceID)) || !operationID.MatchString(r.FenceOwnerOpID) || !digest(r.StoppedSHA256) || !utc(r.PreparedAt) || !utc(r.VerifiedAt) || !utc(r.ExpiresAt) {
		return ErrRecord
	}
	if r.VerifiedAt.Before(r.Source.Point.RecordedAt) || r.PreparedAt.Before(r.VerifiedAt) || !r.ExpiresAt.After(r.PreparedAt) || r.ExpiresAt.Sub(r.PreparedAt) > sqliteprep.PointLifetime {
		return ErrRecord
	}
	return nil
}

type ReleaseRef struct {
	ReleaseID         string `json:"release_id"`
	DeclarationSHA256 string `json:"declaration_sha256"`
}

func (r ReleaseRef) Validate() error {
	if !operationID.MatchString(r.ReleaseID) || !digest(r.DeclarationSHA256) {
		return ErrRecord
	}
	return nil
}

func digest(s string) bool { return data.ValidCatalogHash(s) }
func utc(t time.Time) bool {
	return !t.IsZero() && t.Location() == time.UTC && t.Year() >= 2000 && t.Year() <= 9999
}
