package archive

import (
	"context"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

type DispositionStage string

const (
	CleanupIntent  DispositionStage = "cleanup_intent"
	RuntimeRetired DispositionStage = "runtime_retired"
	RenameIntent   DispositionStage = "rename_intent"
	Renamed        DispositionStage = "renamed"
	Retired        DispositionStage = "retired"
	AbandonIntent  DispositionStage = "abandon_intent"
	Abandoned      DispositionStage = "abandoned"
)

type Disposition struct {
	ArchiveID   data.ArchiveID   `json:"archive_id"`
	Sequence    uint64           `json:"sequence"`
	Stage       DispositionStage `json:"stage"`
	TreeIndex   int              `json:"tree_index"`
	CommittedAt time.Time        `json:"committed_at,omitempty"`
	RetainUntil time.Time        `json:"retain_until,omitempty"`
}

func DispositionNext(old, next Disposition, trees int) bool {
	if !data.ValidID(string(next.ArchiveID)) || next.Sequence != old.Sequence+1 || trees < 1 || trees > 16 || next.TreeIndex < 0 || next.TreeIndex >= trees || old.Sequence != 0 && old.ArchiveID != next.ArchiveID {
		return false
	}
	if next.Stage != Retired && next.Stage != Abandoned && (!next.CommittedAt.IsZero() || !next.RetainUntil.IsZero()) {
		return false
	}
	switch old.Stage {
	case "":
		return old.Sequence == 0 && next.TreeIndex == 0 && (next.Stage == CleanupIntent || next.Stage == AbandonIntent)
	case CleanupIntent:
		return (next.Stage == RuntimeRetired || next.Stage == AbandonIntent) && next.TreeIndex == 0
	case RuntimeRetired:
		return next.Stage == RenameIntent && next.TreeIndex == 0
	case RenameIntent:
		return next.Stage == Renamed && next.TreeIndex == old.TreeIndex
	case Renamed:
		if old.TreeIndex+1 < trees {
			return next.Stage == RenameIntent && next.TreeIndex == old.TreeIndex+1
		}
		return next.Stage == Retired && next.TreeIndex == old.TreeIndex && !next.CommittedAt.IsZero() && next.RetainUntil.Equal(next.CommittedAt.Add(30*24*time.Hour))
	case AbandonIntent:
		return next.Stage == Abandoned && next.TreeIndex == 0 && !next.CommittedAt.IsZero() && next.RetainUntil.IsZero()
	default:
		return false
	}
}

type DispositionJournal interface {
	LoadArchivePlanByArchive(context.Context, data.ArchiveID) (Plan, error)
	ReadArchiveDisposition(context.Context, data.ArchiveID) (Disposition, bool, error)
	AdvanceArchiveDisposition(context.Context, Operation, Disposition, Disposition) (Disposition, error)
}
type DispositionHost interface {
	VerifyArchiveRuntime(context.Context, Plan) error
	RecheckArchive(context.Context, Plan, Operation, bool) error
	RetireArchiveRuntime(context.Context, Plan) error
	ArchiveRuntimeStopped(context.Context, Plan) (bool, error)
}

// Abandon restores ordinary managed startup permission; it never starts a writer
// or moves data. A committed app can then use the normal start plan/apply path.
func (s Service) Abandon(ctx context.Context, id data.ArchiveID) (Disposition, error) {
	if p, ok := s.removalForArchive(ctx, id); ok {
		return s.disposeRemoval(ctx, p, true, false)
	}
	return Disposition{}, ErrRefused
}
func (s Service) Retire(ctx context.Context, id data.ArchiveID) (Disposition, error) {
	if p, ok := s.removalForArchive(ctx, id); ok {
		return s.disposeRemoval(ctx, p, false, false)
	}
	return Disposition{}, ErrRefused
}
