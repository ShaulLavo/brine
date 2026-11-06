//go:build linux

package host

import (
	"context"
	"fmt"
	"slices"

	"github.com/ShaulLavo/brine/internal/dropops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

// App planning and fresh execution facts read the same promises as drop
// materialization. This is observed free-space admission, not a running-app quota.
func (s Service) adjustDropCapacity(ctx context.Context, pol policy.Policy, snapshot *target.Snapshot) error {
	d, enabled := pol.Drops()
	if !enabled || !d.Enabled {
		return nil
	}
	root, err := dropops.PinRoot(s.stateRoot)
	if err != nil {
		return err
	}
	files, err := dropops.OpenFilesystem(s.stateRoot, root)
	if err != nil {
		return err
	}
	defer func() { _ = files.Close() }()
	c, err := files.Capacity(0, 0)
	if err != nil {
		return err
	}
	bytes, inodes, err := s.Store.DropReservedUsage(ctx, c.Filesystem)
	if err != nil {
		return err
	}
	if inodes > 1<<60 {
		return result.New(result.Conflict, nil)
	}
	promised := int64(inodes)
	if promised > 0 && (c.AvailableInodes < d.ReserveFreeInodes || promised > c.AvailableInodes-d.ReserveFreeInodes) {
		return result.New(result.Conflict, nil)
	}
	if snapshot.FreeDiskBytes.Status == target.KnownStatus && snapshot.FreeDiskBytes.Value != nil {
		free := *snapshot.FreeDiskBytes.Value
		snapshot.FreeDiskBytes = target.Known(subtractCapacity(free, bytes))
	}
	if snapshot.PersistentData == nil || snapshot.PersistentData.Status != target.KnownStatus || snapshot.PersistentData.Value == nil {
		return nil
	}
	facts := slices.Clone(*snapshot.PersistentData.Value)
	for i := range facts {
		key := dropCapacityKey(facts[i].Root.Device)
		bytes, inodes, err := s.Store.DropReservedUsage(ctx, key)
		if err != nil {
			return err
		}
		facts[i].Root.FreeBytes = subtractCapacity(facts[i].Root.FreeBytes, bytes)
		facts[i].Root.FreeInodes = subtractCapacity(facts[i].Root.FreeInodes, inodes)
	}
	observation := target.Known(facts)
	snapshot.PersistentData = &observation
	return nil
}
func subtractCapacity(free, reserved uint64) uint64 {
	if reserved > free {
		return 0
	}
	return free - reserved
}
func dropCapacityKey(device uint64) string {
	return "sha256:" + managedServiceHash([]byte(fmt.Sprintf("brine-filesystem-v1:%d", device)))
}
