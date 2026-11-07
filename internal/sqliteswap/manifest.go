package sqliteswap

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
)

const ManifestLimit = 64 << 10
const ReviewLimit = 8 << 20
const ArtifactLimit = 1 << 20
const ReviewChunkLimit = 128 << 10

type Review struct {
	BudgetSHA256 string                 `json:"budget_sha256"`
	Artifact     []byte                 `json:"artifact"`
	Migration    data.AdditiveMigration `json:"migration"`
}

type ReviewRef struct {
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

// Manifest contains no executable SQL. Its review is stored independently.
type Manifest struct {
	Budget          ResourceBudget              `json:"budget"`
	Purpose         Purpose                     `json:"purpose"`
	Requester       datainit.Requester          `json:"requester"`
	Facts           Facts                       `json:"facts"`
	Safety          PreparedRef                 `json:"safety"`
	Review          ReviewRef                   `json:"review"`
	Source          data.SQLiteSchemaDefinition `json:"source"`
	Destination     data.SQLiteSchemaDefinition `json:"destination"`
	Compatible      []ReleaseRef                `json:"compatible"`
	Bounds          data.InitializationBounds   `json:"bounds"`
	NewEpoch        data.ReplicaEpochID         `json:"new_epoch"`
	NewPrefix       string                      `json:"new_prefix"`
	RetentionSHA256 string                      `json:"retention_sha256"`
	IssuedAt        time.Time                   `json:"issued_at"`
	ExpiresAt       time.Time                   `json:"expires_at"`
}

func EncodeReview(r Review) ([]byte, error) {
	if !digest(r.BudgetSHA256) || len(r.Artifact) == 0 || len(r.Artifact) > ArtifactLimit || len(r.Migration.Statements) == 0 || len(r.Migration.Statements) > 128 {
		return nil, ErrRecord
	}
	raw, err := json.Marshal(r)
	if err != nil || len(raw) > ReviewLimit {
		return nil, ErrLimit
	}
	return raw, nil
}

func DecodeReview(raw []byte) (Review, error) {
	var r Review
	if len(raw) > ReviewLimit || json.Unmarshal(raw, &r) != nil {
		return r, ErrRecord
	}
	canonical, err := EncodeReview(r)
	if err != nil || !bytes.Equal(raw, canonical) {
		return Review{}, ErrRecord
	}
	return r, nil
}

func (m Manifest) Validate() error {
	if m.Budget.Validate() != nil || m.Purpose != MigrateSchema || m.Facts.Validate() != nil || m.Safety.Validate() != nil || !digest(m.Review.SHA256) || m.Review.Size <= 0 || m.Review.Size > ReviewLimit || !m.Bounds.Valid() || !data.ValidID(string(m.NewEpoch)) || m.NewEpoch == m.Facts.EpochID || m.NewPrefix == "" || !digest(m.RetentionSHA256) {
		return ErrRecord
	}
	if !m.Requester.Valid() {
		return ErrRecord
	}
	if !utc(m.IssuedAt) || !utc(m.ExpiresAt) || !m.ExpiresAt.After(m.IssuedAt) || m.ExpiresAt.Sub(m.IssuedAt) > 15*time.Minute || m.ExpiresAt.After(m.Safety.ExpiresAt) || m.IssuedAt.Before(m.Safety.PreparedAt) {
		return ErrRecord
	}
	if m.Source.Database == "" || m.Source.Database != m.Destination.Database || !data.ValidMarker(m.Source.Marker) || !data.ValidMarker(m.Destination.Marker) || m.Source.Marker == m.Destination.Marker || !digest(m.Source.CatalogSHA256) || !digest(m.Destination.CatalogSHA256) || m.Source.CatalogSHA256 == m.Destination.CatalogSHA256 || len(m.Compatible) == 0 || len(m.Compatible) > 9 || m.Compatible[0].ReleaseID != m.Facts.ReleaseID {
		return ErrRecord
	}
	seen := map[string]bool{}
	for _, r := range m.Compatible {
		if r.Validate() != nil || seen[r.ReleaseID] {
			return ErrRecord
		}
		seen[r.ReleaseID] = true
	}
	return nil
}

func EncodeManifest(m Manifest) ([]byte, error) {
	if m.Validate() != nil {
		return nil, ErrRecord
	}
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > ManifestLimit {
		return nil, ErrLimit
	}
	return raw, nil
}
func DecodeManifest(raw []byte) (Manifest, error) {
	var m Manifest
	if len(raw) > ManifestLimit || json.Unmarshal(raw, &m) != nil {
		return m, ErrRecord
	}
	canonical, err := EncodeManifest(m)
	if err != nil || !bytes.Equal(raw, canonical) {
		return Manifest{}, ErrRecord
	}
	return m, nil
}
