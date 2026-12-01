//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/replication"
)

// Retired maintenance checks original binding identities and both original and
// archived mount paths, never the app-name service a fresh incarnation may own.
func (h archiveHost) maintenanceQuiescent(ctx context.Context, p archive.Plan) error {
	for _, variant := range p.Candidate.Databases {
		database, sqlite := variant.SQLite()
		if !sqlite {
			return archive.ErrRefused
		}
		for _, binding := range database.Epochs {
			name, err := replication.ServiceName(string(binding.BindingID))
			if err != nil {
				return archive.ErrRefused
			}
			stopped, err := h.serviceStopped(ctx, name, false)
			if err != nil {
				return archive.ErrRefused
			}
			if !stopped {
				stopped, err = h.serviceStopped(ctx, name, true)
			}
			if err != nil || !stopped {
				return archive.ErrRefused
			}
		}
	}
	both := p
	both.Trees = append([]data.ArchiveTree(nil), p.Trees...)
	for _, tree := range p.Trees {
		tree.SourceRelative = tree.ArchiveRelative
		both.Trees = append(both.Trees, tree)
	}
	stopped, err := h.archiveContainersStopped(ctx, both)
	if err != nil || !stopped {
		return archive.ErrRefused
	}
	return nil
}

func (h archiveHost) ArchiveMaintenanceAdmission(ctx context.Context, p archive.Plan, d archive.Disposition) (out archive.MaintenanceAdmission, err error) {
	if !p.Valid() || d.Stage != archive.Retired || d.ArchiveID != p.ArchiveID || !d.RetainUntil.Equal(d.CommittedAt.Add(30*24*time.Hour)) {
		return out, archive.ErrRefused
	}
	original, err := h.service.Store.LoadArchivePlanByArchive(ctx, p.ArchiveID)
	if err != nil || !reflect.DeepEqual(original, p) {
		return out, archive.ErrRefused
	}
	retired, exists, err := h.service.Store.ReadArchiveDisposition(ctx, p.ArchiveID)
	if err != nil || !exists || !reflect.DeepEqual(retired, d) {
		return out, archive.ErrRefused
	}
	manifest, err := h.service.Store.ReadArchiveManifest(ctx, p.ArchiveID)
	if err != nil || !manifest.Valid() || manifest.Plan.ID != p.ID {
		return out, archive.ErrRefused
	}
	pol, err := h.service.Policy.Load(ctx)
	if err != nil {
		return out, archive.ErrRefused
	}
	snapshot, err := h.service.Inventory.Collect(ctx)
	if err != nil {
		return out, archive.ErrRefused
	}
	raw, err := json.Marshal(snapshot.Identity)
	if err != nil {
		return out, err
	}
	sum := sha256.Sum256(raw)
	out.TargetHash = "sha256:" + hex.EncodeToString(sum[:])
	out.PolicyHash = pol.Hash()
	out.RetentionAdmitted = true
	if out.TargetHash != p.TargetHash {
		return out, archive.ErrRefused
	}
	for _, variant := range p.Candidate.Databases {
		admitted, err := h.archiveMaintenanceDatabase(ctx, p, manifest, variant, pol)
		if err != nil {
			return out, err
		}
		out.RetentionAdmitted = out.RetentionAdmitted && admitted
	}
	if h.maintenanceQuiescent(ctx, p) != nil {
		return out, archive.ErrRefused
	}
	return out, nil
}

func (h archiveHost) archiveCredentialScope(ctx context.Context, id, binding, epoch string) (out backupcredentials.ArchiveScope, err error) {
	if !data.ValidID(id) || !data.ValidID(binding) || !data.ValidID(epoch) {
		return out, archive.ErrRefused
	}
	p, err := h.service.Store.LoadArchivePlanByArchive(ctx, data.ArchiveID(id))
	if err != nil || !p.Valid() || p.Requester != h.service.Requester {
		return out, archive.ErrRefused
	}
	d, exists, err := h.service.Store.ReadArchiveDisposition(ctx, p.ArchiveID)
	if err != nil || !exists || !time.Now().Before(d.RetainUntil) {
		return out, archive.ErrRefused
	}
	admission, err := h.ArchiveMaintenanceAdmission(ctx, p, d)
	if err != nil {
		return out, err
	}
	for _, tree := range p.Trees {
		if data.VerifyArchivedTree(tree, p.Candidate.Incarnation, p.ArchiveID) != nil {
			return out, archive.ErrRefused
		}
	}
	for _, variant := range p.Candidate.Databases {
		for _, recorded := range variant.ArchiveBindings() {
			if string(recorded.BindingID) == binding && string(recorded.EpochID) == epoch {
				return backupcredentials.ArchiveScope{ArchiveID: id, Binding: binding, Epoch: epoch, CredentialRef: recorded.Destination.CredentialRef, Destination: string(recorded.Destination.Reference), TargetHash: admission.TargetHash, PolicyHash: admission.PolicyHash, RetainUntil: d.RetainUntil}, nil
			}
		}
	}
	return out, archive.ErrRefused
}

var _ archive.MaintenanceHost = archiveHost{}

func (h archiveHost) ArchiveCredentialHealth(ctx context.Context, p archive.Plan) ([]archive.CredentialHealth, error) {
	var out []archive.CredentialHealth
	for _, variant := range p.Candidate.Databases {
		health, err := h.archiveDatabaseHealth(ctx, p, variant)
		if err != nil {
			return nil, err
		}
		out = append(out, health...)
	}
	return out, nil
}
