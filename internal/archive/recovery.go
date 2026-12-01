package archive

import (
	"context"
	"errors"
	"time"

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
	// CheckArchiveRecovery verifies retained ownership, held fences, both path
	// locations, current schema/retention and freshly restored original coverage.
	// It must independently prove writer and replicator quiescence without stops.
	CheckArchiveRecovery(context.Context, Plan, Operation, Manifest) error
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
	if !data.ValidID(string(id)) {
		return out, ErrRefused
	}
	release, err := s.guard(ctx)
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, release()) }()
	_, _, out, err = s.inspectRecovery(ctx, id)
	return out, err
}
func (s Service) inspectRecovery(ctx context.Context, id data.ArchiveID) (p Plan, o Operation, out Inspection, err error) {
	journal, ok := s.Journal.(DispositionJournal)
	if !ok {
		return p, o, out, ErrRefused
	}
	p, err = journal.LoadArchivePlanByArchive(ctx, id)
	if err != nil || !p.Valid() || p.ArchiveID != id || p.Requester != s.Requester {
		return p, o, out, ErrRefused
	}
	d, exists, err := journal.ReadArchiveDisposition(ctx, id)
	if err != nil || !exists {
		return p, o, out, ErrRecovery
	}
	out.Disposition = d
	if d.Stage == Retired || d.Stage == Abandoned {
		return p, o, out, nil
	}
	o, exists, err = s.Journal.ReadArchiveOperation(ctx, p.ID)
	if err != nil || !exists || o.PlanID != p.ID || o.ArchiveID != id || o.Stage != Prepared || o.Sequence != 8 {
		return p, o, out, ErrRecovery
	}
	host, ok := s.Host.(RecoveryHost)
	if !ok {
		return p, o, out, ErrRefused
	}
	out.Runtime, err = host.InspectArchiveRuntime(ctx, p)
	if err != nil {
		return p, o, out, ErrRecovery
	}
	var valid bool
	out.Trees, valid = inspectTrees(p, d)
	out.CanReconcile = valid && out.Runtime.Complete && allTreesArchived(out.Trees) && settledCompleteDisposition(d, len(p.Trees))
	return p, o, out, nil
}

// Reconcile records a positively proven completed retirement under the host
// lock. It never re-issues runtime retirement or an uncertain tree rename;
// only parent-directory sync and missing terminal receipts are written.
func (s Service) Reconcile(ctx context.Context, id data.ArchiveID) (out Disposition, err error) {
	if p, ok := s.removalForArchive(ctx, id); ok {
		return s.disposeRemoval(ctx, p, false, true)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if !data.ValidID(string(id)) {
		return out, ErrRefused
	}
	release, err := s.guard(ctx)
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, release()) }()
	p, o, inspection, err := s.inspectRecovery(ctx, id)
	out = inspection.Disposition
	if err != nil {
		return out, err
	}
	if out.Stage == Retired {
		return out, s.retireArchivedBackups(ctx, p)
	}
	if out.Stage == Abandoned {
		return out, nil
	}
	if !inspection.CanReconcile {
		return out, ErrRecovery
	}
	host := s.Host.(RecoveryHost)
	journal := s.Journal.(DispositionJournal)
	m, err := s.Journal.ReadArchiveManifest(ctx, id)
	if err != nil || !m.Valid() || m.OperationID != o.ID || m.Plan.ID != p.ID {
		return out, ErrRecovery
	}
	unlock, err := s.Host.AcquireLifetimeLocks(ctx, p)
	if err != nil {
		return out, ErrRecovery
	}
	defer func() { err = errors.Join(err, unlock()) }()
	check := func() error {
		if err := host.CheckArchiveRecovery(ctx, p, o, m); err != nil {
			return err
		}
		rt, err := host.InspectArchiveRuntime(ctx, p)
		if err != nil || !rt.Complete {
			return ErrRecovery
		}
		return nil
	}
	if check() != nil {
		return out, ErrRecovery
	}
	advance := func(stage DispositionStage, index int) error {
		next := Disposition{ArchiveID: id, Sequence: out.Sequence + 1, Stage: stage, TreeIndex: index}
		if stage == Retired {
			next.CommittedAt = s.now()
			next.RetainUntil = next.CommittedAt.Add(30 * 24 * time.Hour)
			out, err = journal.FinishArchiveDisposition(ctx, o, out, next)
		} else {
			out, err = journal.AdvanceArchiveDisposition(ctx, o, out, next)
		}
		return err
	}
	for out.Stage != Retired {
		if ctx.Err() != nil || check() != nil {
			return out, ErrRecovery
		}
		trees, valid := inspectTrees(p, out)
		if !valid || !allTreesArchived(trees) {
			return out, ErrRecovery
		}
		err = settleCompletedLegacyStep(p, id, out, advance)
		if err != nil {
			return out, ErrRecovery
		}
	}
	return out, nil
}

func settleCompletedLegacyStep(p Plan, id data.ArchiveID, out Disposition, advance func(DispositionStage, int) error) error {
	switch out.Stage {
	case RenameIntent:
		if out.TreeIndex != len(p.Trees)-1 {
			return ErrRecovery
		}
		if err := data.SyncArchivedTree(p.Trees[out.TreeIndex], p.Candidate.Incarnation, id); err != nil {
			return err
		}
		return advance(Renamed, out.TreeIndex)
	case Renamed:
		if out.TreeIndex != len(p.Trees)-1 {
			return ErrRecovery
		}
		return advance(Retired, out.TreeIndex)
	default:
		return ErrRecovery
	}
}
