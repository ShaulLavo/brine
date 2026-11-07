package data

// SQLiteFileIdentityProfile fixes the local filesystem's no-parent export encoder
// and little-endian word order. Unknown profiles are not interchangeable.
type SQLiteFileIdentityProfile string

const (
	SQLiteFileIdentityExt4LE SQLiteFileIdentityProfile = "linux-ext4-no-parent-le-v1"
	SQLiteFileIdentityXFSLE  SQLiteFileIdentityProfile = "linux-xfs-no-parent-le-v1"
)

// SQLiteFileIdentity compares filesystem objects within a supported profile.
// Strings retain exact immutable bytes as lowercase hex, without slice aliasing.
// Clones can duplicate UUIDs and handles; 32-bit inode generations can collide.
// Equality proves neither physical media nor mount attachment, schema, lock
// ownership or cleanup authority. Callers separately establish file/directory roles.
type SQLiteFileIdentity struct {
	Profile        SQLiteFileIdentityProfile `json:"profile"`
	FilesystemUUID string                    `json:"filesystem_uuid"`
	HandleType     int32                     `json:"handle_type"`
	HandleHex      string                    `json:"handle_hex"`
}

func (identity SQLiteFileIdentity) Validate() error {
	size := 8
	switch identity.Profile {
	case SQLiteFileIdentityExt4LE:
		if identity.HandleType != 1 {
			return ErrInvalid
		}
	case SQLiteFileIdentityXFSLE:
		if identity.HandleType != 1 && identity.HandleType != 0x81 {
			return ErrInvalid
		}
		if identity.HandleType == 0x81 {
			size = 12
		}
	default:
		return ErrInvalid
	}
	if !sqliteIdentityHex(identity.FilesystemUUID, 16) || identity.FilesystemUUID == "00000000000000000000000000000000" {
		return ErrInvalid
	}
	if !sqliteIdentityHex(identity.HandleHex, size) {
		return ErrInvalid
	}
	return nil
}

func sqliteIdentityHex(value string, size int) bool {
	if len(value) != size*2 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}
