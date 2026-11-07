package sqliteswap

import (
	"bytes"
	"regexp"
	"slices"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

var constructionFilename = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type ConstructionArea string

const (
	ConstructionInput  ConstructionArea = "input"
	ConstructionStaged ConstructionArea = "staged"
)

type ConstructionMember struct {
	Area   ConstructionArea `json:"area"`
	Name   string           `json:"name"`
	Device uint64           `json:"device"`
	Inode  uint64           `json:"inode"`
}

type ConstructionRecord struct {
	OperationID         string               `json:"operation_id"`
	DatabaseID          data.DatabaseID      `json:"database_id"`
	StageIntentSHA256   string               `json:"stage_intent_sha256"`
	StageIntentSequence uint64               `json:"stage_intent_sequence"`
	BudgetSHA256        string               `json:"budget_sha256"`
	StagedParent        sqliteprep.Location  `json:"staged_parent"`
	StagedDirectory     sqliteprep.Location  `json:"staged_directory"`
	InputParent         sqliteprep.Location  `json:"input_parent"`
	InputDirectory      sqliteprep.Location  `json:"input_directory"`
	Members             []ConstructionMember `json:"members"`
}

func (r ConstructionRecord) Validate(filename data.DatabaseFilename) error {
	if !constructionFilename.MatchString(string(filename)) || !operationID.MatchString(r.OperationID) || !data.ValidID(string(r.DatabaseID)) || !digest(r.StageIntentSHA256) || r.StageIntentSequence < 2 || r.StageIntentSequence > 32 || !digest(r.BudgetSHA256) || len(r.Members) < 3 || len(r.Members) > MaxConstructionMembers {
		return ErrRecord
	}
	locations := []sqliteprep.Location{r.StagedParent, r.StagedDirectory, r.InputParent, r.InputDirectory}
	for i, l := range locations {
		if l.Validate() != nil || !sameConstructionDevice(locations[0], l) || aliasesParent(l, locations[:i]) {
			return ErrRecord
		}
	}
	required := map[string]bool{"input/" + string(filename): false, "input/" + string(filename) + "-shm": false, "staged/" + string(filename): false}
	seen := map[string]bool{}
	for i, m := range r.Members {
		key := string(m.Area) + "/" + m.Name
		if !validConstructionMember(m, filename, r.StagedParent.Device) || seen[key] || constructionInodeUsed(m.Inode, r.Members[:i], locations) {
			return ErrRecord
		}
		seen[key] = true
		if _, ok := required[key]; ok {
			required[key] = true
		}
	}
	for _, present := range required {
		if !present {
			return ErrRecord
		}
	}
	return nil
}
func sameConstructionDevice(a, b sqliteprep.Location) bool {
	return a.Device == b.Device && a.MountID == b.MountID && a.UID == b.UID && a.GID == b.GID
}
func validConstructionMember(m ConstructionMember, filename data.DatabaseFilename, device uint64) bool {
	name := string(filename)
	if name == "" || m.Device != device || m.Inode == 0 {
		return false
	}
	if m.Area == ConstructionInput {
		return m.Name == name || m.Name == name+"-wal" || m.Name == name+"-shm"
	}
	return m.Area == ConstructionStaged && (m.Name == name || m.Name == name+"-journal")
}
func constructionInodeUsed(inode uint64, members []ConstructionMember, locations []sqliteprep.Location) bool {
	for _, m := range members {
		if m.Inode == inode {
			return true
		}
	}
	for _, l := range locations {
		if l.Inode == inode {
			return true
		}
	}
	return false
}
func EncodeConstructionRecord(r ConstructionRecord, filename data.DatabaseFilename) ([]byte, error) {
	if r.Validate(filename) != nil {
		return nil, ErrRecord
	}
	return encode(r)
}
func DecodeConstructionRecord(raw []byte, filename data.DatabaseFilename) (ConstructionRecord, error) {
	var r ConstructionRecord
	if decode(raw, &r) != nil {
		return r, ErrRecord
	}
	canonical, err := EncodeConstructionRecord(r, filename)
	if err != nil || !bytes.Equal(raw, canonical) {
		return ConstructionRecord{}, ErrRecord
	}
	return r, nil
}

type ConstructionState string

const (
	Constructing         ConstructionState = "constructing"
	ConstructionDisposed ConstructionState = "disposed"
	ConstructionSealed   ConstructionState = "sealed"
)

type ConstructionPresence string

const (
	ConstructionPresent ConstructionPresence = "present"
	ConstructionAbsent  ConstructionPresence = "absent"
)

type ConstructionChildState string

const (
	ConstructionChildNotStarted ConstructionChildState = "not_started"
	ConstructionChildDrained    ConstructionChildState = "drained"
	ConstructionChildRunning    ConstructionChildState = "running"
)

type ConstructionMemberObservation struct {
	Member   ConstructionMember   `json:"member"`
	Presence ConstructionPresence `json:"presence"`
}

// ConstructionObservation is only a comparison value. Store joins its immutable
// record to the original journal and genuine pinned-source capability.
type ConstructionObservation struct {
	RecordSHA256       string                          `json:"record_sha256"`
	Record             ConstructionRecord              `json:"record"`
	State              ConstructionState               `json:"state"`
	Child              ConstructionChildState          `json:"child"`
	StagedParent       sqliteprep.Location             `json:"staged_parent"`
	StagedDirectory    sqliteprep.Location             `json:"staged_directory"`
	StagedPresence     ConstructionPresence            `json:"staged_presence"`
	InputParent        sqliteprep.Location             `json:"input_parent"`
	InputDirectory     sqliteprep.Location             `json:"input_directory"`
	InputPresence      ConstructionPresence            `json:"input_presence"`
	Members            []ConstructionMemberObservation `json:"members"`
	ForeignMemberCount uint32                          `json:"foreign_member_count"`
}

func (o ConstructionObservation) Validate(filename data.DatabaseFilename) error {
	r := o.Record
	raw, err := EncodeConstructionRecord(r, filename)
	if err != nil || hash(raw) != o.RecordSHA256 {
		return ErrRecord
	}
	if r.Validate(filename) != nil || o.ForeignMemberCount != 0 || o.StagedParent != r.StagedParent || o.InputParent != r.InputParent || len(o.Members) != len(r.Members) {
		return ErrRecord
	}
	if o.Child != ConstructionChildNotStarted && o.Child != ConstructionChildDrained && o.Child != ConstructionChildRunning {
		return ErrRecord
	}
	if !constructionLeafMatches(o.StagedPresence, o.StagedDirectory, r.StagedDirectory) || !constructionLeafMatches(o.InputPresence, o.InputDirectory, r.InputDirectory) {
		return ErrRecord
	}
	if err := validateConstructionObservedMembers(o, filename); err != nil {
		return err
	}
	switch o.State {
	case Constructing:
		if o.StagedPresence != ConstructionPresent || o.InputPresence != ConstructionPresent {
			return ErrRecord
		}
	case ConstructionDisposed:
		if o.Child == ConstructionChildRunning || o.StagedPresence != ConstructionAbsent || o.InputPresence != ConstructionAbsent {
			return ErrRecord
		}
	case ConstructionSealed:
		if o.Child != ConstructionChildDrained || o.StagedPresence != ConstructionPresent || o.InputPresence != ConstructionAbsent {
			return ErrRecord
		}
	default:
		return ErrRecord
	}
	return nil
}
func constructionLeafMatches(p ConstructionPresence, actual, expected sqliteprep.Location) bool {
	if p == ConstructionAbsent {
		return actual == (sqliteprep.Location{})
	}
	return p == ConstructionPresent && actual == expected
}
func validateConstructionObservedMembers(o ConstructionObservation, filename data.DatabaseFilename) error {
	seen := map[string]bool{}
	for _, observed := range o.Members {
		m := observed.Member
		key := string(m.Area) + "/" + m.Name
		if seen[key] || !slices.Contains(o.Record.Members, m) || observed.Presence != ConstructionPresent && observed.Presence != ConstructionAbsent {
			return ErrRecord
		}
		seen[key] = true
		if !constructionMemberState(o, observed, filename) {
			return ErrRecord
		}
	}
	return nil
}
func constructionMemberState(o ConstructionObservation, m ConstructionMemberObservation, filename data.DatabaseFilename) bool {
	if o.State == ConstructionDisposed {
		return m.Presence == ConstructionAbsent
	}
	if o.State != ConstructionSealed {
		return true
	}
	present := m.Member.Area == ConstructionStaged && m.Member.Name == string(filename)
	return (m.Presence == ConstructionPresent) == present
}
