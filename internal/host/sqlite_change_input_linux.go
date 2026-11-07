//go:build linux

package host

import (
	"context"
	"errors"
	"io"
	"os"
	"path"

	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"golang.org/x/sys/unix"
)

// A private input never contains the original SHM. SQLite may rebuild only this
// separately bounded SHM inode; the original bundle has no writable child FD.
type sqliteChangePrivateInput struct {
	construction *sqliteChangeConstruction
	shm          *os.File
}

func (s *sqliteChangeSource) inputPath() string {
	return path.Join(s.tree.base, "sqlite-changes", s.tree.operation, "input", string(s.tree.database))
}
func (s *sqliteChangeSource) prepareInput(ctx context.Context) (*sqliteChangePrivateInput, error) {
	if err := s.tree.makePrivate(ctx, path.Dir(s.inputPath())); err != nil {
		return nil, err
	}
	if err := s.tree.makePrivate(ctx, s.inputPath()); err != nil {
		return nil, err
	}
	dir, err := s.tree.pin(s.inputPath())
	if err != nil {
		return nil, err
	}
	return sqliteChangeCopyInput(ctx, s.source, dir, s.limits)
}

func sqliteChangeCopyInput(ctx context.Context, source *sqliteSource, dir *os.File, limits sqliteChangeLimits) (*sqliteChangePrivateInput, error) {
	before, seal, err := sqliteSwapBundle(ctx, source, limits.SourceBytes)
	if err != nil || seal.DB.Kind != sqliteswap.Regular || seal.Journal.Kind != sqliteswap.Absent && seal.Journal.Size != 0 {
		return nil, errSQLiteStagingLimit
	}
	if before.DB.Size > limits.InputDBBytes || before.WAL.Size > limits.InputWALBytes || before.DB.Size > limits.SourceBytes-before.WAL.Size {
		return nil, errSQLiteStagingLimit
	}
	names, err := sqliteSwapNames(dir, 3)
	if err != nil || len(names) != 0 {
		return nil, errSQLiteSwap
	}
	c := &sqliteChangeConstruction{dir: dir}
	if err = sqliteChangeCopyMember(ctx, source, c, "", before.DB.Size); err == nil && before.WAL.Presence != "absent" {
		err = sqliteChangeCopyMember(ctx, source, c, "-wal", before.WAL.Size)
	}
	if err != nil {
		return nil, errors.Join(err, c.cleanup(), c.close())
	}
	shm, err := sqliteChangeCreateFile(dir, source.filename+"-shm")
	if err != nil {
		return nil, errors.Join(err, c.cleanup(), c.close())
	}
	c.files = append(c.files, shm)
	after, seen, err := sqliteSwapBundle(ctx, source, limits.SourceBytes)
	if err != nil || !before.Matches(after) || seen != seal {
		return nil, errors.Join(errSQLiteSwap, c.cleanup(), c.close())
	}
	if err = dir.Sync(); err != nil {
		return nil, errors.Join(err, c.cleanup(), c.close())
	}
	return &sqliteChangePrivateInput{construction: c, shm: shm.file}, nil
}

func sqliteChangeCopyMember(ctx context.Context, source *sqliteSource, c *sqliteChangeConstruction, suffix string, size int64) error {
	input := source.members[source.filename+suffix]
	if input == nil {
		return errSQLiteSwap
	}
	name := source.filename + suffix
	fd, err := unix.Openat(int(c.dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	output := os.NewFile(uintptr(fd), name)
	copyErr := sqliteChangeCopyExact(ctx, input, output, size)
	syncErr := output.Sync()
	closeErr := output.Close()
	// Never hand a writable copy descriptor to the child.
	readFD, err := unix.Openat(int(c.dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return errors.Join(copyErr, syncErr, closeErr, err)
	}
	file := os.NewFile(uintptr(readFD), name)
	stat, err := statxFD(readFD, "")
	if err != nil {
		return errors.Join(copyErr, syncErr, closeErr, err, file.Close())
	}
	c.files = append(c.files, sqliteChangeOwned{name, file, unix.Mkdev(stat.Dev_major, stat.Dev_minor), stat.Ino})
	return errors.Join(copyErr, syncErr, closeErr)
}

func sqliteChangeCopyExact(ctx context.Context, input, output *os.File, size int64) error {
	buffer := make([]byte, 64<<10)
	for offset := int64(0); offset < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := input.ReadAt(buffer[:min(int64(len(buffer)), size-offset)], offset)
		if err != nil && !errors.Is(err, io.EOF) || n == 0 {
			return errSQLiteSwap
		}
		written, writeErr := output.Write(buffer[:n])
		if writeErr != nil || written != n {
			return errors.Join(errSQLiteSwap, writeErr)
		}
		offset += int64(n)
	}
	return nil
}
