package result

import (
	"regexp"
	"slices"
	"strconv"
)

// RestoreTestFailed reports an isolated restore test that did not pass. Its
// details name the failed check; the restore never touched live data.
const RestoreTestFailed Code = "restore_test_failed"

// Restore test checks, in the order the engine runs them.
const (
	RestoreCheckSource       = "source"
	RestoreCheckCredentials  = "credentials"
	RestoreCheckRestorePoint = "restore_point"
	RestoreCheckWorkspace    = "workspace"
	RestoreCheckIntegrity    = "integrity"
	RestoreCheckForeignKeys  = "foreign_keys"
	RestoreCheckSchema       = "schema"
	RestoreCheckInvariant    = "invariant"
	RestoreCheckTimeout      = "timeout"
	RestoreCheckInternal     = "internal"
)

var restoreChecks = []string{RestoreCheckSource, RestoreCheckCredentials, RestoreCheckRestorePoint, RestoreCheckWorkspace, RestoreCheckIntegrity, RestoreCheckForeignKeys, RestoreCheckSchema, RestoreCheckInvariant, RestoreCheckTimeout, RestoreCheckInternal}

// RestoreTestDiagnostics names the failed check of an isolated restore test.
// Every value is a fixed engine reason, an identifier or marker the app spec
// declared, or a row count. Row values and credentials have no field here.
type RestoreTestDiagnostics struct {
	Check     string             `json:"check"`
	Reason    string             `json:"reason"`
	Invariant *InvariantMismatch `json:"invariant,omitempty"`
	Schema    *SchemaMismatch    `json:"schema,omitempty"`
}

// InvariantMismatch compares a declared invariant with the restored copy. For
// row_count both counts are rows; for non_null and integer_range they are the
// rows that violate it, so Expected is 0.
type InvariantMismatch struct {
	Kind     string `json:"kind"`
	Table    string `json:"table"`
	Column   string `json:"column,omitempty"`
	Expected int64  `json:"expected"`
	Actual   int64  `json:"actual"`
}

// SchemaMismatch names the marker the release accepts and the one restored.
type SchemaMismatch struct {
	Expected string `json:"expected_marker"`
	Observed string `json:"observed_marker"`
}

var (
	restoreReason     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	restoreIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,127}$`)
	restoreMarker     = regexp.MustCompile(`^(?:[A-Za-z0-9][A-Za-z0-9_.-]{0,127}|sha256:[a-f0-9]{12})$`)
)

// Valid reports whether every field holds one of the bounded value kinds above.
func (d RestoreTestDiagnostics) Valid() bool {
	if !slices.Contains(restoreChecks, d.Check) || !restoreReason.MatchString(d.Reason) {
		return false
	}
	if d.Invariant != nil && (d.Check != RestoreCheckInvariant || !d.Invariant.valid()) {
		return false
	}
	if s := d.Schema; s != nil && (d.Check != RestoreCheckSchema || !restoreMarker.MatchString(s.Expected) || !restoreMarker.MatchString(s.Observed)) {
		return false
	}
	return true
}

func (m InvariantMismatch) valid() bool {
	if !restoreIdentifier.MatchString(m.Table) || m.Expected < 0 || m.Actual < 0 || m.Expected == m.Actual {
		return false
	}
	if m.Kind == "row_count" {
		return m.Column == ""
	}
	return (m.Kind == "non_null" || m.Kind == "integer_range") && m.Expected == 0 && restoreIdentifier.MatchString(m.Column)
}

// RestoreTestError reports a failed check. Invalid diagnostics are dropped
// rather than rendered, so a caller bug cannot leak an unbounded value.
func RestoreTestError(cause error, diagnostics RestoreTestDiagnostics) *Error {
	e := New(RestoreTestFailed, cause)
	if diagnostics.Valid() {
		e.restore = &diagnostics
	}
	return e
}

func (d RestoreTestDiagnostics) message() string {
	text := "The restore test failed its " + d.Check + " check (" + d.Reason + ")"
	if m := d.Invariant; m != nil {
		target := m.Table
		if m.Column != "" {
			target += "." + m.Column
		}
		text += ": " + m.Kind + " on " + target + " expected " + strconv.FormatInt(m.Expected, 10) + ", found " + strconv.FormatInt(m.Actual, 10)
	}
	if s := d.Schema; s != nil {
		text += ": expected marker " + s.Expected + ", found " + s.Observed
	}
	return text + "."
}
