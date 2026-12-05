package result

import (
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
		{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Expected: "v1", Observed: "v 2"}},
		{Check: RestoreCheckIntegrity, Reason: "schema_mismatch", Schema: &SchemaMismatch{Expected: "v1", Observed: "v2"}},
	}
	for _, d := range refused {
		if d.Valid() {
			t.Errorf("accepted %+v", d)
		}
		if got := RestoreTestError(nil, d).Details(); got != nil {
			t.Errorf("rendered invalid details %+v", got)
		}
	}
	accepted := []RestoreTestDiagnostics{
		{Check: RestoreCheckRestorePoint, Reason: "ltx_plan_failed"},
		invariant(InvariantMismatch{Kind: "non_null", Table: "notes", Column: "body", Expected: 0, Actual: 2}),
		{Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Expected: "notes-v2", Observed: "sha256:0123456789ab"}},
	}
	for _, d := range accepted {
		if !d.Valid() {
			t.Errorf("refused %+v", d)
		}
	}
}

func TestRestoreTestErrorText(t *testing.T) {
	cases := map[string]RestoreTestDiagnostics{
		"The restore test failed its restore_point check (ltx_plan_failed).":                                          {Check: RestoreCheckRestorePoint, Reason: "ltx_plan_failed"},
		"The restore test failed its invariant check (invariant_failed): non_null on notes.body expected 0, found 2.": {Check: RestoreCheckInvariant, Reason: "invariant_failed", Invariant: &InvariantMismatch{Kind: "non_null", Table: "notes", Column: "body", Actual: 2}},
		"The restore test failed its schema check (schema_mismatch): expected marker notes-v2, found notes-v1.":       {Check: RestoreCheckSchema, Reason: "schema_mismatch", Schema: &SchemaMismatch{Expected: "notes-v2", Observed: "notes-v1"}},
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
