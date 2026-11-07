package sqliteswap

import "math"

const MaxResourceBytes = 1 << 40
const ConstructionMetadataBytes int64 = 8192
const MaxConstructionMembers = 5
const MaxOwnedFiles = MaxConstructionMembers + 1

// ResourceLimits are reviewed ceilings, never proof that a host enforces them.
type ResourceLimits struct {
	SourceBytes       int64  `json:"source_bytes"`
	InputDBBytes      int64  `json:"input_db_bytes"`
	InputWALBytes     int64  `json:"input_wal_bytes"`
	PrivateSHMBytes   int64  `json:"private_shm_bytes"`
	CandidateBytes    int64  `json:"candidate_bytes"`
	JournalBytes      int64  `json:"journal_bytes"`
	ConstructionBytes int64  `json:"construction_bytes"`
	MemoryBytes       uint64 `json:"memory_bytes"`
	FreeFloorBytes    uint64 `json:"free_floor_bytes"`
}

type ResourceBudget struct {
	ResourceLimits
	WritableFileBytes    int64  `json:"writable_file_bytes"`
	OwnedFiles           uint32 `json:"owned_files"`
	CreatedDirectories   uint32 `json:"created_directories"`
	PeakOwnedDirectories uint32 `json:"peak_owned_directories"`
}

// Cold paths create seven directories. The existing original directory may
// enter preserved only after the private input leaf is disposed. Peak is seven.
var constructionDirectories = [...]string{"sqlite-changes", "operation", "staged", "staged/database", "input", "input/database", "preserved"}

func NewResourceBudget(limits ResourceLimits) (ResourceBudget, error) {
	b := ResourceBudget{ResourceLimits: limits, WritableFileBytes: min(limits.CandidateBytes, limits.JournalBytes, limits.PrivateSHMBytes), OwnedFiles: MaxOwnedFiles, CreatedDirectories: uint32(len(constructionDirectories)), PeakOwnedDirectories: uint32(len(constructionDirectories))}
	return b, b.Validate()
}
func (b ResourceBudget) Validate() error {
	for _, v := range []int64{b.SourceBytes, b.InputDBBytes, b.PrivateSHMBytes, b.CandidateBytes, b.JournalBytes, b.ConstructionBytes} {
		if v <= 0 || v > MaxResourceBytes {
			return ErrRecord
		}
	}
	if b.MemoryBytes == 0 || b.MemoryBytes > MaxResourceBytes || b.FreeFloorBytes == 0 || b.FreeFloorBytes > MaxResourceBytes || b.InputWALBytes < 0 || b.InputWALBytes > MaxResourceBytes {
		return ErrRecord
	}
	source, ok := checkedFileSum(b.InputDBBytes, b.InputWALBytes)
	if !ok || source < b.SourceBytes {
		return ErrRecord
	}
	construction, ok := checkedFileSum(b.SourceBytes, b.PrivateSHMBytes, ConstructionMetadataBytes)
	if !ok || construction > b.ConstructionBytes {
		return ErrRecord
	}
	if b.WritableFileBytes != min(b.CandidateBytes, b.JournalBytes, b.PrivateSHMBytes) || b.OwnedFiles != MaxOwnedFiles || b.CreatedDirectories != uint32(len(constructionDirectories)) || b.PeakOwnedDirectories != b.CreatedDirectories {
		return ErrRecord
	}
	writable, ok := checkedFileSum(b.WritableFileBytes, b.WritableFileBytes, b.WritableFileBytes)
	allowance, sumOK := checkedFileSum(b.CandidateBytes, b.JournalBytes, b.PrivateSHMBytes)
	if !ok || !sumOK || writable > allowance {
		return ErrRecord
	}
	files, fileOK := checkedFileSum(b.CandidateBytes, b.JournalBytes, b.ConstructionBytes)
	if !fileOK || files < 0 || files > 3*MaxResourceBytes {
		return ErrRecord
	}
	_, ok = checkedResourceSum(uint64(files), b.FreeFloorBytes)
	if !ok {
		return ErrRecord
	}
	return nil
}
func (b ResourceBudget) RequiredFreeBytes() (uint64, error) {
	if b.Validate() != nil {
		return 0, ErrRecord
	}
	files, fileOK := checkedFileSum(b.CandidateBytes, b.JournalBytes, b.ConstructionBytes)
	if !fileOK || files < 0 || files > 3*MaxResourceBytes {
		return 0, ErrRecord
	}
	total, ok := checkedResourceSum(uint64(files), b.FreeFloorBytes)
	if !ok {
		return 0, ErrRecord
	}
	return total, nil
}
func (b ResourceBudget) SHA256() (string, error) {
	if b.Validate() != nil {
		return "", ErrRecord
	}
	return CanonicalSHA256(b)
}
func checkedResourceSum(values ...uint64) (uint64, bool) {
	var total uint64
	for _, v := range values {
		if v > math.MaxUint64-total {
			return 0, false
		}
		total += v
	}
	return total, true
}

func checkedFileSum(values ...int64) (int64, bool) {
	var total int64
	for _, v := range values {
		if v < 0 || v > math.MaxInt64-total {
			return 0, false
		}
		total += v
	}
	return total, true
}
