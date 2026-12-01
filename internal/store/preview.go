package store

import (
	"context"
	"errors"
)

var ErrPreviewUnavailable = errors.New("control preview snapshot unavailable")

const maxPreviewBytes = 64 << 20

// OpenPreviewReadOnly reads a bounded, WAL-aware private copy without opening
// live SQLite files or acquiring/creating host or launch locks.
func OpenPreviewReadOnly(ctx context.Context, stateDir string) (*Store, error) {
	return OpenSnapshotReadOnly(ctx, stateDir)
}
