//go:build linux

package host

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

// reattachCandidate reads the genuine staged settlement before entering the
// filesystem exclusion. A caller-supplied seal or valid image cannot replace it.
func (s *sqliteChangeSource) reattachCandidate(ctx context.Context, state *store.Store) error {
	current, err := state.ReadSQLiteChangeAttempt(ctx, s.check.AttemptOperationID)
	if err != nil {
		return err
	}
	if current.Candidate == nil || current.Source != s.original || current.Attempt.OperationID != s.check.AttemptOperationID || current.Attempt.PlanID != s.check.PlanID || current.Database.DatabaseID != s.tree.database || string(current.Database.Root) != s.tree.rootPath || string(current.Database.Filename) != s.tree.filename {
		return errSQLiteSwap
	}
	return s.effect(ctx, func() error { return s.attachCandidateLocked(ctx, *current.Candidate, current.Manifest.Destination) })
}

func (s *sqliteChangeSource) attachCandidateLocked(ctx context.Context, c sqliteswap.CandidateSeal, definition data.SQLiteSchemaDefinition) error {
	if s.candidate != nil || c.Validate() != nil || definition.Database != s.source.database {
		return errSQLiteSwap
	}
	for _, relative := range []string{s.tree.branch(sqliteswap.StagingBranch), s.tree.live()} {
		parent, err := s.tree.pin(relative)
		if err != nil {
			return err
		}
		present, err := sqliteSwapLeaf(parent, string(s.tree.database), c.Directory)
		if errors.Is(err, errSQLiteSwap) {
			continue
		}
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		return s.attachAt(ctx, parent, c, definition)
	}
	return errSQLiteSwap
}
func (s *sqliteChangeSource) attachAt(ctx context.Context, parent *os.File, c sqliteswap.CandidateSeal, definition data.SQLiteSchemaDefinition) error {
	dir, err := sqliteSwapOpenLeaf(parent, string(s.tree.database))
	if err != nil {
		return err
	}
	fd, err := unix.Openat(int(dir.Fd()), s.tree.filename, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return errors.Join(err, dir.Close())
	}
	file := os.NewFile(uintptr(fd), s.tree.filename)
	observed, err := sqliteSwapCandidate(ctx, dir, file, s.tree.filename, s.limits.CandidateBytes, c.SHA256)
	if err != nil || observed != c {
		return errors.Join(errSQLiteSwap, dir.Close(), file.Close())
	}
	schema, err := s.observeCandidateSchema(ctx, dir, definition)
	if err != nil {
		return errors.Join(err, dir.Close(), file.Close())
	}
	s.candidate, s.candidateDir, s.candidateFile = &c, dir, file
	s.schema = schema
	s.synced = ""
	s.child, s.childKnown = sqliteswap.ConstructionChildDrained, true
	return nil
}
func (s *sqliteChangeSource) observeCandidateSchema(ctx context.Context, dir *os.File, definition data.SQLiteSchemaDefinition) (data.SQLiteSchemaObservation, error) {
	db, err := sql.Open("sqlite", sqliteChangeURI("/proc/self/fd/"+strconv.Itoa(int(dir.Fd()))+"/"+s.tree.filename, "ro"))
	if err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	observed := data.ObserveSQLiteSchemaTransaction(ctx, tx, s.source.database, []data.SQLiteSchemaDefinition{definition})
	observed.DatabaseID = s.tree.database
	if observed.State != data.VerifiedSchema {
		return observed, errSQLiteSwap
	}
	if err = sqliteChangeForeignKeys(ctx, tx); err != nil {
		return observed, err
	}
	return observed, errors.Join(tx.Commit(), db.Close())
}
