package data

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// SQLiteStorageOrigin identifies protected placement history, not a live path.
type SQLiteStorageOrigin string

const SQLiteStorageReleaseBaseline SQLiteStorageOrigin = "release_baseline"

// SQLiteStoragePlacement selects one genuine committed pre-activation release.
// Activated placements need a separate protected candidate association.
type SQLiteStoragePlacement struct {
	BindingID     ReplicaBindingID    `json:"binding_id"`
	EpochID       ReplicaEpochID      `json:"epoch_id"`
	ReleaseID     string              `json:"release_id"`
	ReleaseSHA256 string              `json:"release_sha256"`
	Origin        SQLiteStorageOrigin `json:"origin"`
	OriginSHA256  string              `json:"origin_sha256"`
	BasisSHA256   string              `json:"basis_sha256"`
	Directory     SQLiteRootLocation  `json:"directory"`
	Key           SQLiteFileIdentity  `json:"key"`
	BootID        string              `json:"boot_id"`
}

// SQLiteStorageHistory preserves original measurements without reissuing them.
// Store must rejoin these DTOs to protected records; they grant no effect permit.
type SQLiteStorageHistory struct {
	Database            SQLiteDatabaseBinding   `json:"database"`
	OriginalAllocation  AllocationReceipt       `json:"original_allocation"`
	AllocationSHA256    string                  `json:"allocation_sha256"`
	RootQualification   SQLiteRootQualification `json:"root_qualification"`
	QualificationSHA256 string                  `json:"qualification_sha256"`
	Placement           SQLiteStoragePlacement  `json:"placement"`
}

// SQLiteStorageObservation contains metadata from held read-only descriptors.
// It intentionally has no MappingEvidence or affirmative probe capabilities.
type SQLiteStorageObservation struct {
	BootID        string             `json:"boot_id"`
	Root          RootEvidence       `json:"root"`
	RootDirectory SQLiteRootLocation `json:"root_directory"`
	RootKey       SQLiteFileIdentity `json:"root_key"`
	Directory     SQLiteRootLocation `json:"directory"`
	DirectoryKey  SQLiteFileIdentity `json:"directory_key"`
}

type SQLiteStorageView struct {
	History SQLiteStorageHistory     `json:"history"`
	Current SQLiteStorageObservation `json:"current"`
}

func sqliteStorageHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (h SQLiteStorageHistory) Validate() error {
	a, q, p, b := h.OriginalAllocation, h.RootQualification, h.Placement, h.Database
	allocation, err := json.Marshal(a)
	if err != nil || !a.Valid() || a.RootProof == nil || a.MappingProof == nil || sqliteStorageHash(allocation) != h.AllocationSHA256 {
		return ErrInvalid
	}
	qualification, err := q.CanonicalBytes()
	if err != nil || sqliteStorageHash(qualification) != h.QualificationSHA256 || q.Origin != string(SQLiteStorageReleaseBaseline) || q.AllocationSHA256 != h.AllocationSHA256 {
		return ErrInvalid
	}
	relative, err := RelativeDirectory(b.IncarnationID, b.DatabaseID)
	if err != nil || relative != b.RelativeDirectory || b.DatabaseID != a.DatabaseID || b.IncarnationID != a.IncarnationID || q.DatabaseID != b.DatabaseID || q.IncarnationID != b.IncarnationID || q.Observation.Root.Root != b.Root || a.RootProof.Root != b.Root {
		return ErrInvalid
	}
	o := q.Observation
	if o.RootLocation.Device != a.RootDevice || o.RootLocation.Inode != a.RootInode || o.Directory.Device != a.DirectoryDevice || o.Directory.Inode != a.DirectoryInode {
		return ErrInvalid
	}
	if !ValidID(string(p.BindingID)) || !ValidID(string(p.EpochID)) || p.BindingID != b.ReplicaBindingID || p.Origin != SQLiteStorageReleaseBaseline || p.ReleaseID != q.OperationID || !ValidCatalogHash(p.ReleaseSHA256) || p.OriginSHA256 != h.QualificationSHA256 || p.BasisSHA256 != h.AllocationSHA256 || p.Directory != o.Directory || p.Key != o.DirectoryKey || p.BootID != o.BootID {
		return ErrInvalid
	}
	return nil
}

func (o SQLiteStorageObservation) Validate() error {
	r, d := o.RootDirectory, o.Directory
	if !ValidSQLiteBootID(o.BootID) || !ValidRoot(string(o.Root.Root)) || !r.Valid() || !d.Valid() || o.RootKey.Validate() != nil || o.DirectoryKey.Validate() != nil {
		return ErrInvalid
	}
	profile := SQLiteFileIdentityExt4LE
	if o.Root.Filesystem == "xfs" {
		profile = SQLiteFileIdentityXFSLE
	}
	if (o.Root.Filesystem != "ext4" && o.Root.Filesystem != "xfs") || o.RootKey.Profile != profile || o.RootKey.Profile != o.DirectoryKey.Profile || o.RootKey.FilesystemUUID != o.DirectoryKey.FilesystemUUID || o.RootKey == o.DirectoryKey {
		return ErrInvalid
	}
	if o.Root.POSIXLocks || o.Root.DurableRename || o.Root.ObservedAt.IsZero() || o.Root.Device != r.Device || o.Root.Inode != r.Inode || r.Inode == d.Inode || r.Device != d.Device || r.MountID != d.MountID || r.UID != d.UID || r.GID != d.GID {
		return ErrInvalid
	}
	return nil
}

// QualifySQLiteStorage compares history to current metadata without changing
// either. A matching path or inode alone cannot authenticate an old probe.
func QualifySQLiteStorage(history SQLiteStorageHistory, current SQLiteStorageObservation) (SQLiteStorageView, error) {
	if history.Validate() != nil || current.Validate() != nil {
		return SQLiteStorageView{}, ErrInvalid
	}
	old := history.RootQualification.Observation
	if current.Root.Root != old.Root.Root || current.Root.Filesystem != old.Root.Filesystem || !sqliteStorageCorresponds(old.BootID, current.BootID, old.RootLocation, current.RootDirectory, old.RootKey, current.RootKey) || !sqliteStorageCorresponds(history.Placement.BootID, current.BootID, history.Placement.Directory, current.Directory, history.Placement.Key, current.DirectoryKey) {
		return SQLiteStorageView{}, ErrInvalid
	}
	return SQLiteStorageView{History: history, Current: current}, nil
}

func sqliteStorageCorresponds(oldBoot, boot string, old, current SQLiteRootLocation, key, currentKey SQLiteFileIdentity) bool {
	if key != currentKey || old.Inode != current.Inode || old.UID != current.UID || old.GID != current.GID || old.Mode != current.Mode {
		return false
	}
	return oldBoot != boot || old == current
}

func (v SQLiteStorageView) AdmitRoot(root PersistentRoot, minimum uint64) error {
	if _, err := QualifySQLiteStorage(v.History, v.Current); err != nil {
		return err
	}
	current := v.Current.Root
	if current.Root != root || current.FreeBytes < minimum || current.FreeInodes == 0 {
		return ErrInvalid
	}
	// Only the unchanged qualification supplies lock and rename capability.
	if !v.History.RootQualification.Observation.Root.Admits(root, 0) {
		return ErrInvalid
	}
	return nil
}

func (v SQLiteStorageView) AdmitMapping(runtime RuntimeIdentity) error {
	if _, err := QualifySQLiteStorage(v.History, v.Current); err != nil {
		return err
	}
	old := v.History.RootQualification.Observation
	if !old.Mapping.Admits(runtime, old.Root) || old.Mapping.Image != MappingProbeImage || old.Mapping.RunnerUID != v.Current.RootDirectory.UID || old.Mapping.RunnerGID != v.Current.RootDirectory.GID {
		return ErrInvalid
	}
	return nil
}
