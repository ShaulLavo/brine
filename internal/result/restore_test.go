package result

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRestoreTestDiagnosticsStayBounded(t *testing.T) {
	invariant := func(m InvariantMismatch) RestoreTestDiagnostics {
		return RestoreTestDiagnostics{Check: RestoreCheckInvariant, Reason: "invariant_failed", Invariant: &m}
	}
	refused := []RestoreTestDiagnostics{
		{Check: "anything", Reason: "deadline"},
		{Check: RestoreCheckTimeout, Reason: "Deadline exceeded"},
		{Check: RestoreCheckTimeout, Reason: strings.Repeat("a", 65)},
		invariant(InvariantMismatch{Kind: "row_count", Table: "notes; DROP", Expected: 1, Actual: 2}),
		invariant(InvariantMismatch{Kind: "row_count", Table: "notes", Column: "body", Expected: 1, Actual: 2}),
		invariant(InvariantMismatch{Kind: "row_count", Table: "notes", Expected: 2, Actual: 2}),
		invariant(InvariantMismatch{Kind: "non_null", Table: "notes", Column: "body", Expected: 1, Actual: 2}),
		invariant(InvariantMismatch{Kind: "custom", Table: "notes", Column: "body", Expected: 0, Actual: 2}),
		{Check: RestoreCheckSource, Reason: "invariant_failed", Invariant: &InvariantMismatch{Kind: "row_count", Table: "notes", Expected: 1, Actual: 2}},
		{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Accepted: []string{"v1"}, Observed: "v 2"}},
		{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Accepted: []string{""}, Observed: "v2"}},
		{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Observed: "v2"}},
		{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Accepted: []string{"v1", "v1"}, Observed: "v2"}},
		{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Accepted: []string{"v1", "v2"}, Observed: "v2"}},
		{Check: RestoreCheckIntegrity, Reason: "schema_mismatch", Schema: &SchemaMismatch{Accepted: []string{"v1"}, Observed: "v2"}},
	}
	for _, d := range refused {
		if d.Valid() {
			t.Errorf("accepted %+v", d)
		}
		got, _ := RestoreTestError(nil, d).Details().(*RestoreTestDiagnostics)
		if got != nil && (got.Invariant != nil || got.Schema != nil || !got.Valid()) {
			t.Errorf("rendered invalid details %+v", got)
		}
	}
	accepted := []RestoreTestDiagnostics{
		{Check: RestoreCheckRestorePoint, Reason: "ltx_plan_failed"},
		invariant(InvariantMismatch{Kind: "non_null", Table: "notes", Column: "body", Expected: 0, Actual: 2}),
		{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Accepted: []string{"notes-v2", "brine-empty-v1"}, Observed: "sha256:0123456789ab"}},
	}
	for _, d := range accepted {
		if !d.Valid() {
			t.Errorf("refused %+v", d)
		}
	}
}

func TestRestoreTestErrorText(t *testing.T) {
	cases := map[string]RestoreTestDiagnostics{
		"The restore test failed its restore_point check (ltx_plan_failed).":                                               {Check: RestoreCheckRestorePoint, Reason: "ltx_plan_failed"},
		"The restore test failed its invariant check (invariant_failed): non_null on notes.body expected 0, found 2.":      {Check: RestoreCheckInvariant, Reason: "invariant_failed", Invariant: &InvariantMismatch{Kind: "non_null", Table: "notes", Column: "body", Actual: 2}},
		"The restore test failed its schema check (schema_mismatch): accepted markers notes-v2, notes-v3, found notes-v1.": {Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Accepted: []string{"notes-v2", "notes-v3"}, Observed: "notes-v1"}},
	}
	for want, d := range cases {
		if got := RestoreTestError(nil, d).Error(); got != want {
			t.Errorf("text = %q, want %q", got, want)
		}
	}
	if got := RestoreTestError(nil, RestoreTestDiagnostics{}).Error(); got != descriptions[RestoreTestFailed].message {
		t.Errorf("invalid diagnostics text = %q", got)
	}
}

// A comparison that fails validation is dropped, but the check and reason
// still reach the caller.
func TestInvalidComparisonKeepsTheCheck(t *testing.T) {
	d := RestoreTestDiagnostics{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Accepted: []string{""}, Observed: "v2"}}
	got, ok := RestoreTestError(nil, d).Details().(*RestoreTestDiagnostics)
	if !ok || *got != (RestoreTestDiagnostics{Check: RestoreCheckSchema, Reason: "schema_mismatch"}) {
		t.Fatalf("details = %+v", got)
	}
}

func TestRestoreTestDiagnosticsDecodeExactly(t *testing.T) {
	accepted := []string{
		`{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"non_null","table":"notes","column":"body","expected":0,"actual":2}}`,
		`{"check":"schema","reason":"schema_mismatch","schema":{"accepted_markers":["v2","v3"],"observed_marker":"v1"}}`,
		`{"check":"restore_point","reason":"ltx_plan_failed"}`,
	}
	for _, raw := range accepted {
		var d RestoreTestDiagnostics
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Errorf("refused %s: %v", raw, err)
		}
	}
	refused := []string{
		`{"check":"restore_point","reason":"ltx_plan_failed","check":"timeout"}`,
		`{"Check":"restore_point","reason":"ltx_plan_failed"}`,
		`{"check":"restore_point"}`,
		`{"check":"restore_point","reason":"ltx_plan_failed","extra":1}`,
		`{"check":"restore_point","reason":null}`,
		`{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","table":"notes","actual":2}}`,
		`{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","Table":"notes","expected":1,"actual":2}}`,
		`{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","table":"notes","expected":1,"actual":2,"rows":[]}}`,
		`{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","table":"notes","table":"x","expected":1,"actual":2}}`,
		`{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","table":"notes","expected":1.5,"actual":2}}`,
		`{"check":"schema","reason":"schema_mismatch","schema":{"accepted_markers":["v2"]}}`,
		`{"check":"schema","reason":"schema_mismatch","schema":{"accepted_markers":["v2"],"Observed_marker":"v1"}}`,
		`{"check":"schema","reason":"schema_mismatch","schema":{"accepted_markers":[null],"observed_marker":"v1"}}`,
		`{"check":"schema","reason":"schema_mismatch","schema":{"expected_marker":"v2","observed_marker":"v1"}}`,
	}
	for _, raw := range refused {
		var d RestoreTestDiagnostics
		if err := json.Unmarshal([]byte(raw), &d); err == nil {
			t.Errorf("accepted %s as %+v", raw, d)
		}
	}
}
