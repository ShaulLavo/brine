//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"path"
	"sync"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

// sqliteChangeSource owns one original bundle through live -> preserved -> live.
// Store is deliberately absent; transactional rechecks use only retained handles.
type sqliteChangeSource struct {
	mu                          sync.Mutex
	closed                      bool
	tree                        *sqliteSwapTree
	source                      *sqliteSource
	hold                        *store.SQLiteSourceHold
	check                       store.SQLiteChangeCheck
	stopped                     sqliteprep.StoppedBundle
	original                    sqliteswap.BundleSeal
	candidate                   *sqliteswap.CandidateSeal
	candidateDir, candidateFile *os.File
	stageIntent                 sqliteswap.Event
	child                       sqliteswap.ConstructionChildState
	childKnown                  bool
	constructionSHA             string
	construction                *sqliteChangeConstruction
	privateInput                *sqliteChangePrivateInput
	schema                      data.SQLiteSchemaObservation
	prefix                      *store.SQLiteChangePrefixObservation
	units                       sqliteChangeUnits
	limits                      sqliteChangeLimits
	synced                      sqliteswap.LayoutState
}

var _ store.SQLiteChangeSource = (*sqliteChangeSource)(nil)

func openSQLiteChangeSource(ctx context.Context, b data.SQLiteDatabaseBinding, check store.SQLiteChangeCheck, hold *store.SQLiteSourceHold, definitions []data.SQLiteSchemaDefinition, units sqliteChangeUnits, limits sqliteChangeLimits, original *sqliteswap.BundleSeal) (*sqliteChangeSource, error) {
	if hold == nil || !sqliteChangeOperationID(check.OperationID) || !sqliteChangeOperationID(check.AttemptOperationID) || sqliteChangeValidateLimits(limits) != nil {
		return nil, errSQLiteSwap
	}
	tree, err := openSQLiteSwapTree(b, check.AttemptOperationID)
	if err != nil {
		return nil, err
	}
	s := &sqliteChangeSource{tree: tree, hold: hold, check: check, units: units, limits: limits, child: sqliteswap.ConstructionChildNotStarted}
	dir, err := tree.originalDirectory(original)
	if err != nil {
		return nil, errors.Join(err, tree.close())
	}
	base := &sqliteSource{root: tree.root, rootPath: tree.rootPath, dir: dir, filename: string(b.Filename), database: b.Name, databaseID: b.DatabaseID, definitions: definitions, members: map[string]*os.File{}, proofs: map[string]memberProof{}}
	base.location, err = base.observeLocation()
	s.source = base
	if err == nil {
		err = s.retainOriginal()
	}
	if err == nil {
		s.stopped, s.original, err = sqliteSwapBundle(ctx, base, limits.SourceBytes)
	}
	if err == nil && original != nil && s.original != *original {
		err = errSQLiteSwap
	}
	if err != nil {
		return nil, errors.Join(err, s.closeHandles())
	}
	return s, nil
}

func (t *sqliteSwapTree) originalDirectory(expected *sqliteswap.BundleSeal) (*os.File, error) {
	for _, relative := range []string{t.live(), t.branch(sqliteswap.PreservingBranch)} {
		dir, err := t.originalAt(relative, expected)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, unix.ENOENT) && !errors.Is(err, errSQLiteSwap) {
			return nil, err
		}
	}
	return nil, errSQLiteSwap
}
func (t *sqliteSwapTree) originalAt(relative string, expected *sqliteswap.BundleSeal) (*os.File, error) {
	parent, err := t.pin(relative)
	if err != nil {
		return nil, err
	}
	dir, err := sqliteSwapOpenLeaf(parent, string(t.database))
	if err != nil {
		return nil, err
	}
	l, err := sqliteSwapLocation(dir)
	if err != nil || expected != nil && l != expected.Directory {
		return nil, errors.Join(errSQLiteSwap, dir.Close())
	}
	return dir, nil
}

func (s *sqliteChangeSource) retainOriginal() error {
	for _, suffix := range sqliteSourceSuffixes {
		if err := s.source.retain(s.tree.filename + suffix); err != nil {
			return err
		}
	}
	return s.source.retain("." + s.tree.filename + "-litestream")
}

func (s *sqliteChangeSource) SQLiteSourceHold() *store.SQLiteSourceHold { return s.hold }

func (s *sqliteChangeSource) RecheckSQLiteChange(ctx context.Context, check store.SQLiteChangeCheck) (store.SQLiteChangeObservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || check.OperationID != s.check.OperationID || check.AttemptOperationID != s.check.AttemptOperationID || check.PlanID != s.check.PlanID {
		return store.SQLiteChangeObservation{}, errSQLiteSwap
	}
	return s.recheck(ctx, check)
}

func (s *sqliteChangeSource) recheck(ctx context.Context, check store.SQLiteChangeCheck) (store.SQLiteChangeObservation, error) {
	o := store.SQLiteChangeObservation{Check: check, ObservedAt: time.Now().UTC(), Durability: store.SQLiteChangeUnsynced}
	if ctx.Err() != nil {
		return o, ctx.Err()
	}
	if err := s.sourceHandles(); err != nil {
		return o, err
	}
	if err := sqliteChangeInputSupport(s.source.dir, s.tree.filename); err != nil {
		return o, err
	}
	b, sealed, err := sqliteSwapBundle(ctx, s.source, s.limits.SourceBytes)
	if err != nil || !s.stopped.Matches(b) || sealed != s.original {
		return o, errors.Join(errSQLiteSwap, err)
	}
	o.Stopped, o.Source = b, sealed
	o.Budget, err = s.observeBudget()
	if err != nil {
		return o, err
	}
	o.Construction, err = s.observeConstruction(check.Stage)
	if err != nil {
		return o, err
	}
	o.Layout, o.Locations, err = s.layout(ctx)
	if err != nil {
		return o, err
	}
	state := sqliteswap.Classify(o.Layout, o.Locations)
	if state == sqliteswap.Conflict && o.Construction == nil {
		return o, errSQLiteSwap
	}
	o.Host, err = s.units.observe(ctx, s.source)
	if err != nil {
		return o, err
	}
	o.Candidate = s.candidate
	o.CandidateSchema = s.schema
	if s.prefix != nil {
		p := *s.prefix
		o.NewPrefix = &p
	}
	if s.synced == state {
		o.Durability = store.SQLiteChangeSynced
	}
	o.ConstructionAbsent, err = s.constructionAbsent()
	if err != nil {
		return o, err
	}
	o.UnitSHA256, err = s.units.hash(ctx)
	return o, err
}

func (s *sqliteChangeSource) layout(ctx context.Context) (sqliteswap.Layout, sqliteswap.LayoutObservation, error) {
	t := s.tree
	l := sqliteswap.Layout{OperationID: t.operation, DatabaseID: t.database, Source: s.original, Candidate: s.candidate}
	var o sqliteswap.LayoutObservation
	parents := []*sqliteswap.Parent{&l.LiveParent, &l.StagedParent, &l.PreservedParent}
	observations := []*sqliteswap.LocationObservation{&o.Live, &o.Staged, &o.Preserved}
	for i, branch := range []sqliteswap.ParentBranch{"", sqliteswap.StagingBranch, sqliteswap.PreservingBranch} {
		p, err := t.parent(branch)
		if err != nil {
			return l, o, err
		}
		*parents[i] = p
		observed, err := s.observeLeaf(ctx, p, branch)
		if err != nil {
			return l, o, err
		}
		*observations[i] = observed
	}
	return l, o, l.Validate()
}

func (s *sqliteChangeSource) observeLeaf(ctx context.Context, p sqliteswap.Parent, branch sqliteswap.ParentBranch) (sqliteswap.LocationObservation, error) {
	if p.Absence != nil {
		return sqliteswap.ObserveAbsent(p), nil
	}
	relative := s.tree.branch(branch)
	if branch == "" {
		relative = s.tree.live()
	}
	parent, err := s.tree.pin(relative)
	if err != nil {
		return sqliteswap.LocationObservation{}, err
	}
	original, err := sqliteSwapLeaf(parent, string(s.tree.database), s.original.Directory)
	if err == nil && original {
		return sqliteswap.ObserveBundle(p, s.original), nil
	}
	if s.candidate != nil {
		return s.observeCandidateLeaf(ctx, parent, p)
	}
	_, err = statxFD(int(parent.Fd()), string(s.tree.database))
	if errors.Is(err, unix.ENOENT) {
		return sqliteswap.ObserveAbsent(p), nil
	}
	if branch == sqliteswap.StagingBranch {
		return sqliteswap.LocationObservation{}, nil
	}
	return sqliteswap.LocationObservation{}, errSQLiteSwap
}

func (s *sqliteChangeSource) observeCandidateLeaf(ctx context.Context, parent *os.File, p sqliteswap.Parent) (sqliteswap.LocationObservation, error) {
	present, err := sqliteSwapLeaf(parent, string(s.tree.database), s.candidate.Directory)
	if err != nil {
		return sqliteswap.LocationObservation{}, err
	}
	if !present {
		return sqliteswap.ObserveAbsent(p), nil
	}
	c, err := sqliteSwapCandidate(ctx, s.candidateDir, s.candidateFile, s.tree.filename, s.limits.CandidateBytes, s.candidate.SHA256)
	if err != nil || c != *s.candidate {
		return sqliteswap.LocationObservation{}, errSQLiteSwap
	}
	return sqliteswap.ObserveCandidate(p, c), nil
}

func (s *sqliteChangeSource) constructionAbsent() (bool, error) {
	p, err := s.tree.parent(sqliteswap.StagingBranch)
	if err != nil || p.Absence != nil {
		return p.Absence != nil, err
	}
	parent, err := s.tree.pin(s.tree.branch(sqliteswap.StagingBranch))
	if err != nil {
		return false, err
	}
	names, err := sqliteSwapNames(parent, 1)
	if err != nil || len(names) != 0 {
		return false, err
	}
	op, err := s.tree.pin(path.Join(s.tree.base, "sqlite-changes", s.tree.operation))
	if err != nil {
		return false, err
	}
	entries, err := sqliteSwapNames(op, 4)
	if err != nil {
		return false, err
	}
	metadataPresent := false
	for _, name := range entries {
		switch name {
		case "staged", "preserved":
		case "input", sqliteChangeConstructionName:
			metadataPresent = true
		default:
			return false, errSQLiteSwap
		}
	}
	return !metadataPresent, nil
}

func (s *sqliteChangeSource) Close() error {
	return s.hold.ReleaseSource(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return nil
		}
		s.closed = true
		return s.closeHandles()
	})
}
func (s *sqliteChangeSource) closeHandles() error {
	var errs []error
	if s.source != nil {
		for _, f := range s.source.members {
			errs = append(errs, f.Close())
		}
		errs = append(errs, s.source.dir.Close())
	}
	for _, f := range []*os.File{s.candidateFile, s.candidateDir} {
		if f != nil {
			errs = append(errs, f.Close())
		}
	}
	if s.construction != nil {
		errs = append(errs, s.construction.close())
	}
	if s.privateInput != nil {
		errs = append(errs, s.privateInput.construction.close())
	}
	if s.tree != nil {
		errs = append(errs, s.tree.close())
	}
	return errors.Join(errs...)
}

func (s *sqliteChangeSource) prepare(ctx context.Context) error {
	return s.effect(ctx, func() error { return s.tree.prepare(ctx) })
}
func (s *sqliteChangeSource) effect(ctx context.Context, run func() error) error {
	// WithSource is the U3 hold-scoped exclusion port. Never acquire it under mu.
	return s.hold.WithSource(ctx, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return errSQLiteSwap
		}
		return run()
	})
}

func (s *sqliteChangeSource) stagedPath() string {
	return path.Join(s.tree.branch(sqliteswap.StagingBranch), string(s.tree.database))
}

func (s *sqliteChangeSource) sourceHandles() error {
	if s.source == nil || s.source.dir == nil || s.tree.checkRoot() != nil {
		return errSQLiteSwap
	}
	for name, file := range s.source.members {
		stat, err := statxFD(int(s.source.dir.Fd()), name)
		if err != nil || !sameInode(file, stat) {
			return errSQLiteSwap
		}
	}
	return nil
}
