package sqliteswap

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

func TestConstructionIdentityInvalidFields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ConstructionIdentityFields)
	}{
		{"format", func(f *ConstructionIdentityFields) { f.Format += "x" }},
		{"empty filename", func(f *ConstructionIdentityFields) { f.Filename = "" }},
		{"long filename", func(f *ConstructionIdentityFields) { f.Filename = data.DatabaseFilename(strings.Repeat("a", 129)) }},
		{"path filename", func(f *ConstructionIdentityFields) { f.Filename = "../db" }},
		{"escaped filename", func(f *ConstructionIdentityFields) { f.Filename = "a<" }},
		{"non ASCII filename", func(f *ConstructionIdentityFields) { f.Filename = "é" }},
		{"operation empty", func(f *ConstructionIdentityFields) { f.OperationID = "" }},
		{"operation path", func(f *ConstructionIdentityFields) { f.OperationID = "a/b" }},
		{"operation length", func(f *ConstructionIdentityFields) { f.OperationID += "a" }},
		{"database length", func(f *ConstructionIdentityFields) { f.DatabaseID += "f" }},
		{"database uppercase", func(f *ConstructionIdentityFields) { f.DatabaseID = data.DatabaseID(strings.Repeat("F", 32)) }},
		{"intent uppercase", func(f *ConstructionIdentityFields) { f.StageIntentSHA256 = strings.Repeat("F", 64) }},
		{"budget hash", func(f *ConstructionIdentityFields) { f.BudgetSHA256 = "sha256:" + f.BudgetSHA256 }},
		{"sequence before intent", func(f *ConstructionIdentityFields) { f.StageIntentSequence = 1 }},
		{"sequence overflow domain", func(f *ConstructionIdentityFields) { f.StageIntentSequence = 33 }},
		{"preparation hash", func(f *ConstructionIdentityFields) { f.Identity.Bases.PreparationAssociationSHA256 = "" }},
		{"claim hash", func(f *ConstructionIdentityFields) { f.Identity.Bases.ClaimBasisSHA256 = strings.Repeat("F", 64) }},
		{"allocation hash", func(f *ConstructionIdentityFields) { f.Identity.Bases.AllocationReceiptSHA256 += "f" }},
		{"self hash cycle", func(f *ConstructionIdentityFields) { f.Identity.ConstructionSHA256 = f.BudgetSHA256 }},
		{"boot empty", func(f *ConstructionIdentityFields) { f.Identity.BootID = "" }},
		{"boot zero", func(f *ConstructionIdentityFields) { f.Identity.BootID = "00000000-0000-0000-0000-000000000000" }},
		{"boot uppercase", func(f *ConstructionIdentityFields) { f.Identity.BootID = strings.ToUpper(f.Identity.BootID) }},
		{"boot undashed", func(f *ConstructionIdentityFields) { f.Identity.BootID = strings.Repeat("f", 32) }},
		{"boot alternate placement", func(f *ConstructionIdentityFields) { f.Identity.BootID = "fffffffff-fff-ffff-ffff-ffffffffffff" }},
		{"boot newline", func(f *ConstructionIdentityFields) { f.Identity.BootID += "\n" }},
		{"missing control", func(f *ConstructionIdentityFields) { f.Identity.Control = nil }},
		{"control absent", func(f *ConstructionIdentityFields) { *f.Identity.Control = MemberSeal{Kind: Absent} }},
		{"post write control", func(f *ConstructionIdentityFields) { f.Identity.Control.Size = 10261 }},
		{"negative control size", func(f *ConstructionIdentityFields) { f.Identity.Control.Size = -1 }},
		{"control mtime", func(f *ConstructionIdentityFields) { f.Identity.Control.MtimeNS = 0 }},
		{"control directory", func(f *ConstructionIdentityFields) { f.Identity.Control.Kind = Directory }},
		{"control mode", func(f *ConstructionIdentityFields) { f.Identity.Control.Mode = 0644 }},
		{"control hardlink", func(f *ConstructionIdentityFields) { f.Identity.Control.Links = 2 }},
		{"control owner", func(f *ConstructionIdentityFields) { f.Identity.Control.UID-- }},
		{"control group", func(f *ConstructionIdentityFields) { f.Identity.Control.GID-- }},
		{"control device", func(f *ConstructionIdentityFields) { f.Identity.Control.Device-- }},
		{"control inode missing", func(f *ConstructionIdentityFields) { f.Identity.Control.Inode = 0 }},
		{"control aliases operation", func(f *ConstructionIdentityFields) { f.Identity.Control.Inode = f.Identity.Ancestors[5].Inode }},
		{"control aliases source", func(f *ConstructionIdentityFields) { f.Identity.Control.Inode = f.Source.DB.Inode }},
		{"control key absent", func(f *ConstructionIdentityFields) {
			f.Identity.Roles[24] = ConstructionIdentityRoleKey{Role: 24, Presence: ConstructionAbsent}
		}},
		{"source DB absent with sidecars", func(f *ConstructionIdentityFields) { f.Source.DB = MemberSeal{Kind: Absent} }},
		{"source DB wrong type", func(f *ConstructionIdentityFields) { f.Source.DB.Kind = Directory }},
		{"source metadata wrong type", func(f *ConstructionIdentityFields) { f.Source.Metadata.Kind = Regular }},
		{"source mode", func(f *ConstructionIdentityFields) { f.Source.WAL.Mode = 0644 }},
		{"source size", func(f *ConstructionIdentityFields) { f.Source.WAL.Size = 1<<40 + 1 }},
		{"source mtime", func(f *ConstructionIdentityFields) { f.Source.Journal.MtimeNS = -1 }},
		{"source hardlink", func(f *ConstructionIdentityFields) { f.Source.SHM.Links = 2 }},
		{"source foreign owner", func(f *ConstructionIdentityFields) { f.Source.DB.UID-- }},
		{"source foreign group", func(f *ConstructionIdentityFields) { f.Source.Metadata.GID-- }},
		{"source foreign device", func(f *ConstructionIdentityFields) { f.Source.DB.Device-- }},
		{"source alias", func(f *ConstructionIdentityFields) { f.Source.DB.Inode = f.Source.WAL.Inode }},
		{"source key missing", func(f *ConstructionIdentityFields) { f.Identity.Roles[5].Key = nil }},
		{"source false absence", func(f *ConstructionIdentityFields) {
			f.Identity.Roles[6] = ConstructionIdentityRoleKey{Role: 6, Presence: ConstructionAbsent}
		}},
		{"source uncaptured absence", func(f *ConstructionIdentityFields) { f.Source.WAL = MemberSeal{Kind: Absent} }},
		{"source absent with metadata", func(f *ConstructionIdentityFields) { f.Source.WAL.Kind = Absent }},
		{"unknown count too large", func(f *ConstructionIdentityFields) { f.Source.OtherCount++ }},
		{"unknown count no digest", func(f *ConstructionIdentityFields) { f.Source.OtherNamesSHA256 = EmptyNamesSHA256 }},
		{"empty count nonempty digest", func(f *ConstructionIdentityFields) { f.Source.OtherCount = 0 }},
		{"unknown names uppercase", func(f *ConstructionIdentityFields) { f.Source.OtherNamesSHA256 = strings.Repeat("F", 64) }},
		{"too few members", func(f *ConstructionIdentityFields) { f.Members = f.Members[:6] }},
		{"too many members", func(f *ConstructionIdentityFields) { f.Members = append(f.Members, f.Members[0]) }},
		{"crossed member area", func(f *ConstructionIdentityFields) { f.Members[0].Area = ConstructionStaged }},
		{"foreign member area", func(f *ConstructionIdentityFields) { f.Members[0].Area = "other" }},
		{"foreign member name", func(f *ConstructionIdentityFields) { f.Members[6].Name += "-other" }},
		{"member foreign device", func(f *ConstructionIdentityFields) { f.Members[1].Device-- }},
		{"member no inode", func(f *ConstructionIdentityFields) { f.Members[1].Inode = 0 }},
		{"member reorder", func(f *ConstructionIdentityFields) { f.Members[0], f.Members[1] = f.Members[1], f.Members[0] }},
		{"member duplicate name", func(f *ConstructionIdentityFields) { f.Members[1].Name = f.Members[0].Name }},
		{"member inode alias", func(f *ConstructionIdentityFields) { f.Members[1].Inode = f.Members[0].Inode }},
		{"member aliases source", func(f *ConstructionIdentityFields) { f.Members[0].Inode = f.Source.DB.Inode }},
		{"member aliases ancestor", func(f *ConstructionIdentityFields) { f.Members[0].Inode = f.Identity.Ancestors[0].Inode }},
		{"directory aliases leaf", func(f *ConstructionIdentityFields) { f.InputDirectory.Inode = f.StagedDirectory.Inode }},
		{"role foreign", func(f *ConstructionIdentityFields) { f.Identity.Roles[24].Role = ConstructionIdentityRoleCount }},
		{"role duplicate", func(f *ConstructionIdentityFields) { f.Identity.Roles[1].Role = 0 }},
		{"role reordered", func(f *ConstructionIdentityFields) {
			f.Identity.Roles[1], f.Identity.Roles[2] = f.Identity.Roles[2], f.Identity.Roles[1]
		}},
		{"key alias", func(f *ConstructionIdentityFields) { f.Identity.Roles[24].Key = f.Identity.Roles[0].Key }},
		{"key invalid", func(f *ConstructionIdentityFields) { f.Identity.Roles[0].Key.HandleType = math.MinInt32 }},
		{"key wrong profile", func(f *ConstructionIdentityFields) { f.Identity.Roles[0].Key.Profile = "other" }},
		{"key foreign profile", func(f *ConstructionIdentityFields) {
			key := constructionIdentityKey(data.SQLiteFileIdentityExt4LE, 1, 1)
			f.Identity.Roles[1].Key = &key
		}},
		{"key foreign UUID", func(f *ConstructionIdentityFields) { f.Identity.Roles[1].Key.FilesystemUUID = strings.Repeat("e", 32) }},
		{"key zero UUID", func(f *ConstructionIdentityFields) { f.Identity.Roles[1].Key.FilesystemUUID = strings.Repeat("0", 32) }},
		{"key uppercase handle", func(f *ConstructionIdentityFields) { f.Identity.Roles[1].Key.HandleHex = strings.Repeat("F", 24) }},
		{"key uppercase UUID", func(f *ConstructionIdentityFields) { f.Identity.Roles[1].Key.FilesystemUUID = strings.Repeat("F", 32) }},
		{"key wrong width", func(f *ConstructionIdentityFields) { f.Identity.Roles[1].Key.HandleHex += "00" }},
		{"presence empty", func(f *ConstructionIdentityFields) { f.Identity.Roles[1].Presence = "" }},
		{"presence unknown", func(f *ConstructionIdentityFields) { f.Identity.Roles[1].Presence = "unknown" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { constructionIdentityRejectMutation(t, test.mutate) })
	}
}

func constructionIdentityRejectMutation(t *testing.T, mutate func(*ConstructionIdentityFields)) {
	t.Helper()
	f := constructionIdentityFixture(data.SQLiteFileIdentityXFSLE, 129)
	mutate(&f)
	constructionIdentityRejectFields(t, f)
}

func constructionIdentityRejectFields(t *testing.T, f ConstructionIdentityFields) {
	t.Helper()
	if !errors.Is(f.Validate(), ErrRecord) {
		t.Fatal("invalid fields validated")
	}
	r, err := NewConstructionIdentityRecord(f)
	if !errors.Is(err, ErrRecord) || !reflectConstructionIdentityZero(r) {
		t.Fatalf("constructor returned partial/accepted record: %v", err)
	}
	if raw, err := EncodeConstructionIdentityRecord(r); !errors.Is(err, ErrRecord) || raw != nil {
		t.Fatal("invalid zero record encoded")
	}
	constructionIdentityRejectBytes(t, constructionIdentityJSON(t, f), ErrRecord)
}

func reflectConstructionIdentityZero(r ConstructionIdentityRecord) bool {
	return r.fields.Format == "" && r.fields.Members == nil && r.fields.Identity.Control == nil
}

func constructionIdentityRejectBytes(t *testing.T, raw []byte, want error) {
	t.Helper()
	r, err := DecodeConstructionIdentityRecord(raw)
	if !errors.Is(err, want) || !reflectConstructionIdentityZero(r) {
		t.Fatalf("decode returned partial/accepted record: got %v, want %v", err, want)
	}
}

func TestConstructionIdentityDirectoryRelations(t *testing.T) {
	f := constructionIdentityFixture(data.SQLiteFileIdentityXFSLE, 129)
	for slot := 0; slot < 12; slot++ {
		constructionIdentityRejectDirectory(t, f, slot)
	}
}

func constructionIdentityDirectory(f *ConstructionIdentityFields, slot int) *sqliteprep.Location {
	if slot < 7 {
		return &f.Identity.Ancestors[slot]
	}
	locations := [...]*sqliteprep.Location{&f.Source.Directory, &f.StagedParent, &f.StagedDirectory, &f.InputParent, &f.InputDirectory}
	return locations[slot-7]
}

func constructionIdentityRejectDirectory(t *testing.T, source ConstructionIdentityFields, slot int) {
	t.Helper()
	mutations := []func(*sqliteprep.Location){
		func(l *sqliteprep.Location) { *l = sqliteprep.Location{} },
		func(l *sqliteprep.Location) { l.Device-- },
		func(l *sqliteprep.Location) { l.MountID-- },
		func(l *sqliteprep.Location) { l.UID-- },
		func(l *sqliteprep.Location) { l.GID-- },
		func(l *sqliteprep.Location) { l.Mode = 0755 },
		func(l *sqliteprep.Location) { l.Inode = source.Identity.Control.Inode },
	}
	for _, mutate := range mutations {
		f := copyConstructionIdentityFields(source)
		mutate(constructionIdentityDirectory(&f, slot))
		constructionIdentityRejectFields(t, f)
	}
}

func TestConstructionIdentityRequiredRoles(t *testing.T) {
	for i := 0; i < int(ConstructionIdentityRoleCount); i++ {
		f := constructionIdentityFixture(data.SQLiteFileIdentityXFSLE, 129)
		f.Identity.Roles[i] = ConstructionIdentityRoleKey{Role: ConstructionIdentityRole(i), Presence: ConstructionAbsent}
		constructionIdentityRejectFields(t, f)
	}
}

func TestConstructionIdentityMalformedBytes(t *testing.T) {
	f := constructionIdentityFixture(data.SQLiteFileIdentityXFSLE, 129)
	raw := constructionIdentityBytes(t, constructionIdentityOwned(t, f))
	tests := [][]byte{
		[]byte("null"), []byte("{}"), []byte("[]"), []byte("true"), []byte("{bad"),
		append(bytes.Clone(raw), '\n'), append(bytes.Clone(raw), []byte("{}")...), append([]byte(" "), raw...),
		bytes.Replace(raw, []byte(`"format":`), []byte(`"Format":`), 1),
		bytes.Replace(raw, []byte(`"format":`), []byte(`"unknown":`), 1),
		bytes.Replace(raw, []byte(`"boot_id":`), []byte(`"boot_id":"bad","boot_id":`), 1),
		bytes.Replace(raw, []byte(`"boot_id":`), []byte(`"Boot_ID":"bad","boot_id":`), 1),
		bytes.Replace(raw, []byte(`"inode":`), []byte(`"inode":1,"inode":`), 1),
		bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":0,"foreign":null`), 1),
		bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":0,"Role":0`), 1),
		bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":0.0`), 1),
		bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":-0`), 1),
		bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":256`), 1),
		bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":"0"`), 1),
		bytes.Replace(raw, []byte(`"stage_intent_sequence":32`), []byte(`"stage_intent_sequence":3.2e1`), 1),
		bytes.Replace(raw, []byte(`"boot_id":`), []byte(`"construction_sha256":"","boot_id":`), 1),
		bytes.Replace(raw, []byte(`"format":`), []byte("\"format\":\xff,"), 1),
		bytes.Replace(raw, []byte(`"boot_id":"f`), []byte(`"boot_id":"\u0066`), 1),
	}
	for _, malformed := range tests {
		constructionIdentityRejectBytes(t, malformed, ErrRecord)
	}
	constructionIdentityMalformedArrays(t, raw)
}

func constructionIdentityMalformedArrays(t *testing.T, raw []byte) {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	// Map reordering would itself fail canonical readback. Replace only the
	// selected array in the original canonical bytes to isolate array handling.
	var identity map[string]json.RawMessage
	if err := json.Unmarshal(object["identity"], &identity); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"roles", "ancestors"} {
		constructionIdentityArrayVariants(t, raw, identity[key])
	}
	constructionIdentityArrayVariants(t, raw, object["members"])
}

func constructionIdentityArrayVariants(t *testing.T, raw, array []byte) {
	t.Helper()
	var elements []json.RawMessage
	if err := json.Unmarshal(array, &elements); err != nil {
		t.Fatal(err)
	}
	extra := elements[:len(elements):len(elements)]
	extra = append(extra, elements[0])
	variants := [][]byte{[]byte("null"), []byte("[]"), constructionIdentityJSON(t, extra), constructionIdentityJSON(t, elements[:len(elements)-1])}
	for _, variant := range variants {
		constructionIdentityRejectBytes(t, bytes.Replace(raw, array, variant, 1), ErrRecord)
	}
}

func TestConstructionIdentityExactCap(t *testing.T) {
	if ConstructionIdentityLimit != 12288 {
		t.Fatal("wrong construction-specific cap")
	}
	f := constructionIdentityFixture(data.SQLiteFileIdentityXFSLE, 129)
	raw := constructionIdentityBytes(t, constructionIdentityOwned(t, f))
	atCap := append(bytes.Clone(raw), bytes.Repeat([]byte(" "), ConstructionIdentityLimit-len(raw))...)
	// No valid field-domain record reaches the cap. Padding is noncanonical,
	// so exactly 12288 bytes reaches validation but is not accepted as a record.
	constructionIdentityRejectBytes(t, atCap, ErrRecord)
	constructionIdentityRejectBytes(t, append(atCap, ' '), ErrLimit)
	constructionIdentityRejectBytes(t, bytes.Repeat([]byte{0xff}, ConstructionIdentityLimit+1), ErrLimit)
	constructionIdentityRejectBytes(t, nil, ErrLimit)
	constructionIdentityRejectBytes(t, []byte{}, ErrLimit)
	constructionIdentityRejectBytes(t, []byte(" "), ErrRecord)
}
