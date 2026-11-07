package sqliteswap

import "github.com/ShaulLavo/brine/internal/sqliteprep"

type MemberKind string

const (
	Absent    MemberKind = "absent"
	Regular   MemberKind = "regular"
	Directory MemberKind = "directory"
)

// MemberSeal retains the observed identity, not a path to reopen. Unknown bundle
// members are represented only by their count and sorted-name digest.
type MemberSeal struct {
	Kind    MemberKind `json:"kind"`
	Device  uint64     `json:"device"`
	Inode   uint64     `json:"inode"`
	UID     uint32     `json:"uid"`
	GID     uint32     `json:"gid"`
	Mode    uint32     `json:"mode"`
	Links   uint64     `json:"links"`
	Size    int64      `json:"size"`
	MtimeNS int64      `json:"mtime_ns"`
}

func (m MemberSeal) valid(dir sqliteprep.Location, kind MemberKind) bool {
	if m.Kind == Absent {
		return m == (MemberSeal{Kind: Absent})
	}
	if m.Kind != kind || m.Device != dir.Device || m.Inode == 0 || m.Inode == dir.Inode || m.UID != dir.UID || m.GID != dir.GID || m.Size < 0 || m.Size > 1<<40 || m.MtimeNS <= 0 {
		return false
	}
	if kind == Directory {
		return m.Mode <= 07777 && m.Links > 0
	}
	return m.Mode == 0600 && m.Links == 1
}

type BundleSeal struct {
	Directory        sqliteprep.Location `json:"directory"`
	DB               MemberSeal          `json:"db"`
	WAL              MemberSeal          `json:"wal"`
	SHM              MemberSeal          `json:"shm"`
	Journal          MemberSeal          `json:"journal"`
	Metadata         MemberSeal          `json:"metadata"`
	OtherCount       uint32              `json:"other_count"`
	OtherNamesSHA256 string              `json:"other_names_sha256"`
}

// EmptyNamesSHA256 hashes the canonical empty sorted JSON name list, [].
const EmptyNamesSHA256 = "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"
const MaxOtherMembers = 1024

func (s BundleSeal) Validate() error {
	if s.Directory.Validate() != nil || !s.DB.valid(s.Directory, Regular) || !s.WAL.valid(s.Directory, Regular) || !s.SHM.valid(s.Directory, Regular) || !s.Journal.valid(s.Directory, Regular) || !s.Metadata.valid(s.Directory, Directory) || s.OtherCount > MaxOtherMembers || !digest(s.OtherNamesSHA256) || (s.OtherCount == 0) != (s.OtherNamesSHA256 == EmptyNamesSHA256) {
		return ErrRecord
	}
	if s.DB.Kind == Absent && (s.WAL.Kind != Absent || s.SHM.Kind != Absent || s.Journal.Kind != Absent || s.Metadata.Kind != Absent || s.OtherCount != 0) {
		return ErrRecord
	}
	members := [...]MemberSeal{s.DB, s.WAL, s.SHM, s.Journal, s.Metadata}
	for n, member := range members {
		if member.Kind != Absent && duplicateInode(member.Inode, members[:n]) {
			return ErrRecord
		}
	}
	return nil
}

func duplicateInode(inode uint64, members []MemberSeal) bool {
	for _, member := range members {
		if member.Kind != Absent && member.Inode == inode {
			return true
		}
	}
	return false
}

type CandidateSeal struct {
	Directory sqliteprep.Location `json:"directory"`
	DB        MemberSeal          `json:"db"`
	CtimeNS   int64               `json:"ctime_ns"`
	SHA256    string              `json:"sha256"`
}

func (s CandidateSeal) Validate() error {
	if s.Directory.Validate() != nil || s.DB.Kind != Regular || !s.DB.valid(s.Directory, Regular) || s.DB.Size == 0 || s.CtimeNS <= 0 || !digest(s.SHA256) {
		return ErrRecord
	}
	return nil
}
