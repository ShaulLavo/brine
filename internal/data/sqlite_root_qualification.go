package data

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

const SQLiteRootQualificationLimit = 8192

// SQLiteRootLocation is comparison metadata, not startup or empty-data authority.
// It deliberately does not change sqliteprep.Location's validation contract.
type SQLiteRootLocation struct {
	Device  uint64 `json:"device"`
	Inode   uint64 `json:"inode"`
	MountID uint64 `json:"mount_id"`
	UID     uint32 `json:"uid"`
	GID     uint32 `json:"gid"`
	Mode    uint32 `json:"mode"`
}

func (l SQLiteRootLocation) Valid() bool {
	return l.Device != 0 && l.Inode != 0 && l.MountID != 0 && l.Mode == 0700
}

// SQLiteRootObservation is captured alongside the real approved probes. A later
// capture cannot qualify an earlier measurement or original allocation.
type SQLiteRootObservation struct {
	BootID       string             `json:"boot_id"`
	Root         RootEvidence       `json:"root"`
	Mapping      MappingEvidence    `json:"mapping"`
	RootLocation SQLiteRootLocation `json:"root_location"`
	RootKey      SQLiteFileIdentity `json:"root_key"`
	Directory    SQLiteRootLocation `json:"directory"`
	DirectoryKey SQLiteFileIdentity `json:"directory_key"`
	CapturedAt   time.Time          `json:"captured_at"`
}

func (o SQLiteRootObservation) Valid() bool {
	if (o.Root.Filesystem != "ext4" && o.Root.Filesystem != "xfs") || o.Mapping.ObservedAt.Before(o.Root.ObservedAt) || !ValidRoot(string(o.Root.Root)) || !ValidSQLiteBootID(o.BootID) || !o.RootLocation.Valid() || !o.Directory.Valid() || o.RootKey.Validate() != nil || o.DirectoryKey.Validate() != nil || o.CapturedAt.IsZero() {
		return false
	}
	if o.RootKey == o.DirectoryKey || o.RootLocation.Inode == o.Directory.Inode || o.RootKey.Profile != o.DirectoryKey.Profile || o.RootKey.FilesystemUUID != o.DirectoryKey.FilesystemUUID || o.RootLocation.Device != o.Directory.Device || o.RootLocation.MountID != o.Directory.MountID || o.RootLocation.UID != o.Directory.UID || o.RootLocation.GID != o.Directory.GID {
		return false
	}
	profile := SQLiteFileIdentityExt4LE
	if o.Root.Filesystem == "xfs" {
		profile = SQLiteFileIdentityXFSLE
	}
	return o.RootKey.Profile == profile && o.Root.Admits(o.Root.Root, 0) && o.Root.Device == o.RootLocation.Device && o.Root.Inode == o.RootLocation.Inode && o.Mapping.Image == MappingProbeImage && o.Mapping.Admits(o.Mapping.Runtime, o.Root) && o.Mapping.RunnerUID == o.RootLocation.UID && o.Mapping.RunnerGID == o.RootLocation.GID && !o.Root.ObservedAt.After(o.CapturedAt) && !o.Mapping.ObservedAt.After(o.CapturedAt)
}

func ValidSQLiteBootID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		hyphen := i == 8 || i == 13 || i == 18 || i == 23
		if hyphen && c != '-' {
			return false
		}
		if hyphen {
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return id != "00000000-0000-0000-0000-000000000000"
}

// SQLiteRootQualification is immutable history derived by Store from the
// producing operation and its saved plan. Origin is allocation or release_baseline.
type SQLiteRootQualification struct {
	OperationID         string                `json:"operation_id"`
	SourceOperationID   string                `json:"source_operation_id,omitempty"`
	ProbeIntentSequence uint64                `json:"probe_intent_sequence"`
	ProbeIntentSHA256   string                `json:"probe_intent_sha256"`
	PlanID              string                `json:"plan_id"`
	Requester           string                `json:"requester"`
	App                 string                `json:"app"`
	TargetSHA256        string                `json:"target_sha256"`
	PolicyHash          string                `json:"policy_hash"`
	DesiredHash         string                `json:"desired_hash"`
	DatabaseID          DatabaseID            `json:"database_id"`
	IncarnationID       AppIncarnationID      `json:"incarnation_id"`
	AllocationSHA256    string                `json:"allocation_sha256"`
	Origin              string                `json:"origin"`
	Observation         SQLiteRootObservation `json:"observation"`
}

func (q SQLiteRootQualification) CanonicalBytes() ([]byte, error) {
	if len(q.SourceOperationID) > 256 || q.SourceOperationID != "" && (q.SourceOperationID == q.OperationID || q.Origin != "release_baseline") || q.ProbeIntentSequence == 0 || !ValidCatalogHash(q.ProbeIntentSHA256) || !sqliteRootDigest(q.PlanID) || !sqliteRootDigest(q.PolicyHash) || !sqliteRootDigest(q.DesiredHash) || q.OperationID == "" || len(q.OperationID) > 256 || q.Requester == "" || len(q.Requester) > 256 || q.App == "" || !ValidID(string(q.DatabaseID)) || !ValidID(string(q.IncarnationID)) || !ValidCatalogHash(q.AllocationSHA256) || !ValidCatalogHash(q.TargetSHA256) || (q.Origin != "allocation" && q.Origin != "release_baseline") || !q.Observation.Valid() {
		return nil, ErrInvalid
	}
	raw, err := json.Marshal(q)
	if err != nil || len(raw) > SQLiteRootQualificationLimit {
		return nil, ErrInvalid
	}
	return raw, nil
}

func DecodeSQLiteRootQualification(raw []byte) (SQLiteRootQualification, error) {
	var q SQLiteRootQualification
	if len(raw) > SQLiteRootQualificationLimit || json.Unmarshal(raw, &q) != nil {
		return q, ErrInvalid
	}
	canonical, err := q.CanonicalBytes()
	if err != nil || !bytes.Equal(canonical, raw) {
		return SQLiteRootQualification{}, ErrInvalid
	}
	return q, nil
}

func sqliteRootDigest(value string) bool {
	return strings.HasPrefix(value, "sha256:") && ValidCatalogHash(strings.TrimPrefix(value, "sha256:"))
}
