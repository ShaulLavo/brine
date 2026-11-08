package sqliteswap

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

// Synthetic comparison fixtures maximize field domains. They are not captured
// filesystem observations and establish no genuine preparation or ownership.
func constructionIdentityFixture(profile data.SQLiteFileIdentityProfile, handle int32) ConstructionIdentityFields {
	sha := strings.Repeat("f", 64)
	f := ConstructionIdentityFields{
		ConstructionRecord: ConstructionRecord{
			OperationID: strings.Repeat("a", 128), DatabaseID: data.DatabaseID(strings.Repeat("f", 32)),
			StageIntentSHA256: sha, StageIntentSequence: 32, BudgetSHA256: sha,
			StagedParent: constructionIdentityLocation(12), StagedDirectory: constructionIdentityLocation(15),
			InputParent: constructionIdentityLocation(13), InputDirectory: constructionIdentityLocation(16),
		},
		Format: ConstructionIdentityFormat, Filename: data.DatabaseFilename(strings.Repeat("a", 128)),
		Source:   BundleSeal{Directory: constructionIdentityLocation(4), DB: constructionIdentityMember(5), WAL: constructionIdentityMember(6), Journal: constructionIdentityMember(7), SHM: constructionIdentityMember(8), Metadata: constructionIdentityMember(9), OtherCount: MaxOtherMembers, OtherNamesSHA256: sha},
		Identity: ConstructionIdentitySnapshot{BootID: "ffffffff-ffff-ffff-ffff-ffffffffffff", Bases: ConstructionIdentityBases{sha, sha, sha}},
	}
	f.Source.Metadata.Kind, f.Source.Metadata.Mode, f.Source.Metadata.Links = Directory, 07777, math.MaxUint64
	ancestorRoles := [...]uint64{0, 1, 2, 3, 10, 11, 14}
	for i, role := range ancestorRoles {
		f.Identity.Ancestors[i] = constructionIdentityLocation(role)
	}
	control := constructionIdentityMember(24)
	control.Size = 0
	f.Identity.Control = &control
	for i := range f.Identity.Roles {
		key := constructionIdentityKey(profile, handle, i)
		f.Identity.Roles[i] = ConstructionIdentityRoleKey{ConstructionIdentityRole(i), ConstructionPresent, &key}
	}
	suffixes := [...]string{"", "-wal", "-shm", "", "-journal", "-wal", "-shm"}
	for i, suffix := range suffixes {
		area := ConstructionInput
		if i >= 3 {
			area = ConstructionStaged
		}
		f.Members = append(f.Members, ConstructionMember{area, string(f.Filename) + suffix, math.MaxUint64, math.MaxUint64 - uint64(17+i)})
	}
	return f
}

func constructionIdentityLocation(role uint64) sqliteprep.Location {
	return sqliteprep.Location{Device: math.MaxUint64, Inode: math.MaxUint64 - role, MountID: math.MaxUint64, UID: math.MaxUint32, GID: math.MaxUint32, Mode: 0700}
}

func constructionIdentityMember(role uint64) MemberSeal {
	return MemberSeal{Kind: Regular, Device: math.MaxUint64, Inode: math.MaxUint64 - role, UID: math.MaxUint32, GID: math.MaxUint32, Mode: 0600, Links: 1, Size: 1 << 40, MtimeNS: math.MaxInt64}
}

func constructionIdentityKey(profile data.SQLiteFileIdentityProfile, handle int32, role int) data.SQLiteFileIdentity {
	width := 16
	if handle == 129 {
		width = 24
	}
	return data.SQLiteFileIdentity{Profile: profile, FilesystemUUID: strings.Repeat("f", 32), HandleType: handle, HandleHex: fmt.Sprintf("%02x", role) + strings.Repeat("f", width-2)}
}

func constructionIdentityOwned(t *testing.T, f ConstructionIdentityFields) ConstructionIdentityRecord {
	t.Helper()
	r, err := NewConstructionIdentityRecord(f)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func constructionIdentityBytes(t *testing.T, r ConstructionIdentityRecord) []byte {
	t.Helper()
	raw, err := EncodeConstructionIdentityRecord(r)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func constructionIdentityJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestConstructionIdentityProfilesAndPresence(t *testing.T) {
	profiles := []struct {
		profile data.SQLiteFileIdentityProfile
		handle  int32
		size    int
	}{{data.SQLiteFileIdentityExt4LE, 1, 10036}, {data.SQLiteFileIdentityXFSLE, 1, 10011}, {data.SQLiteFileIdentityXFSLE, 129, 10261}}
	for _, profile := range profiles {
		f := constructionIdentityFixture(profile.profile, profile.handle)
		raw := constructionIdentityBytes(t, constructionIdentityOwned(t, f))
		if len(raw) != profile.size {
			t.Fatalf("%s/%d: size %d, want %d", profile.profile, profile.handle, len(raw), profile.size)
		}
		constructionIdentityPresenceVariants(t, f)
	}
}

func constructionIdentityPresenceVariants(t *testing.T, f ConstructionIdentityFields) {
	t.Helper()
	for mask := 0; mask < 16; mask++ {
		variant := copyConstructionIdentityFields(f)
		constructionIdentityOmitOriginals(&variant, mask)
		constructionIdentityRoundtrip(t, variant)
	}
	constructionIdentityOmitOriginals(&f, 15)
	f.Source.DB = MemberSeal{Kind: Absent}
	f.Identity.Roles[ConstructionOriginalDBRole] = ConstructionIdentityRoleKey{Role: ConstructionOriginalDBRole, Presence: ConstructionAbsent}
	constructionIdentityRoundtrip(t, f)
}

func constructionIdentityOmitOriginals(f *ConstructionIdentityFields, mask int) {
	members := [...]*MemberSeal{&f.Source.WAL, &f.Source.Journal, &f.Source.SHM, &f.Source.Metadata}
	for i, member := range members {
		if mask&(1<<i) != 0 {
			*member = MemberSeal{Kind: Absent}
			role := ConstructionOriginalWALRole + ConstructionIdentityRole(i)
			f.Identity.Roles[role] = ConstructionIdentityRoleKey{Role: role, Presence: ConstructionAbsent}
		}
	}
	f.Source.OtherCount, f.Source.OtherNamesSHA256 = 0, EmptyNamesSHA256
}

func constructionIdentityRoundtrip(t *testing.T, f ConstructionIdentityFields) {
	t.Helper()
	r := constructionIdentityOwned(t, f)
	raw := constructionIdentityBytes(t, r)
	decoded, err := DecodeConstructionIdentityRecord(raw)
	if err != nil || !reflect.DeepEqual(decoded.Fields(), f) || !bytes.Equal(raw, constructionIdentityBytes(t, decoded)) {
		t.Fatalf("canonical roundtrip: %v", err)
	}
	if !bytes.Equal(raw, constructionIdentityJSON(t, r)) || decoded.Validate() != nil {
		t.Fatal("nested marshaler or validation differs")
	}
}

func TestConstructionIdentityOwnership(t *testing.T) {
	fields := constructionIdentityFixture(data.SQLiteFileIdentityXFSLE, 129)
	record := constructionIdentityOwned(t, fields)
	before := constructionIdentityBytes(t, record)
	constructionIdentityMutateOwnedReferences(&fields)
	view := record.Fields()
	constructionIdentityMutateOwnedReferences(&view)
	if !bytes.Equal(before, constructionIdentityBytes(t, record)) {
		t.Fatal("constructor or Fields leaked owned references")
	}
	decoded, err := DecodeConstructionIdentityRecord(before)
	if err != nil {
		t.Fatal(err)
	}
	view = decoded.Fields()
	constructionIdentityMutateOwnedReferences(&view)
	before[0] = '['
	if !bytes.Equal(constructionIdentityBytes(t, record), constructionIdentityBytes(t, decoded)) {
		t.Fatal("decoder retained input bytes or exposed mutable fields")
	}
	constructionIdentityConcurrentRead(t, decoded)
}

func constructionIdentityMutateOwnedReferences(f *ConstructionIdentityFields) {
	f.Members[0].Inode = 0
	f.Identity.Roles[0].Key.HandleHex = "bad"
	f.Identity.Control.Size = 55
	f.Identity.Ancestors[0].Device = 0
}

func constructionIdentityConcurrentRead(t *testing.T, record ConstructionIdentityRecord) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := EncodeConstructionIdentityRecord(record); done <- err }()
	view := record.Fields()
	constructionIdentityMutateOwnedReferences(&view)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestConstructionIdentityOpaqueKeys(t *testing.T) {
	f := constructionIdentityFixture(data.SQLiteFileIdentityXFSLE, 129)
	// Valid opaque bytes need not encode the synthetic inode in any position.
	f.Identity.Roles[0].Key.HandleHex = strings.Repeat("0", 24)
	f.Identity.Roles[1].Key.HandleType = 1
	f.Identity.Roles[1].Key.HandleHex = strings.Repeat("0", 16)
	constructionIdentityRoundtrip(t, f)
	f.Identity.Control.MtimeNS = 1
	constructionIdentityRoundtrip(t, f)
	if err := f.ConstructionRecord.Validate(f.Filename); !errors.Is(err, ErrRecord) {
		t.Fatalf("old five-member validation changed: %v", err)
	}
	if RecordLimit != 4096 || MaxConstructionMembers != 5 || ConstructionIdentityLimit != 12288 {
		t.Fatal("codec limits changed")
	}
}
