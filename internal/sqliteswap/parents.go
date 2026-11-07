package sqliteswap

import (
	"strings"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

type ParentBranch string
type MissingFrom string

const (
	StagingBranch    ParentBranch = "staged"
	PreservingBranch ParentBranch = "preserved"
	MissingChanges   MissingFrom  = "sqlite-changes"
	MissingOperation MissingFrom  = "operation"
	MissingBranch    MissingFrom  = "branch"
)

// Parent names either an existing immediate parent or an observed missing
// private chain. Its zero value is unknown. Neither form grants host authority.
type Parent struct {
	Directory sqliteprep.Location
	Absence   *ParentAbsence
}

// ParentAbsence records the first missing component below an existing pinned
// ancestor. The derived path includes the exact attempt and database leaf.
type ParentAbsence struct {
	Ancestor    sqliteprep.Location
	OperationID string
	DatabaseID  data.DatabaseID
	Branch      ParentBranch
	From        MissingFrom
}

func ExistingParent(directory sqliteprep.Location) Parent { return Parent{Directory: directory} }
func AbsentParent(absence ParentAbsence) Parent           { return Parent{Absence: &absence} }

func (a ParentAbsence) RelativePath() (string, error) {
	if a.Ancestor.Validate() != nil || !operationID.MatchString(a.OperationID) || !data.ValidID(string(a.DatabaseID)) || a.Branch != StagingBranch && a.Branch != PreservingBranch {
		return "", ErrRecord
	}
	parts := []string{"sqlite-changes", a.OperationID, string(a.Branch), string(a.DatabaseID)}
	switch a.From {
	case MissingChanges:
	case MissingOperation:
		parts = parts[1:]
	case MissingBranch:
		parts = parts[2:]
	default:
		return "", ErrRecord
	}
	return strings.Join(parts, "/"), nil
}

func (p Parent) validate(l Layout, branch ParentBranch) bool {
	if p.Absence == nil {
		return safeParent(p.Directory, l.Source.Directory)
	}
	a := *p.Absence
	_, err := a.RelativePath()
	return err == nil && p.Directory == (sqliteprep.Location{}) && branch != "" && a.Branch == branch && a.OperationID == l.OperationID && a.DatabaseID == l.DatabaseID && safeParent(a.Ancestor, l.Source.Directory)
}

func (p Parent) anchor() sqliteprep.Location {
	if p.Absence != nil {
		return p.Absence.Ancestor
	}
	return p.Directory
}

func (p Parent) same(other Parent) bool {
	if p.Directory != other.Directory || (p.Absence == nil) != (other.Absence == nil) {
		return false
	}
	return p.Absence == nil || *p.Absence == *other.Absence
}

func (p Parent) aliases(previous []Parent) bool {
	for _, other := range previous {
		if p.anchor().Device != other.anchor().Device || p.anchor().Inode != other.anchor().Inode {
			continue
		}
		if p.Absence == nil || other.Absence == nil || p.Absence.From != other.Absence.From {
			return true
		}
	}
	return false
}
