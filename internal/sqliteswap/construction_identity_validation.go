package sqliteswap

import (
	"regexp"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

var constructionBootID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (f ConstructionIdentityFields) Validate() error {
	if f.Format != ConstructionIdentityFormat || !constructionFilename.MatchString(string(f.Filename)) || !operationID.MatchString(f.OperationID) || !data.ValidID(string(f.DatabaseID)) {
		return ErrRecord
	}
	if !digest(f.StageIntentSHA256) || !digest(f.BudgetSHA256) || f.StageIntentSequence < 2 || f.StageIntentSequence > 32 || len(f.Members) != 7 || f.Source.Validate() != nil {
		return ErrRecord
	}
	if !validConstructionIdentitySnapshot(f.Identity) || validateConstructionIdentityDirectories(f) != nil || validateConstructionIdentityMembers(f) != nil {
		return ErrRecord
	}
	return validateConstructionIdentityRoles(f)
}

func validConstructionIdentitySnapshot(s ConstructionIdentitySnapshot) bool {
	if s.ConstructionSHA256 != "" || !constructionBootID.MatchString(s.BootID) || s.BootID == "00000000-0000-0000-0000-000000000000" {
		return false
	}
	if !digest(s.Bases.PreparationAssociationSHA256) || !digest(s.Bases.ClaimBasisSHA256) || !digest(s.Bases.AllocationReceiptSHA256) || s.Control == nil {
		return false
	}
	return s.Control.Kind == Regular && s.Control.Size == 0 && s.Control.valid(s.Ancestors[5], Regular)
}

func validateConstructionIdentityDirectories(f ConstructionIdentityFields) error {
	root := f.Identity.Ancestors[0]
	locations := [...]sqliteprep.Location{f.Source.Directory, f.StagedParent, f.StagedDirectory, f.InputParent, f.InputDirectory}
	for _, location := range f.Identity.Ancestors {
		if location.Validate() != nil || !sameConstructionDevice(root, location) {
			return ErrRecord
		}
	}
	for _, location := range locations {
		if location.Validate() != nil || !sameConstructionDevice(root, location) {
			return ErrRecord
		}
	}
	return nil
}

func validateConstructionIdentityMembers(f ConstructionIdentityFields) error {
	suffixes := [...]string{"", "-wal", "-shm", "", "-journal", "-wal", "-shm"}
	for i, member := range f.Members {
		area := ConstructionInput
		if i >= 3 {
			area = ConstructionStaged
		}
		if member.Area != area || member.Name != string(f.Filename)+suffixes[i] || member.Device != f.Source.Directory.Device || member.Inode == 0 {
			return ErrRecord
		}
	}
	return nil
}

// Only device/inode is duplicated here for the bounded nonalias check. Keys
// retain opaque handles; no handle byte is interpreted as an inode number.
type constructionIdentityObject struct {
	device uint64
	inode  uint64
}

func constructionIdentityObjects(f ConstructionIdentityFields) [ConstructionIdentityRoleCount]constructionIdentityObject {
	var objects [ConstructionIdentityRoleCount]constructionIdentityObject
	ancestorRoles := [...]ConstructionIdentityRole{ConstructionRootRole, ConstructionAppsRole, ConstructionIncarnationRole, ConstructionDatabasesRole, ConstructionChangesRole, ConstructionOperationRole, ConstructionPreservedParentRole}
	for i, role := range ancestorRoles {
		location := f.Identity.Ancestors[i]
		objects[role] = constructionIdentityObject{location.Device, location.Inode}
	}
	objects[ConstructionOriginalDirectoryRole] = constructionIdentityObject{f.Source.Directory.Device, f.Source.Directory.Inode}
	objects[ConstructionStagedParentRole] = constructionIdentityObject{f.StagedParent.Device, f.StagedParent.Inode}
	objects[ConstructionInputParentRole] = constructionIdentityObject{f.InputParent.Device, f.InputParent.Inode}
	objects[ConstructionStagedDirectoryRole] = constructionIdentityObject{f.StagedDirectory.Device, f.StagedDirectory.Inode}
	objects[ConstructionInputDirectoryRole] = constructionIdentityObject{f.InputDirectory.Device, f.InputDirectory.Inode}
	source := [...]MemberSeal{f.Source.DB, f.Source.WAL, f.Source.Journal, f.Source.SHM, f.Source.Metadata}
	for i, member := range source {
		objects[int(ConstructionOriginalDBRole)+i] = constructionIdentityObject{member.Device, member.Inode}
	}
	for role := ConstructionInputDBRole; role < ConstructionControlRole; role++ {
		member := f.Members[role-ConstructionInputDBRole]
		objects[role] = constructionIdentityObject{member.Device, member.Inode}
	}
	control := f.Identity.Control
	objects[ConstructionControlRole] = constructionIdentityObject{control.Device, control.Inode}
	return objects
}

func validateConstructionIdentityRoles(f ConstructionIdentityFields) error {
	objects := constructionIdentityObjects(f)
	keys := make(map[data.SQLiteFileIdentity]bool, ConstructionIdentityRoleCount)
	inodes := make(map[constructionIdentityObject]bool, ConstructionIdentityRoleCount)
	root := f.Identity.Roles[ConstructionRootRole].Key
	for i, role := range f.Identity.Roles {
		if int(role.Role) != i || !validConstructionIdentityRole(role, root, objects[i]) {
			return ErrRecord
		}
		if role.Presence == ConstructionAbsent {
			continue
		}
		if keys[*role.Key] || inodes[objects[i]] {
			return ErrRecord
		}
		keys[*role.Key], inodes[objects[i]] = true, true
	}
	return nil
}

func validConstructionIdentityRole(role ConstructionIdentityRoleKey, root *data.SQLiteFileIdentity, object constructionIdentityObject) bool {
	if object.inode == 0 {
		return role.Presence == ConstructionAbsent && role.Key == nil
	}
	if role.Presence != ConstructionPresent || role.Key == nil || root == nil || role.Key.Validate() != nil {
		return false
	}
	return role.Key.Profile == root.Profile && role.Key.FilesystemUUID == root.FilesystemUUID
}
