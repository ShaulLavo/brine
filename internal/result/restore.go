package result

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ShaulLavo/brine/internal/strictjson"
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

// SchemaMismatch names the markers the test accepts and the one restored. A
// restore point accepts its recorded marker; the latest backup accepts every
// marker the release declares compatible.
type SchemaMismatch struct {
	Accepted []string `json:"accepted_markers"`
	Observed string   `json:"observed_marker"`
}

const maxAcceptedMarkers = 128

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
	if d.Schema != nil && (d.Check != RestoreCheckSchema || !d.Schema.valid()) {
		return false
	}
	return true
}

func (m SchemaMismatch) valid() bool {
	if len(m.Accepted) == 0 || len(m.Accepted) > maxAcceptedMarkers || !restoreMarker.MatchString(m.Observed) || slices.Contains(m.Accepted, m.Observed) {
		return false
	}
	for i, marker := range m.Accepted {
		if !restoreMarker.MatchString(marker) || slices.Contains(m.Accepted[:i], marker) {
			return false
		}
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

// RestoreTestError reports a failed check. An invalid comparison is dropped
// and the check and reason kept; invalid diagnostics are dropped entirely, so a
// caller bug cannot leak an unbounded value.
func RestoreTestError(cause error, diagnostics RestoreTestDiagnostics) *Error {
	e := New(RestoreTestFailed, cause)
	if !diagnostics.Valid() {
		diagnostics.Invariant, diagnostics.Schema = nil, nil
	}
	if diagnostics.Valid() {
		e.restore = &diagnostics
	}
	return e
}

// UnmarshalJSON decodes diagnostics exactly: every level refuses unknown,
// duplicate or wrong-case keys, required fields must be present, and the
// decoded value must be valid.
func (d *RestoreTestDiagnostics) UnmarshalJSON(raw []byte) error {
	fields, err := strictjson.OptionalObject(raw, []string{"check", "reason"}, []string{"invariant", "schema"})
	if err != nil {
		return err
	}
	var decoded RestoreTestDiagnostics
	if decoded.Check, err = strictjson.Value[string](fields["check"]); err != nil {
		return err
	}
	if decoded.Reason, err = strictjson.Value[string](fields["reason"]); err != nil {
		return err
	}
	if raw, ok := fields["invariant"]; ok {
		if decoded.Invariant, err = decodeInvariant(raw); err != nil {
			return err
		}
	}
	if raw, ok := fields["schema"]; ok {
		if decoded.Schema, err = decodeSchema(raw); err != nil {
			return err
		}
	}
	if !decoded.Valid() {
		return strictjson.ErrObject
	}
	*d = decoded
	return nil
}

func decodeInvariant(raw json.RawMessage) (*InvariantMismatch, error) {
	fields, err := strictjson.OptionalObject(raw, []string{"kind", "table", "expected", "actual"}, []string{"column"})
	if err != nil {
		return nil, err
	}
	var m InvariantMismatch
	if m.Kind, err = strictjson.Value[string](fields["kind"]); err != nil {
		return nil, err
	}
	if m.Table, err = strictjson.Value[string](fields["table"]); err != nil {
		return nil, err
	}
	if m.Expected, err = strictjson.Value[int64](fields["expected"]); err != nil {
		return nil, err
	}
	if m.Actual, err = strictjson.Value[int64](fields["actual"]); err != nil {
		return nil, err
	}
	if column, ok := fields["column"]; ok {
		if m.Column, err = strictjson.Value[string](column); err != nil {
			return nil, err
		}
	}
	return &m, nil
}

func decodeSchema(raw json.RawMessage) (*SchemaMismatch, error) {
	fields, err := strictjson.Object(raw, "accepted_markers", "observed_marker")
	if err != nil {
		return nil, err
	}
	var m SchemaMismatch
	if m.Accepted, err = strictjson.Value[[]string](fields["accepted_markers"]); err != nil {
		return nil, err
	}
	if m.Observed, err = strictjson.Value[string](fields["observed_marker"]); err != nil {
		return nil, err
	}
	return &m, nil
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
		text += ": accepted markers " + strings.Join(s.Accepted, ", ") + ", found " + s.Observed
	}
	return text + "."
}
