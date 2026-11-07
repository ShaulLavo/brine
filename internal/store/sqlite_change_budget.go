package store

import (
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func admitSQLiteChangeBudget(m sqliteswap.Manifest, o SQLiteChangeObservation, stage sqliteswap.Stage) error {
	if o.Budget == nil || o.Budget.Device != o.Source.Directory.Device || o.Budget.MountID != o.Source.Directory.MountID || o.Budget.Budget != m.Budget || m.Budget.Validate() != nil {
		return &sqliteswap.Refusal{Code: "insufficient_disk"}
	}
	b := m.Budget
	if o.Source.DB.Size < 0 || o.Source.WAL.Size < 0 || o.Source.DB.Size > b.InputDBBytes || o.Source.WAL.Size > b.InputWALBytes || o.Source.DB.Size > b.SourceBytes-o.Source.WAL.Size {
		return &sqliteswap.Refusal{Code: "insufficient_disk"}
	}
	if stage == sqliteswap.Claimed || stage == sqliteswap.StageIntent {
		required, err := b.RequiredFreeBytes()
		if err != nil || o.Budget.FreeBytes < required || o.Budget.FreeInodes < uint64(b.OwnedFiles+b.CreatedDirectories) || o.Budget.AvailableMemoryBytes < b.MemoryBytes {
			return &sqliteswap.Refusal{Code: "insufficient_disk"}
		}
	}
	if stage == sqliteswap.PreserveIntent && o.Budget.FreeBytes < b.FreeFloorBytes {
		return &sqliteswap.Refusal{Code: "insufficient_disk"}
	}
	return nil
}
