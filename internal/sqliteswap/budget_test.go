package sqliteswap

import (
	"encoding/json"
	"math"
	"testing"
)

func budgetFixture(t *testing.T) ResourceBudget {
	t.Helper()
	b, err := NewResourceBudget(ResourceLimits{SourceBytes: 12288, InputDBBytes: 8192, InputWALBytes: 4096, PrivateSHMBytes: 32768, CandidateBytes: 1 << 20, JournalBytes: 1 << 20, ConstructionBytes: 12288 + 32768 + 8192, MemoryBytes: 64 << 20, FreeFloorBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func TestBudgetClosedCountsAndCheckedSums(t *testing.T) {
	b := budgetFixture(t)
	if b.OwnedFiles != 6 || b.CreatedDirectories != 7 || b.PeakOwnedDirectories != 7 || b.OwnedFiles+b.CreatedDirectories != 13 || b.WritableFileBytes != 32768 {
		t.Fatal("wrong reviewed resource bounds", b)
	}
	free, err := b.RequiredFreeBytes()
	if err != nil || free != uint64(b.CandidateBytes+b.JournalBytes+b.ConstructionBytes)+b.FreeFloorBytes {
		t.Fatal(free, err)
	}
	if _, ok := checkedFileSum(math.MaxInt64, 1); ok {
		t.Fatal("signed overflow accepted")
	}
	if _, ok := checkedResourceSum(math.MaxUint64, 1); ok {
		t.Fatal("unsigned overflow accepted")
	}
	if _, ok := checkedFileSum(-1, 1); ok {
		t.Fatal("negative file size accepted")
	}
	if b.WritableFileBytes*3 > b.CandidateBytes+b.JournalBytes+b.PrivateSHMBytes {
		t.Fatal("writable file ceilings exceed reserved space")
	}
}
func TestBudgetRejectsNegativeInconsistentAndUnboundedValues(t *testing.T) {
	b := budgetFixture(t)
	cases := []ResourceBudget{b, b, b, b, b, b, b, b, b}
	cases[0].InputDBBytes = -1
	cases[1].InputWALBytes = -1
	cases[2].CandidateBytes = -1
	cases[3].MemoryBytes = 0
	cases[4].SourceBytes = b.InputDBBytes + b.InputWALBytes + 1
	cases[5].ConstructionBytes = b.SourceBytes + b.PrivateSHMBytes + ConstructionMetadataBytes - 1
	cases[6].WritableFileBytes++
	cases[7].PeakOwnedDirectories = 8
	cases[8].JournalBytes = math.MaxInt64
	for _, candidate := range cases {
		if candidate.Validate() == nil {
			t.Fatal("invalid reviewed budget accepted", candidate)
		}
	}
	raw, _ := json.Marshal(b)
	var decoded ResourceBudget
	if json.Unmarshal(raw, &decoded) != nil || decoded != b {
		t.Fatal("budget wire round trip")
	}
}
func TestColdDirectoryCountsIncludeMissingParents(t *testing.T) {
	paths := []string{"sqlite-changes", "sqlite-changes/op", "sqlite-changes/op/staged", "sqlite-changes/op/staged/db", "sqlite-changes/op/input", "sqlite-changes/op/input/db", "sqlite-changes/op/preserved"}
	seen := map[string]bool{}
	for _, path := range paths {
		seen[path] = true
	}
	b := budgetFixture(t)
	if uint32(len(seen)) != b.CreatedDirectories {
		t.Fatal("cold creation omitted a parent")
	}
	// Input leaf removal precedes the preserved original entering this namespace.
	afterInputRemoval := len(seen) - 1
	afterPreserve := afterInputRemoval + 1
	if uint32(afterPreserve) != b.PeakOwnedDirectories {
		t.Fatal("cold peak omitted the original or retained an input leaf")
	}
}
