package localexec

import "os"

const SQLiteChangeHelperArgument = "__sqlite-change-helper-v1"
const SQLiteChangeHelperInputLimit = 8 << 20

// SQLiteChangeCapabilities contains only the fixed inherited descriptors. Names,
// roots, argv, executable selection and environment are not launcher inputs.
type SQLiteChangeCapabilities struct {
	Input, Output           *os.File
	Candidate, Journal, SHM *os.File
}

type SQLiteChangeProcessResult struct {
	Capture
	Started bool
	Drained bool
}
