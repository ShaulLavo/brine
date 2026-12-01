package archive

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

type Journal interface {
	SaveArchivePlan(context.Context, Plan) error
	LoadArchivePlan(context.Context, string) (Plan, error)
	ReadArchiveOperation(context.Context, string) (Operation, bool, error)
	AdvanceArchive(context.Context, Operation, Stage) (Operation, error)
	SaveArchiveCoverage(context.Context, Operation, []Coverage) (Operation, error)
	SaveArchiveManifest(context.Context, Operation, Manifest) (Operation, error)
	ReadArchiveManifest(context.Context, data.ArchiveID) (Manifest, error)
}

type Host interface {
	Facts(context.Context, string) (Plan, error)
	StopWriters(context.Context, Plan) error
	WritersStopped(context.Context, Plan) (bool, error)
	Cover(context.Context, Plan, Database, string, time.Time) (Coverage, error)
	StopReplicas(context.Context, Plan) error
	ReplicasStopped(context.Context, Plan) (bool, error)
	AcquireLifetimeLocks(context.Context, Plan) (func() error, error)
}

type Service struct {
	Journal   Journal
	Host      Host
	Requester string
	Operation string
	Authorize func(context.Context) error
	Lock      func(context.Context) (func() error, error)
	Now       func() time.Time
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}
func (s Service) guard(ctx context.Context) (func() error, error) {
	if s.Journal == nil || s.Host == nil || s.Authorize == nil || s.Lock == nil || !requesterName.MatchString(s.Requester) || s.Authorize(ctx) != nil {
		return nil, ErrRefused
	}
	return s.Lock(ctx)
}
func (s Service) Plan(ctx context.Context, app string) (p Plan, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if !appName.MatchString(app) {
		return p, ErrRefused
	}
	release, err := s.guard(ctx)
	if err != nil {
		return p, err
	}
	defer func() { err = errors.Join(err, release()) }()
	p, err = s.Host.Facts(ctx, app)
	if err != nil {
		return Plan{}, err
	}
	if !preparationCoverageSupported(p.Candidate) {
		return Plan{}, ErrRefused
	}
	id, err := data.NewID()
	if err != nil {
		return Plan{}, err
	}
	p.ArchiveID = data.ArchiveID(id)
	p.Requester = s.Requester
	p.CreatedAt = s.now()
	if p.Removal != nil {
		p.Removal.ExpiresAt = removalExpiry(p.CreatedAt, p.Removal.Points)
	}
	roots := map[data.PersistentRoot]bool{}
	p.Trees = nil
	for _, database := range p.Candidate.Databases {
		if roots[database.Reference().Root] {
			continue
		}
		roots[database.Reference().Root] = true
		tree, err := data.CaptureArchiveTree(database.Reference().Root, p.Candidate.Incarnation, p.ArchiveID)
		if err != nil {
			return Plan{}, ErrRefused
		}
		p.Trees = append(p.Trees, tree)
	}
	slices.SortFunc(p.Trees, func(a, b data.ArchiveTree) int {
		if a.Root < b.Root {
			return -1
		}
		if a.Root > b.Root {
			return 1
		}
		return 0
	})
	p.ID, err = p.Fingerprint()
	if err != nil || !p.Valid() {
		return Plan{}, ErrRefused
	}
	return p, s.Journal.SaveArchivePlan(ctx, p)
}

func (s Service) Prepare(ctx context.Context, app, id string) (manifest Manifest, err error) {
	if p, removal, _ := s.removalPlan(ctx, id); removal {
		return s.prepareRemoval(ctx, p, app)
	}
	return Manifest{}, ErrRefused
}

// Initialized coverage currently restores one exact epoch source. Reject known
// unsupported histories before recording a plan or claiming any startup fences.
// Never-written allocations use fresh emptiness evidence, not an epoch restore.
func preparationCoverageSupported(candidate Candidate) bool {
	for _, database := range candidate.Databases {
		if database.Engine() == data.EngineSQLite && database.Written() && len(database.ArchiveBindings()) != 1 {
			return false
		}
	}
	return true
}

func preparationRetentionAdmits(p Plan, now time.Time) bool {
	for _, database := range p.Candidate.Databases {
		if !databaseRetentionAdmits(database, now) {
			return false
		}
	}
	return true
}

func databaseRetentionAdmits(database Database, now time.Time) bool {
	for i, epoch := range database.ArchiveBindings() {
		if !database.Retention()[i].Admits(epoch.Destination, now) {
			return false
		}
	}
	return true
}
