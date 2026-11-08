package sqliteprep

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

// SourceIdentityMaxBytes is independent of the frozen point/event codecs.
// The maximum-value executable control measures the complete eight-role row.
const SourceIdentityMaxBytes = 6 << 10

type SourceRole uint8

const (
	SourceRoot SourceRole = iota
	SourceApps
	SourceIncarnation
	SourceDatabases
	SourceDirectory
	SourceDB
	SourceWAL
	SourceJournal
)

// SourceRoleIdentity has no requester-selected path. The role selects a fixed
// name beneath the protected binding. Absent optional files have no key.
type SourceRoleIdentity struct {
	Role     SourceRole              `json:"role"`
	Location Location                `json:"location"`
	Key      data.SQLiteFileIdentity `json:"key"`
	Member   Member                  `json:"member"`
}

// SourceIdentityCapture binds the retained observation to the exact history
// selected before capture. Store independently selects and joins it again.
type SourceIdentityCapture struct {
	Snapshot            SourceIdentitySnapshot
	ReleaseID           string
	ReleaseSHA256       string
	QualificationSHA256 string
	AllocationSHA256    string
}

type SourceIdentitySnapshot struct {
	BootID     string                `json:"boot_id"`
	CapturedAt time.Time             `json:"captured_at"`
	Roles      [8]SourceRoleIdentity `json:"roles"`
}

func (s SourceIdentitySnapshot) Validate() error {
	if !data.ValidSQLiteBootID(s.BootID) || !utc(s.CapturedAt) {
		return ErrInvalid
	}
	for i, role := range s.Roles {
		if role.Role != SourceRole(i) || validateSourceRole(role, s.Roles[0].Location) != nil {
			return ErrInvalid
		}
		if err := s.distinctRole(i); err != nil {
			return err
		}
	}
	return nil
}

func (s SourceIdentitySnapshot) distinctRole(index int) error {
	role := s.Roles[index]
	if role.Key == (data.SQLiteFileIdentity{}) {
		return nil
	}
	root := s.Roles[0]
	if role.Key.Profile != root.Key.Profile || role.Key.FilesystemUUID != root.Key.FilesystemUUID {
		return ErrInvalid
	}
	for _, prior := range s.Roles[:index] {
		if prior.Key == role.Key || prior.Location.Inode == role.Location.Inode {
			return ErrInvalid
		}
	}
	return nil
}

func validateSourceRole(r SourceRoleIdentity, root Location) error {
	if r.Role >= SourceDB && r.Member.Presence == Absent {
		if r.Role == SourceDB || r.Location != (Location{}) || r.Key != (data.SQLiteFileIdentity{}) || r.Member != (Member{Presence: Absent}) {
			return ErrInvalid
		}
		return nil
	}
	if r.Role < SourceDB {
		if r.Location.Validate() != nil || r.Member != (Member{}) || r.Key.Validate() != nil {
			return ErrInvalid
		}
	} else if !validMember(r.Member, root, true) || r.Member.Presence != Regular || r.Location != sourceMemberLocation(r.Member) || r.Key.Validate() != nil {
		return ErrInvalid
	}
	l := r.Location
	if l.Device != root.Device || l.MountID != root.MountID || l.UID != root.UID || l.GID != root.GID {
		return ErrInvalid
	}
	return nil
}

func sourceMemberLocation(m Member) Location {
	return Location{Device: m.Device, Inode: m.Inode, MountID: m.MountID, UID: m.UID, GID: m.GID, Mode: m.Mode}
}

func (s SourceIdentitySnapshot) Matches(b StoppedBundle) bool {
	return s.Validate() == nil && b.Validate() == nil && s.Roles[SourceDirectory].Location == b.Location && s.Roles[SourceDB].Member == b.DB && s.Roles[SourceWAL].Member == b.WAL && s.Roles[SourceJournal].Member == b.Journal
}

// SourceIdentity is immutable comparison history. It grants no Claim, startup,
// filesystem effect or empty-allocation authority.
type SourceIdentity struct {
	PreparationID       string                 `json:"preparation_id"`
	OperationID         string                 `json:"operation_id"`
	App                 string                 `json:"app"`
	DatabaseID          data.DatabaseID        `json:"database_id"`
	IncarnationID       data.AppIncarnationID  `json:"incarnation_id"`
	BindingID           data.ReplicaBindingID  `json:"binding_id"`
	EpochID             data.ReplicaEpochID    `json:"epoch_id"`
	ReleaseID           string                 `json:"release_id"`
	ReleaseSHA256       string                 `json:"release_sha256"`
	QualificationSHA256 string                 `json:"qualification_sha256"`
	AllocationSHA256    string                 `json:"allocation_sha256"`
	PreparedSHA256      string                 `json:"prepared_sha256"`
	StoppedSHA256       string                 `json:"stopped_sha256"`
	ReceiptSHA256       string                 `json:"receipt_sha256"`
	Snapshot            SourceIdentitySnapshot `json:"snapshot"`
}

func (s SourceIdentity) Validate() error {
	if !data.ValidID(s.PreparationID) || !token.MatchString(s.OperationID) || !appName.MatchString(s.App) || !token.MatchString(s.ReleaseID) || s.Snapshot.Validate() != nil {
		return ErrInvalid
	}
	for _, id := range []string{string(s.DatabaseID), string(s.IncarnationID), string(s.BindingID), string(s.EpochID)} {
		if !data.ValidID(id) {
			return ErrInvalid
		}
	}
	for _, hash := range []string{s.ReleaseSHA256, s.QualificationSHA256, s.AllocationSHA256, s.PreparedSHA256, s.StoppedSHA256, s.ReceiptSHA256} {
		if !data.ValidCatalogHash(hash) {
			return ErrInvalid
		}
	}
	return nil
}

func (s SourceIdentity) CanonicalBytes() ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, ErrInvalid
	}
	if len(raw) > SourceIdentityMaxBytes {
		return nil, ErrLimit
	}
	return raw, nil
}

func DecodeSourceIdentity(raw []byte) (SourceIdentity, error) {
	var s SourceIdentity
	if len(raw) == 0 || len(raw) > SourceIdentityMaxBytes {
		return s, ErrLimit
	}
	if json.Unmarshal(raw, &s) != nil {
		return s, ErrInvalid
	}
	canonical, err := s.CanonicalBytes()
	if err != nil {
		return s, err
	}
	if !bytes.Equal(raw, canonical) {
		return s, ErrInvalid
	}
	return s, nil
}

func (s SourceIdentity) SHA256() (string, error) {
	raw, err := s.CanonicalBytes()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
