//go:build linux

package host

import (
	"errors"
	"path"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"golang.org/x/sys/unix"
)

func sqliteChangeConstructionStage(stage sqliteswap.Stage) bool {
	return stage == sqliteswap.StageIntent || stage == sqliteswap.Staged || stage == sqliteswap.AbandonIntent || stage == sqliteswap.Abandoned || stage == sqliteswap.RevertIntent || stage == sqliteswap.Reverted
}
func (s *sqliteChangeSource) observeConstruction(stage sqliteswap.Stage) (*sqliteswap.ConstructionObservation, error) {
	if !sqliteChangeConstructionStage(stage) {
		return nil, nil
	}
	op, err := s.tree.pin(path.Join(s.tree.base, "sqlite-changes", s.tree.operation))
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record, err := s.readConstruction(op)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !s.childKnown {
		return nil, errSQLiteSwap
	}
	raw, err := sqliteswap.EncodeConstructionRecord(record, data.DatabaseFilename(s.tree.filename))
	if err != nil {
		return nil, err
	}
	sha := sqliteChangeBytesHash(raw)
	o := &sqliteswap.ConstructionObservation{Record: record, RecordSHA256: sha, Child: s.child, State: sqliteswap.Constructing, StagedParent: record.StagedParent, InputParent: record.InputParent}
	o.StagedDirectory, o.StagedPresence, err = s.constructionLeaf(s.stagedPath(), record.StagedParent, record.StagedDirectory)
	if err != nil {
		return nil, err
	}
	o.InputDirectory, o.InputPresence, err = s.constructionLeaf(s.inputPath(), record.InputParent, record.InputDirectory)
	if err != nil {
		return nil, err
	}
	for _, m := range record.Members {
		presence, err := s.constructionMemberPresence(m, o)
		if err != nil {
			return nil, err
		}
		o.Members = append(o.Members, sqliteswap.ConstructionMemberObservation{Member: m, Presence: presence})
	}
	if err = s.constructionForeign(record, o); err != nil {
		return nil, err
	}
	if o.StagedPresence == sqliteswap.ConstructionAbsent && o.InputPresence == sqliteswap.ConstructionAbsent {
		o.State = sqliteswap.ConstructionDisposed
	}
	if s.candidate != nil && o.StagedPresence == sqliteswap.ConstructionPresent && o.InputPresence == sqliteswap.ConstructionAbsent {
		o.State = sqliteswap.ConstructionSealed
	}
	return o, o.Validate(data.DatabaseFilename(s.tree.filename))
}
func (s *sqliteChangeSource) constructionLeaf(relative string, expectedParent, expected sqliteprep.Location) (sqliteprep.Location, sqliteswap.ConstructionPresence, error) {
	parent, err := s.tree.pin(path.Dir(relative))
	if err != nil || s.tree.identities[path.Dir(relative)] != expectedParent {
		return sqliteprep.Location{}, "", errSQLiteSwap
	}
	present, err := sqliteSwapLeaf(parent, path.Base(relative), expected)
	if err != nil {
		return sqliteprep.Location{}, "", err
	}
	if !present {
		return sqliteprep.Location{}, sqliteswap.ConstructionAbsent, nil
	}
	return expected, sqliteswap.ConstructionPresent, nil
}
func (s *sqliteChangeSource) constructionMemberPresence(m sqliteswap.ConstructionMember, o *sqliteswap.ConstructionObservation) (sqliteswap.ConstructionPresence, error) {
	relative, presence := s.stagedPath(), o.StagedPresence
	if m.Area == sqliteswap.ConstructionInput {
		relative, presence = s.inputPath(), o.InputPresence
	}
	if presence == sqliteswap.ConstructionAbsent {
		return presence, nil
	}
	dir, err := s.tree.pin(relative)
	if err != nil {
		return "", err
	}
	c := sqliteChangeConstruction{dir: dir}
	present, err := c.ownedPresent(sqliteChangeOwned{name: m.Name, device: m.Device, inode: m.Inode})
	if err != nil {
		return "", err
	}
	if present {
		return sqliteswap.ConstructionPresent, nil
	}
	return sqliteswap.ConstructionAbsent, nil
}
func (s *sqliteChangeSource) constructionForeign(record sqliteswap.ConstructionRecord, o *sqliteswap.ConstructionObservation) error {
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
	return nil
}
