package data

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func sqliteFileIdentityFixture() SQLiteFileIdentity {
	return SQLiteFileIdentity{Profile: SQLiteFileIdentityXFSLE, FilesystemUUID: "00112233445566778899aabbccddeeff", HandleType: 0x81, HandleHex: "010203040506070800000000"}
}

func TestSQLiteFileIdentityProfiles(t *testing.T) {
	cases := []SQLiteFileIdentity{
		sqliteFileIdentityFixture(),
		{Profile: SQLiteFileIdentityXFSLE, FilesystemUUID: strings.Repeat("f", 32), HandleType: 1, HandleHex: strings.Repeat("0", 16)},
		{Profile: SQLiteFileIdentityExt4LE, FilesystemUUID: strings.Repeat("f", 32), HandleType: 1, HandleHex: "ffffffff00000000"},
	}
	for _, identity := range cases {
		if err := identity.Validate(); err != nil {
			t.Fatalf("valid opaque identity refused: %+v: %v", identity, err)
		}
		sqliteFileIdentityRoundTrip(t, identity)
	}
}

func sqliteFileIdentityRoundTrip(t *testing.T, identity SQLiteFileIdentity) {
	t.Helper()
	raw, err := json.Marshal(identity)
	if err != nil {
		t.Fatal(err)
	}
	var got SQLiteFileIdentity
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got != identity || got.Validate() != nil {
		t.Fatalf("round trip changed identity: %s", raw)
	}
	identities := map[SQLiteFileIdentity]bool{identity: true}
	if !identities[got] {
		t.Fatal("identity is not a comparable value")
	}
}

type sqliteIdentityInvalidCase struct {
	name     string
	identity SQLiteFileIdentity
}

func TestSQLiteFileIdentityRejectsInvalid(t *testing.T) {
	cases := []sqliteIdentityInvalidCase{
		{"zero", SQLiteFileIdentity{}},
		{"unknown profile", SQLiteFileIdentity{Profile: "linux-other-le-v1", FilesystemUUID: strings.Repeat("f", 32), HandleType: 1, HandleHex: strings.Repeat("0", 16)}},
	}
	base := sqliteFileIdentityFixture()
	for _, uuid := range []string{"", strings.Repeat("0", 32), strings.Repeat("1", 30), strings.Repeat("1", 34), strings.Repeat("A", 32), strings.Repeat("z", 32), "00112233-4455-6677-8899-aabbccddeeff"} {
		bad := base
		bad.FilesystemUUID = uuid
		cases = append(cases, sqliteIdentityInvalidCase{"uuid " + uuid, bad})
	}
	for _, handle := range []string{"", strings.Repeat("1", 16), strings.Repeat("1", 23), strings.Repeat("1", 25), strings.Repeat("f", 256), strings.Repeat("A", 24), strings.Repeat("z", 24)} {
		bad := base
		bad.HandleHex = handle
		cases = append(cases, sqliteIdentityInvalidCase{"handle " + handle, bad})
	}
	for _, kind := range []int32{-1, 0, 2, 0x82, 255} {
		bad := base
		bad.HandleType = kind
		cases = append(cases, sqliteIdentityInvalidCase{"type", bad})
	}
	bad := base
	bad.Profile = SQLiteFileIdentityExt4LE
	cases = append(cases, sqliteIdentityInvalidCase{"cross profile", bad})
	for _, test := range cases {
		sqliteFileIdentityReject(t, test.name, test.identity)
	}
}

func sqliteFileIdentityReject(t *testing.T, name string, identity SQLiteFileIdentity) {
	t.Helper()
	if !errors.Is(identity.Validate(), ErrInvalid) {
		t.Fatalf("%s accepted: %+v", name, identity)
	}
}

func TestSQLiteFileIdentityExactEquality(t *testing.T) {
	original := sqliteFileIdentityFixture()
	changed := original
	changed.FilesystemUUID = "10112233445566778899aabbccddeeff"
	if changed == original {
		t.Fatal("UUID ignored")
	}
	changed = original
	changed.HandleHex = "010203040506070800000001"
	if changed == original {
		t.Fatal("opaque generation ignored")
	}
	xfs := original
	xfs.HandleType = 1
	xfs.HandleHex = "0102030400000000"
	ext4 := xfs
	ext4.Profile = SQLiteFileIdentityExt4LE
	if ext4.Validate() != nil || xfs.Validate() != nil || ext4 == xfs {
		t.Fatal("cross-profile equality")
	}
}
