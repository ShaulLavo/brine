package sqliteswap

import (
	"slices"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

const ConstructionIdentityLimit = 12288
const ConstructionIdentityFormat = "brine-sqlite-swap-construction-v2"

// ConstructionIdentityRole fixes placement within the creation snapshot. It is
// not a path, a descriptor, or permission to create or reopen an object.
type ConstructionIdentityRole uint8

const (
	ConstructionRootRole ConstructionIdentityRole = iota
	ConstructionAppsRole
	ConstructionIncarnationRole
	ConstructionDatabasesRole
	ConstructionOriginalDirectoryRole
	ConstructionOriginalDBRole
	ConstructionOriginalWALRole
	ConstructionOriginalJournalRole
	ConstructionOriginalSHMRole
	ConstructionOriginalMetadataRole
	ConstructionChangesRole
	ConstructionOperationRole
	ConstructionStagedParentRole
	ConstructionInputParentRole
	ConstructionPreservedParentRole
	ConstructionStagedDirectoryRole
	ConstructionInputDirectoryRole
	ConstructionInputDBRole
	ConstructionInputWALRole
	ConstructionInputSHMRole
	ConstructionStagedDBRole
	ConstructionStagedJournalRole
	ConstructionStagedWALRole
	ConstructionStagedSHMRole
	ConstructionControlRole
	ConstructionIdentityRoleCount
)

type ConstructionIdentityRoleKey struct {
	Role     ConstructionIdentityRole `json:"role"`
	Presence ConstructionPresence     `json:"presence"`
	Key      *data.SQLiteFileIdentity `json:"key,omitempty"`
}

// ConstructionIdentityBases reference protected records. Hash syntax does not
// establish their provenance or qualify preparation, allocation, or ownership.
type ConstructionIdentityBases struct {
	PreparationAssociationSHA256 string `json:"preparation_association_sha256"`
	ClaimBasisSHA256             string `json:"claim_basis_sha256"`
	AllocationReceiptSHA256      string `json:"allocation_receipt_sha256"`
}

// ConstructionIdentitySnapshot contains creation observations only. Ancestors
// are root, apps, incarnation, databases, changes, operation, preserved parent.
// Control is observed after exclusive creation, before the record write. Its
// initial size/mtime are not assertions about a later control observation.
type ConstructionIdentitySnapshot struct {
	ConstructionSHA256 string                                                     `json:"construction_sha256,omitempty"`
	BootID             string                                                     `json:"boot_id"`
	Bases              ConstructionIdentityBases                                  `json:"bases"`
	Ancestors          [7]sqliteprep.Location                                     `json:"ancestors"`
	Control            *MemberSeal                                                `json:"control"`
	Roles              [ConstructionIdentityRoleCount]ConstructionIdentityRoleKey `json:"roles"`
}

// ConstructionIdentityFields is mutable comparison data, not an immutable
// record. The embedded core's five-member validator does not apply to this
// seven-member format. Use NewConstructionIdentityRecord for the owned boundary.
type ConstructionIdentityFields struct {
	ConstructionRecord
	Format   string                       `json:"format"`
	Filename data.DatabaseFilename        `json:"filename"`
	Source   BundleSeal                   `json:"source"`
	Identity ConstructionIdentitySnapshot `json:"identity"`
}

// ConstructionIdentityRecord owns its slices and pointed-to values. It grants
// no source, helper, lock, staging, disposal, or recovery authority. The zero
// value is invalid. Fields returns a separate mutable copy for comparison.
type ConstructionIdentityRecord struct {
	fields ConstructionIdentityFields
}

func NewConstructionIdentityRecord(fields ConstructionIdentityFields) (ConstructionIdentityRecord, error) {
	if fields.Validate() != nil {
		return ConstructionIdentityRecord{}, ErrRecord
	}
	return ConstructionIdentityRecord{fields: copyConstructionIdentityFields(fields)}, nil
}

func (r ConstructionIdentityRecord) Fields() ConstructionIdentityFields {
	return copyConstructionIdentityFields(r.fields)
}

func (r ConstructionIdentityRecord) Validate() error { return r.fields.Validate() }

func copyConstructionIdentityFields(fields ConstructionIdentityFields) ConstructionIdentityFields {
	fields.Members = slices.Clone(fields.Members)
	if fields.Identity.Control != nil {
		control := *fields.Identity.Control
		fields.Identity.Control = &control
	}
	for i, role := range fields.Identity.Roles {
		if role.Key != nil {
			key := *role.Key
			fields.Identity.Roles[i].Key = &key
		}
	}
	return fields
}
