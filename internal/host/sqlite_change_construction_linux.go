//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"golang.org/x/sys/unix"
)

const sqliteChangeConstructionName = "construction.json"

type sqliteChangeConstructionMember = sqliteswap.ConstructionMember
type sqliteChangeConstructionRecord = sqliteswap.ConstructionRecord

func (s *sqliteChangeSource) recordConstruction(c *sqliteChangeConstruction, input *sqliteChangePrivateInput) error {
	if s.stageIntent.Stage() != sqliteswap.StageIntent || !dataHash(s.stageIntent.SHA256()) || s.stageIntent.Sequence() < 2 {
		return errSQLiteSwap
	}
	op, err := s.tree.pin(path.Join(s.tree.base, "sqlite-changes", s.tree.operation))
	if err != nil {
		return err
	}
	location, err := sqliteSwapLocation(c.dir)
	if err != nil {
		return err
	}
	inputLocation, err := sqliteSwapLocation(input.construction.dir)
	if err != nil {
		return err
	}
	record := sqliteChangeConstructionRecord{OperationID: s.tree.operation, DatabaseID: s.tree.database, StageIntentSHA256: s.stageIntent.SHA256(), StageIntentSequence: s.stageIntent.Sequence(), BudgetSHA256: sqliteChangeBudgetSHA(s.limits), StagedParent: s.tree.identities[s.tree.branch(sqliteswap.StagingBranch)], StagedDirectory: location, InputParent: s.tree.identities[path.Dir(s.inputPath())], InputDirectory: inputLocation, Members: []sqliteChangeConstructionMember{}}
	record.Members = append(record.Members, sqliteChangeConstructionMembers(sqliteswap.ConstructionStaged, c.files)...)
	record.Members = append(record.Members, sqliteChangeConstructionMembers(sqliteswap.ConstructionInput, input.construction.files)...)
	raw, err := sqliteswap.EncodeConstructionRecord(record, data.DatabaseFilename(s.tree.filename))
	if err != nil || len(raw) > 4096 {
		return errSQLiteSwap
	}
	fd, err := unix.Openat(int(op.Fd()), sqliteChangeConstructionName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return errSQLiteSwap
	}
	file := os.NewFile(uintptr(fd), sqliteChangeConstructionName)
	_, writeErr := file.Write(raw)
	err = errors.Join(writeErr, file.Sync(), file.Close(), s.tree.sync(op))
	if err == nil {
		s.childKnown = true
		s.constructionSHA = sqliteChangeBytesHash(raw)
	}
	return err
}
func sqliteChangeConstructionMembers(area sqliteswap.ConstructionArea, files []sqliteChangeOwned) []sqliteswap.ConstructionMember {
	members := make([]sqliteswap.ConstructionMember, 0, len(files))
	for _, file := range files {
		members = append(members, sqliteswap.ConstructionMember{Area: area, Name: file.name, Device: file.device, Inode: file.inode})
	}
	return members
}

func (s *sqliteChangeSource) readConstruction(op *os.File) (sqliteChangeConstructionRecord, error) {
	var record sqliteChangeConstructionRecord
	fd, err := unix.Openat(int(op.Fd()), sqliteChangeConstructionName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return record, err
	}
	file := os.NewFile(uintptr(fd), sqliteChangeConstructionName)
	defer func() { _ = file.Close() }()
	member, stat, err := sqliteSwapMember(op, sqliteChangeConstructionName)
	if err != nil || member.Mode != 0600 || member.Links != 1 || member.Size > 4096 || member.Size == 0 || member.UID != s.original.Directory.UID || !sameInode(file, stat) {
		return record, errSQLiteSwap
	}
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || decodeSQLiteChangeConstruction(raw, &record, s.tree.filename) != nil {
		return record, errSQLiteSwap
	}
	canonical, err := sqliteswap.EncodeConstructionRecord(record, data.DatabaseFilename(s.tree.filename))
	if s.constructionSHA != "" && sqliteChangeBytesHash(raw) != s.constructionSHA {
		return record, errSQLiteSwap
	}
	if err != nil || string(canonical) != string(raw) || record.OperationID != s.tree.operation || record.DatabaseID != s.tree.database || record.BudgetSHA256 != sqliteChangeBudgetSHA(s.limits) || record.StageIntentSHA256 != s.stageIntent.SHA256() || record.StageIntentSequence != s.stageIntent.Sequence() || record.StagedDirectory.Validate() != nil || record.InputDirectory.Validate() != nil || len(record.Members) < 4 || len(record.Members) > 5 {
		return record, errSQLiteSwap
	}
	return record, s.validateConstructionMembers(record)
}

func (s *sqliteChangeSource) validateConstructionMembers(record sqliteChangeConstructionRecord) error {
	seen := map[string]bool{}
	inodes := map[uint64]bool{s.original.Directory.Inode: true, s.original.DB.Inode: true, s.original.WAL.Inode: true, s.original.SHM.Inode: true, s.original.Journal.Inode: true, s.original.Metadata.Inode: true}
	for _, member := range record.Members {
		key := string(member.Area) + "/" + member.Name
		if !s.constructionMemberName(member) || seen[key] || inodes[member.Inode] || member.Inode == 0 || member.Device != s.original.Directory.Device {
			return errSQLiteSwap
		}
		seen[key], inodes[member.Inode] = true, true
	}
	if !seen["staged/"+s.tree.filename] || !seen["staged/"+s.tree.filename+"-journal"] || !seen["input/"+s.tree.filename] || !seen["input/"+s.tree.filename+"-shm"] {
		return errSQLiteSwap
	}
	return nil
}
func (s *sqliteChangeSource) constructionMemberName(m sqliteChangeConstructionMember) bool {
	if m.Area == "staged" {
		return m.Name == s.tree.filename || m.Name == s.tree.filename+"-journal"
	}
	return m.Area == "input" && (m.Name == s.tree.filename || m.Name == s.tree.filename+"-wal" || m.Name == s.tree.filename+"-shm")
}

// Construction records qualify exact local disposal only. They never qualify a
// SQLite/LTX image as the reviewed materialization or a staged candidate.
func (s *sqliteChangeSource) reopenConstruction(record sqliteChangeConstructionRecord, area string) (*sqliteChangeConstruction, error) {
	relative, parent, location := s.stagedPath(), record.StagedParent, record.StagedDirectory
	if area == "input" {
		relative, parent, location = s.inputPath(), record.InputParent, record.InputDirectory
	}
	pinned, err := s.tree.pin(path.Dir(relative))
	if err != nil || s.tree.identities[path.Dir(relative)] != parent {
		return nil, errSQLiteSwap
	}
	present, err := sqliteSwapLeaf(pinned, string(s.tree.database), location)
	if err != nil || !present {
		return nil, errSQLiteSwap
	}
	dir, err := s.tree.pin(relative)
	if err != nil {
		return nil, err
	}
	c := &sqliteChangeConstruction{dir: dir}
	for _, m := range record.Members {
		if string(m.Area) != area {
			continue
		}
		c.files = append(c.files, sqliteChangeOwned{name: m.Name, device: m.Device, inode: m.Inode})
	}
	return c, nil
}

func (s *sqliteChangeSource) discardConstruction(ctx context.Context) error {
	return s.effect(ctx, func() error {
		if err := s.discardConstructionLocked(ctx); err != nil {
			return err
		}
		if err := s.tree.syncLinks(ctx, path.Dir(s.inputPath()), s.tree.branch(sqliteswap.StagingBranch)); err != nil {
			return err
		}
		s.synced = sqliteswap.OriginalLive
		return nil
	})
}
func (s *sqliteChangeSource) discardConstructionLocked(ctx context.Context) error {
	if !s.childKnown || s.child == sqliteswap.ConstructionChildRunning {
		return errSQLiteSwap
	}
	if err := s.sourceHandles(); err != nil {
		return err
	}
	bundle, seal, err := sqliteSwapBundle(ctx, s.source, s.limits.SourceBytes)
	if err != nil || !bundle.Matches(s.stopped) || seal != s.original {
		return errSQLiteSwap
	}
	// A promoted candidate is never a cleanup target, including after restart.
	live, err := s.tree.pin(s.tree.live())
	if err != nil {
		return err
	}
	original, err := sqliteSwapLeaf(live, string(s.tree.database), s.original.Directory)
	if err != nil || !original {
		return errSQLiteSwap
	}
	op, err := s.tree.pin(path.Join(s.tree.base, "sqlite-changes", s.tree.operation))
	if err != nil {
		return err
	}
	record, err := s.readConstruction(op)
	if err != nil {
		return err
	}
	for _, area := range []string{"input", "staged"} {
		c, absent, err := s.constructionArea(record, area)
		if err != nil {
			return err
		}
		if absent {
			continue
		}
		if err = c.validateCleanup(); err != nil {
			return err
		}
	}
	for _, area := range []string{"input", "staged"} {
		if err = s.disposeConstructionArea(record, area); err != nil {
			return err
		}
	}
	return nil
}
func (s *sqliteChangeSource) disposeConstructionArea(record sqliteChangeConstructionRecord, area string) error {
	c, absent, err := s.constructionArea(record, area)
	if err != nil || absent {
		return err
	}
	if err = c.cleanup(); err != nil {
		return err
	}
	relative := s.stagedPath()
	if area == "input" {
		relative = s.inputPath()
	}
	return s.removeEmptyLeaf(relative)
}
func (s *sqliteChangeSource) removeEmptyLeaf(relative string) error {
	parent, err := s.tree.pin(path.Dir(relative))
	if err != nil {
		return err
	}
	if err = unix.Unlinkat(int(parent.Fd()), path.Base(relative), unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	if err = s.tree.sync(parent); err != nil {
		return err
	}
	return s.tree.forget(relative)
}
func (s *sqliteChangeSource) removeConstructionRecord() error {
	op, err := s.tree.pin(path.Join(s.tree.base, "sqlite-changes", s.tree.operation))
	if err != nil {
		return err
	}
	fd, err := unix.Openat(int(op.Fd()), sqliteChangeConstructionName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), sqliteChangeConstructionName)
	defer func() { _ = file.Close() }()
	if _, err = s.readConstruction(op); err != nil {
		return err
	}
	stat, err := statxFD(int(op.Fd()), sqliteChangeConstructionName)
	if err != nil || !sameInode(file, stat) {
		return errSQLiteSwap
	}
	if err = unix.Unlinkat(int(op.Fd()), sqliteChangeConstructionName, 0); err != nil {
		return err
	}
	return s.tree.sync(op)
}

func (s *sqliteChangeSource) constructionArea(record sqliteChangeConstructionRecord, area string) (*sqliteChangeConstruction, bool, error) {
	relative := s.stagedPath()
	if area == "input" {
		relative = s.inputPath()
	}
	parent, err := s.tree.pin(path.Dir(relative))
	if errors.Is(err, unix.ENOENT) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	_, err = statxFD(int(parent.Fd()), path.Base(relative))
	if errors.Is(err, unix.ENOENT) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	c, err := s.reopenConstruction(record, area)
	return c, false, err
}

func decodeSQLiteChangeConstruction(raw []byte, record *sqliteChangeConstructionRecord, filename string) error {
	value, err := sqliteswap.DecodeConstructionRecord(raw, data.DatabaseFilename(filename))
	*record = value
	return err
}

func sqliteChangeBytesHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
