//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/store"
)

// probeSQLiteChangePrefix runs before journal entry. The access and ID must come
// from the qualified Store reader; this comparison does not grant provider access.
func probeSQLiteChangePrefix(ctx context.Context, m sqliteswap.Manifest, id string, a store.SQLiteEpochAccess, credentials restore.Credentials) (*store.SQLiteChangePrefixObservation, error) {
	if !dataHash(id) || a.EpochID != m.NewEpoch || a.Prefix != m.NewPrefix || a.BindingID != m.Facts.BindingID || a.PolicySHA256 != m.Facts.PolicySHA256 || a.TargetSHA256 != m.Facts.TargetSHA256 || a.Requester != m.Requester.String() || a.App != m.Facts.App || a.Version == 0 || a.ReviewSHA256 != m.Review.SHA256 {
		return nil, errSQLiteSwap
	}
	raw, err := sqliteswap.EncodeManifest(m)
	if err != nil {
		return nil, errSQLiteSwap
	}
	sum := sha256.Sum256(raw)
	if a.PlanID != "sha256:"+hex.EncodeToString(sum[:]) {
		return nil, errSQLiteSwap
	}
	d := a.Destination
	probe := restore.ProbeRemote(ctx, restore.Destination{Endpoint: d.Endpoint, Region: d.Region, Bucket: d.Bucket, Prefix: a.Prefix, PathStyle: d.PathStyle}, credentials)
	if probe.State != restore.RemoteEmpty {
		return nil, errSQLiteSwap
	}
	return &store.SQLiteChangePrefixObservation{AccessID: id, EpochID: a.EpochID, Endpoint: d.Endpoint, Bucket: d.Bucket, Prefix: a.Prefix, Probe: probe}, nil
}

func (s *sqliteChangeSource) setPrefix(o store.SQLiteChangePrefixObservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !dataHash(o.AccessID) || o.Probe.State != restore.RemoteEmpty || o.Probe.ObservedAt.IsZero() || time.Since(o.Probe.ObservedAt) < 0 || time.Since(o.Probe.ObservedAt) > time.Minute {
		return errSQLiteSwap
	}
	s.prefix = &o
	return nil
}
func dataHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' && r < 'a' || r > 'f' {
			return false
		}
	}
	return true
}
