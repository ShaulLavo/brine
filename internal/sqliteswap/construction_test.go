package sqliteswap

import (
	"bytes"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
)

func testConstruction() ConstructionRecord {
	l := testLayout()
	stagedParent, inputParent, input := l.StagedParent.Directory, l.StagedParent.Directory, l.StagedParent.Directory
	stagedParent.Inode, inputParent.Inode, input.Inode = 42, 44, 45
	return ConstructionRecord{OperationID: l.OperationID, DatabaseID: l.DatabaseID, StageIntentSHA256: EmptyNamesSHA256, StageIntentSequence: 2, BudgetSHA256: EmptyNamesSHA256, StagedParent: stagedParent, StagedDirectory: l.Candidate.Directory, InputParent: inputParent, InputDirectory: input, Members: []ConstructionMember{{Area: ConstructionInput, Name: "db.sqlite", Device: stagedParent.Device, Inode: 46}, {Area: ConstructionInput, Name: "db.sqlite-shm", Device: stagedParent.Device, Inode: 47}, {Area: ConstructionStaged, Name: "db.sqlite", Device: stagedParent.Device, Inode: l.Candidate.DB.Inode}}}
}
func TestConstructionClosedCanonicalRecord(t *testing.T) {
	r := testConstruction()
	filename := data.DatabaseFilename("db.sqlite")
	raw, err := EncodeConstructionRecord(r, filename)
	if err != nil || len(raw) > 4096 {
		t.Fatal("record", err)
	}
	got, err := DecodeConstructionRecord(raw, filename)
	if err != nil || got.OperationID != r.OperationID {
		t.Fatal(err)
	}
	bad := [][]byte{append([]byte(" "), raw...), bytes.Replace(raw, []byte(`"operation_id":`), []byte(`"alias":"x","operation_id":`), 1), bytes.Replace(raw, []byte(`"stage_intent_sequence":2`), []byte(`"stage_intent_sequence":-1`), 1)}
	for _, wire := range bad {
		if _, err = DecodeConstructionRecord(wire, filename); err == nil {
			t.Fatal("noncanonical or unknown wire accepted")
		}
	}
	r.Members = append(r.Members, r.Members[0])
	if r.Validate(filename) == nil {
		t.Fatal("duplicate member accepted")
	}
}
