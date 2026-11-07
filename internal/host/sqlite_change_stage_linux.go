//go:build linux

package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"golang.org/x/sys/unix"
)

type sqliteChangeOwned struct {
	name          string
	file          *os.File
	device, inode uint64
}
type sqliteChangeConstruction struct {
	dir   *os.File
	files []sqliteChangeOwned
}

func (s *sqliteChangeSource) stageMigration(ctx context.Context, m data.AdditiveMigration, checks []data.RestoreInvariant, intent sqliteswap.Event) error {
	return s.effect(ctx, func() error {
		if intent.Stage() != sqliteswap.StageIntent || intent.SHA256() != s.stageIntent.SHA256() || s.construction == nil || s.privateInput == nil {
			return errSQLiteSwap
		}
		return s.stageMigrationLocked(ctx, m, checks)
	})
}
func (s *sqliteChangeSource) prepareMigration(ctx context.Context, intent sqliteswap.Event) error {
	return s.effect(ctx, func() error {
		if intent.Stage() != sqliteswap.StageIntent || !dataHash(intent.SHA256()) || s.construction != nil {
			return errSQLiteSwap
		}
		s.stageIntent = intent
		return s.prepareMigrationLocked(ctx)
	})
}
func (s *sqliteChangeSource) prepareMigrationLocked(ctx context.Context) error {
	if err := sqliteChangeInputSupport(s.source.dir, s.tree.filename); err != nil {
		return err
	}
	host, err := s.units.observe(ctx, s.source)
	if err != nil || !host.Owned || !host.JobsAbsent || !host.WritersStopped || host.Replica != "stopped" {
		return errSQLiteSwap
	}
	if err := s.sourceHandles(); err != nil {
		return err
	}
	before, seal, err := sqliteSwapBundle(ctx, s.source, s.limits.SourceBytes)
	if err != nil || !before.Matches(s.stopped) || seal != s.original {
		return errSQLiteSwap
	}
	if err = s.reserveStage(s.tree.root); err != nil {
		return err
	}
	if err = s.tree.prepare(ctx); err != nil {
		return err
	}
	dir, err := s.tree.pin(s.stagedPath())
	if err != nil {
		return err
	}
	c, err := sqliteChangeCreate(dir, s.tree.filename)
	if err != nil {
		return err
	}
	s.construction = c
	input, err := s.prepareInput(ctx)
	if err != nil {
		return err
	}
	s.privateInput = input
	return s.recordConstruction(c, input)
}

func (s *sqliteChangeSource) stageMigrationLocked(ctx context.Context, m data.AdditiveMigration, checks []data.RestoreInvariant) (resultErr error) {
	if s.candidate != nil || m.Database != s.source.database || m.Source.Marker == m.Destination.Marker {
		return errSQLiteSwap
	}
	if err := s.sourceHandles(); err != nil {
		return err
	}
	before, seal, err := sqliteSwapBundle(ctx, s.source, s.limits.SourceBytes)
	if err != nil || !before.Matches(s.stopped) || seal != s.original {
		return errSQLiteSwap
	}
	construction, private := s.construction, s.privateInput
	dir := construction.dir
	defer func() { resultErr = errors.Join(resultErr, construction.close(), private.construction.close()) }()
	input := sqliteChangeHelperInput{Filename: s.tree.filename, Limits: s.limits, Migration: m, Invariants: checks}
	s.child = sqliteswap.ConstructionChildRunning
	result, err := sqliteChangeLaunch(ctx, private, dir, construction.files, input)
	s.child = sqliteswap.ConstructionChildNotStarted
	if result.ChildDrained {
		s.child = sqliteswap.ConstructionChildDrained
	}
	if err != nil {
		return errors.Join(err, construction.cleanup(), private.construction.cleanup())
	}
	if err = private.construction.cleanup(); err != nil {
		return err
	}
	if !result.ChildDrained || result.Code != "staged" || result.Schema.State != data.VerifiedSchema || result.Schema.Marker != m.Destination.Marker || result.Schema.CatalogSHA256 != m.Destination.CatalogSHA256 {
		return errors.Join(errSQLiteSwap, construction.cleanup())
	}
	after, observed, err := sqliteSwapBundle(ctx, s.source, s.limits.SourceBytes)
	if err != nil || !before.Matches(after) || observed != seal {
		return errors.Join(errSQLiteSwap, construction.cleanup())
	}
	host, err := s.units.observe(ctx, s.source)
	if err != nil || !host.Owned || !host.JobsAbsent || !host.WritersStopped || host.Replica != "stopped" {
		return errors.Join(errSQLiteSwap, construction.cleanup())
	}
	if err = private.construction.close(); err != nil {
		return err
	}
	if err = construction.removeJournal(); err != nil {
		return err
	}
	if err = construction.files[0].file.Sync(); err != nil {
		return err
	}
	if err = s.tree.sync(dir); err != nil {
		return err
	}
	candidate, err := sqliteSwapCandidate(ctx, dir, construction.files[0].file, s.tree.filename, s.limits.CandidateBytes, "")
	if err != nil {
		return err
	}
	if err = construction.close(); err != nil {
		return err
	}
	if err = s.sourceHandles(); err != nil {
		return err
	}
	if err = s.retainCandidate(ctx, dir, candidate, result.Schema); err != nil {
		return err
	}
	s.synced = ""
	if err = s.removeEmptyLeaf(s.inputPath()); err != nil {
		return err
	}
	s.synced = sqliteswap.OriginalLive
	return nil
}
func (s *sqliteChangeSource) reserveStage(_ *os.File) error {
	observed, err := s.observeBudget()
	if err != nil {
		return err
	}
	required, err := observed.Budget.RequiredFreeBytes()
	if err != nil || observed.FreeBytes < required || observed.FreeInodes < uint64(observed.Budget.OwnedFiles+observed.Budget.CreatedDirectories) || observed.AvailableMemoryBytes < observed.Budget.MemoryBytes {
		return errSQLiteStagingLimit
	}
	return nil
}

func sqliteChangeCreate(dir *os.File, filename string) (*sqliteChangeConstruction, error) {
	c := &sqliteChangeConstruction{dir: dir}
	names, err := sqliteSwapNames(dir, 2)
	if err != nil || len(names) != 0 {
		return nil, errSQLiteSwap
	}
	for _, name := range []string{filename, filename + "-journal"} {
		owned, err := sqliteChangeCreateFile(dir, name)
		if err != nil {
			return nil, errors.Join(err, c.cleanup(), c.close())
		}
		c.files = append(c.files, owned)
	}
	return c, dir.Sync()
}
func sqliteChangeCreateFile(dir *os.File, name string) (sqliteChangeOwned, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return sqliteChangeOwned{}, err
	}
	file := os.NewFile(uintptr(fd), name)
	stat, err := statxFD(fd, "")
	if err != nil {
		return sqliteChangeOwned{}, errors.Join(err, file.Close())
	}
	return sqliteChangeOwned{name, file, unix.Mkdev(stat.Dev_major, stat.Dev_minor), stat.Ino}, nil
}
func (c *sqliteChangeConstruction) removeJournal() error {
	if len(c.files) != 2 {
		return errSQLiteSwap
	}
	return c.unlink(c.files[1])
}
func (c *sqliteChangeConstruction) ownedPresent(owned sqliteChangeOwned) (bool, error) {
	stat, err := statxFD(int(c.dir.Fd()), owned.name)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil || stat.Ino != owned.inode || unix.Mkdev(stat.Dev_major, stat.Dev_minor) != owned.device || stat.Nlink != 1 || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&07777 != 0600 || int64(stat.Uid) != int64(os.Geteuid()) {
		return false, errSQLiteSwap
	}
	return true, nil
}
func (c *sqliteChangeConstruction) unlink(owned sqliteChangeOwned) error {
	present, err := c.ownedPresent(owned)
	if err != nil || !present {
		return err
	}
	return unix.Unlinkat(int(c.dir.Fd()), owned.name, 0)
}
func (c *sqliteChangeConstruction) validateCleanup() error {
	names, err := sqliteSwapNames(c.dir, 3)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !c.ownsName(name) {
			return errSQLiteSwap
		}
	}
	for _, owned := range c.files {
		if _, err = c.ownedPresent(owned); err != nil {
			return err
		}
	}
	return nil
}
func (c *sqliteChangeConstruction) cleanup() error {
	if err := c.validateCleanup(); err != nil {
		return err
	}
	for _, owned := range c.files {
		if err := c.unlink(owned); err != nil {
			return err
		}
	}
	return c.dir.Sync()
}

func (c *sqliteChangeConstruction) close() error {
	var errs []error
	for i := range c.files {
		if c.files[i].file == nil {
			continue
		}
		errs = append(errs, c.files[i].file.Close())
		c.files[i].file = nil
	}
	return errors.Join(errs...)
}

func (s *sqliteChangeSource) retainCandidate(ctx context.Context, dir *os.File, c sqliteswap.CandidateSeal, schema data.SQLiteSchemaObservation) error {
	directory, err := sqliteSwapOpenLeaf(s.tree.dirs[s.tree.branch(sqliteswap.StagingBranch)], string(s.tree.database))
	if err != nil {
		return err
	}
	fd, err := unix.Openat(int(dir.Fd()), s.tree.filename, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return errors.Join(err, directory.Close())
	}
	file := os.NewFile(uintptr(fd), s.tree.filename)
	observed, err := sqliteSwapCandidate(ctx, directory, file, s.tree.filename, s.limits.CandidateBytes, c.SHA256)
	if err != nil || observed != c {
		return errors.Join(errSQLiteSwap, directory.Close(), file.Close())
	}
	if err = s.tree.syncLinks(ctx, s.tree.branch(sqliteswap.StagingBranch)); err != nil {
		return errors.Join(err, directory.Close(), file.Close())
	}
	s.candidateDir, s.candidateFile = directory, file
	s.candidate = &c
	schema.DatabaseID = s.tree.database
	s.schema = schema
	s.synced = sqliteswap.OriginalLive
	return nil
}

func sqliteChangeLaunch(ctx context.Context, private *sqliteChangePrivateInput, dir *os.File, files []sqliteChangeOwned, in sqliteChangeHelperInput) (sqliteChangeHelperResult, error) {
	var result sqliteChangeHelperResult
	raw, err := json.Marshal(in)
	if err != nil || len(raw) > sqliteChangeHelperInputLimit || len(files) != 2 {
		return result, errSQLiteStagingLimit
	}
	capabilities := localexec.SQLiteChangeCapabilities{Input: private.construction.dir, Output: dir, Candidate: files[0].file, Journal: files[1].file, SHM: private.shm}
	output, err := localexec.SQLiteChangeHelper(ctx, capabilities, raw)
	decodeErr := json.Unmarshal([]byte(output.Stdout), &result)
	result.ChildStarted, result.ChildDrained = output.Started, output.Drained
	if err != nil || output.Overflow || decodeErr != nil {
		return result, errors.Join(errSQLiteStagingLimit, err)
	}
	if result.Code != "staged" {
		return result, errSQLiteStagingLimit
	}
	return result, nil
}

func (s *sqliteChangeSource) discardCandidate(ctx context.Context) error {
	return s.effect(ctx, func() error { return s.discardCandidateLocked(ctx) })
}
func (s *sqliteChangeSource) discardCandidateLocked(ctx context.Context) error {
	if s.candidate == nil {
		return errSQLiteSwap
	}
	l, o, err := s.layout(ctx)
	if err != nil || sqliteswap.Classify(l, o) != sqliteswap.OriginalLive {
		return errSQLiteSwap
	}
	stage, err := s.tree.pin(s.tree.branch(sqliteswap.StagingBranch))
	if err != nil {
		return err
	}
	c := sqliteChangeConstruction{dir: s.candidateDir, files: []sqliteChangeOwned{{name: s.tree.filename, file: s.candidateFile, device: s.candidate.DB.Device, inode: s.candidate.DB.Inode}}}
	if err = c.cleanup(); err != nil {
		return err
	}
	if err = unix.Unlinkat(int(stage.Fd()), string(s.tree.database), unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	if err = s.tree.sync(stage); err != nil {
		return err
	}
	if err = s.tree.forget(s.stagedPath()); err != nil {
		return err
	}
	closeErr := errors.Join(s.candidateFile.Close(), s.candidateDir.Close())
	s.candidateFile, s.candidateDir = nil, nil
	if closeErr != nil {
		return closeErr
	}

	s.candidate = nil
	if err = s.removeConstructionRecord(); err != nil {
		return err
	}
	if err = s.removeEmptyLeaf(path.Dir(s.inputPath())); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	s.synced = sqliteswap.OriginalLive
	return nil
}

func (c *sqliteChangeConstruction) ownsName(name string) bool {
	for _, owned := range c.files {
		if name == owned.name {
			return true
		}
	}
	return false
}

func (s *sqliteChangeSource) finalizeConstruction(ctx context.Context) error {
	return s.effect(ctx, func() error {
		if !s.childKnown || s.child == sqliteswap.ConstructionChildRunning {
			return errSQLiteSwap
		}
		l, o, err := s.layout(ctx)
		if err != nil || sqliteswap.Classify(l, o) == sqliteswap.Conflict {
			return errSQLiteSwap
		}
		if err = s.removeConstructionRecord(); err != nil {
			return err
		}
		return s.removeEmptyLeaf(path.Dir(s.inputPath()))
	})
}
