package ops

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

func TestFailedRestoreTestKeepsItsDiagnostics(t *testing.T) {
	diagnostics := result.RestoreTestDiagnostics{Check: result.RestoreCheckInvariant, Reason: "invariant_failed", Invariant: &result.InvariantMismatch{Kind: "row_count", Table: "notes", Expected: 4, Actual: 3}}
	failed := Operation{ID: "op1", Kind: RestoreTest, App: "notes", SecretRef: "input1", State: Failed}
	outcome := FailedTaskOutcome(RestoreTest, result.RestoreTestError(errors.New("cause"), diagnostics))
	raw, err := json.Marshal(outcome)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"error":"restore_test_failed","details":{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","table":"notes","expected":4,"actual":3}}}` {
		t.Fatalf("outcome %s", raw)
	}
	decoded, err := DecodeTaskOutcome(failed, raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Classify(decoded.Err()); got.Code() != result.RestoreTestFailed || *got.Details().(*result.RestoreTestDiagnostics).Invariant != *diagnostics.Invariant {
		t.Fatalf("rebuilt error %v %+v", got, got.Details())
	}
	refused := map[string]Operation{
		`{"error":"policy_refused","details":{"check":"timeout","reason":"deadline"}}`:                                                                                                    failed,
		`{"error":"restore_test_failed","details":{"check":"timeout","reason":"Late"}}`:                                                                                                   failed,
		`{"error":"restore_test_failed","details":{"check":"timeout","reason":"deadline"},"extra":1}`:                                                                                     failed,
		`{"error":"restore_test_failed","details":{"check":"timeout","Reason":"deadline"}}`:                                                                                               failed,
		`{"error":"restore_test_failed","details":{"check":"timeout","check":"source","reason":"deadline"}}`:                                                                              failed,
		`{"error":"restore_test_failed","details":{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","table":"notes","actual":3}}}`:                         failed,
		`{"error":"restore_test_failed","details":{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","table":"notes","expected":4,"actual":3,"Kind":"x"}}}`: failed,
		`{"error":"restore_test_failed","details":{"check":"timeout","reason":"deadline"}}`:                                                                                               {ID: "op1", Kind: SQLitePrepare, App: "notes", SecretRef: "input1", State: Failed},
	}
	for raw, op := range refused {
		if _, err := DecodeTaskOutcome(op, []byte(raw)); err == nil {
			t.Errorf("accepted %s for %s", raw, op.Kind)
		}
	}
	if outcome := FailedTaskOutcome(SQLitePrepare, result.RestoreTestError(nil, diagnostics)); outcome.Details != nil {
		t.Fatal("another task kind recorded restore diagnostics")
	}
}
