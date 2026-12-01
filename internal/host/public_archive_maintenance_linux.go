//go:build linux

package host

import (
	"context"
	"path/filepath"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/dispatch"
)

type publicArchiveMaintenance struct {
	maintenance archive.MaintenanceService
	credentials backupcredentials.ArchiveService
}

func (o publicArchiveMaintenance) ArchiveStatus(ctx context.Context, a dispatch.ArchiveMaintenanceStatusArgs) (archive.MaintenanceStatus, error) {
	return o.maintenance.Status(ctx, a.ArchiveID)
}
func (o publicArchiveMaintenance) PlanArchiveCredentials(ctx context.Context, a dispatch.ArchiveCredentialPlanArgs) (backupcredentials.ArchivePlan, error) {
	return o.credentials.Plan(ctx, a.ArchiveID, a.Binding, a.Epoch, a.ExpiresAt)
}
func (o publicArchiveMaintenance) SetArchiveCredentials(ctx context.Context, a dispatch.ArchiveCredentialSetArgs) (backupcredentials.ArchiveReceipt, error) {
	return o.credentials.DeliverScoped(ctx, a.ArchiveID, a.Binding, a.Epoch, a.PlanID, a.Packet)
}
func newPublicArchiveMaintenance(maintenance archive.MaintenanceService, credentials backupcredentials.ArchiveService) publicArchiveMaintenance {
	originalLock := credentials.Lock
	credentials.Lock = func(ctx context.Context) (func() error, error) {
		release, err := originalLock(ctx)
		if err != nil {
			return nil, err
		}
		if err = ensurePrivateChild(filepath.Dir(credentials.Files.Root), "credentials"); err != nil {
			_ = release()
			return nil, err
		}
		return release, nil
	}
	return publicArchiveMaintenance{maintenance: maintenance, credentials: credentials}
}
