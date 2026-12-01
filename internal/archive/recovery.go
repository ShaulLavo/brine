package archive

import (
	"context"

	"github.com/ShaulLavo/brine/internal/data"
)

type RuntimeInspection struct {
	Complete bool `json:"complete"`
}
type TreeInspection struct {
	Index    int    `json:"index"`
	Location string `json:"location"`
}
type Inspection struct {
	Preparation *PreparationInspection `json:"preparation,omitempty"`
	Disposition Disposition            `json:"disposition"`
	Runtime     RuntimeInspection      `json:"runtime"`
	Trees       []TreeInspection       `json:"trees"`
	// CanReconcile describes journal/artifact structure only. Reconcile must
	// independently recheck current ownership, quiescence and remote coverage.
	CanReconcile bool `json:"can_reconcile"`
}

type RecoveryHost interface {
	InspectArchiveRuntime(context.Context, Plan) (RuntimeInspection, error)
	ReconcileArchiveRuntime(context.Context, Plan) error
}

func inspectTrees(p Plan, d Disposition) ([]TreeInspection, bool) {
	trees := make([]TreeInspection, len(p.Trees))
	valid := d.ArchiveID == p.ArchiveID && d.Sequence > 0 && d.TreeIndex >= 0 && d.TreeIndex < len(p.Trees)
	for i, t := range p.Trees {
		location := "unknown"
		if data.VerifyUnarchivedTree(t, p.Candidate.Incarnation, p.ArchiveID) == nil {
			location = "source"
		} else if data.VerifyArchivedTree(t, p.Candidate.Incarnation, p.ArchiveID) == nil {
			location = "archive"
		}
		trees[i] = TreeInspection{Index: i, Location: location}
		expected := "source"
		if d.Stage == RenameIntent && i < d.TreeIndex || d.Stage == Renamed && i <= d.TreeIndex {
			expected = "archive"
		}
		if location == "unknown" || location != expected && !(d.Stage == RenameIntent && i == d.TreeIndex && location == "archive") {
			valid = false
		}
	}
	return trees, valid
}

func allTreesArchived(trees []TreeInspection) bool {
	if len(trees) == 0 {
		return false
	}
	for _, t := range trees {
		if t.Location != "archive" {
			return false
		}
	}
	return true
}

func allTreesAtSource(trees []TreeInspection) bool {
	if len(trees) == 0 {
		return false
	}
	for _, t := range trees {
		if t.Location != "source" {
			return false
		}
	}
	return true
}

func settledCompleteDisposition(d Disposition, treeCount int) bool {
	if treeCount <= 0 {
		return false
	}
	last := treeCount - 1
	return (d.Stage == RenameIntent || d.Stage == Renamed) && d.TreeIndex == last
}

// Inspect changes no journal or runtime artifact. Terminal receipts are historical
// and do not inspect a subsequently recreated incarnation.
func (s Service) Inspect(ctx context.Context, id data.ArchiveID) (out Inspection, err error) {
	if p, ok := s.removalForArchive(ctx, id); ok {
		return s.inspectRemoval(ctx, p)
	}
	return out, ErrRefused
}

// Reconcile records a positively proven completed retirement under the host
// lock. It never re-issues runtime retirement or an uncertain tree rename;
// only parent-directory sync and missing terminal receipts are written.
func (s Service) Reconcile(ctx context.Context, id data.ArchiveID) (out Disposition, err error) {
	if p, ok := s.removalForArchive(ctx, id); ok {
		return s.disposeRemoval(ctx, p, false, true)
	}
	return out, ErrRefused
}
