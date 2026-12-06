package result

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestExitCategories(t *testing.T) {
	for _, tt := range []struct {
		code     Code
		category Category
		exit     int
	}{
		{InternalError, Operational, 1}, {InvalidUsage, Validation, 2}, {DependencyMissing, Dependency, 3},
		{PolicyRefused, Policy, 4}, {Conflict, StateConflict, 5}, {RecoveryRequired, Recovery, 6}, {Interrupted, Interruption, 130}, {TUIInteractive, Validation, 2}, {TUITerminalRequired, Validation, 2}, {InputRequired, Validation, 2},
	} {
		t.Run(string(tt.code), func(t *testing.T) {
			cause := errors.New("unsafe subprocess output")
			err := New(tt.code, cause)
			if err.Category() != tt.category || ExitCode(fmt.Errorf("wrapped: %w", err)) != tt.exit {
				t.Fatalf("wrong category/exit for %s", tt.code)
			}
			if !errors.Is(err, cause) {
				t.Fatal("lost cause")
			}
			if err.Error() == cause.Error() {
				t.Fatal("unsafe message")
			}
		})
	}
	if ExitCode(nil) != 0 || ExitCode(errors.New("unknown")) != 1 || ExitCode(fmt.Errorf("wrapped: %w", context.Canceled)) != 130 {
		t.Fatal("fallback mapping")
	}
	if ExitCode(New(InternalError, context.Canceled)) != 130 {
		t.Fatal("cancellation must override classification")
	}
}

func TestZeroAndUnknownErrorsAreOperational(t *testing.T) {
	for _, err := range []*Error{{}, New(Code("unknown"), nil)} {
		if ExitCode(err) != 1 || err.Code() != InternalError {
			t.Fatalf("invalid error = %+v", err)
		}
	}
}

func TestDocumentedErrorCodes(t *testing.T) {
	contract, err := os.ReadFile("../../docs/CONTRACTS.md")
	if err != nil {
		t.Fatal(err)
	}
	for code, d := range descriptions {
		row := fmt.Sprintf("| `%s` | %d | %t | %s |", code, d.category, d.retryable, d.message)
		if !strings.Contains(string(contract), row) {
			t.Fatalf("contract missing exact row %q", row)
		}
		response := Failure("brine", New(code, errors.New("synthetic-secret")))
		if response.OK || response.Data != nil || response.Error.Code != code || response.Error.Message != d.message || response.Error.Retryable != d.retryable {
			t.Fatalf("error envelope = %+v", response)
		}
	}
	if !strings.Contains(string(contract), "| `schema_version` | integer | Always `"+strconv.Itoa(SchemaVersion)+"` for this contract. |") {
		t.Fatal("schema version drift")
	}
}

func TestFailureDetailsMatchErrorKind(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"plain", New(InvalidUsage, nil), `{"code":"invalid_usage","message":"Invalid command or arguments. Use --help for usage.","retryable":false}`},
		{"spec", SpecError(nil, SpecDiagnostics{Field: "domains", Reason: "spec.required", Problem: "required array of ASCII DNS domain strings is missing"}), `{"code":"spec_invalid","message":"The app spec is invalid; error.details names the field and the problem.","retryable":false,"details":{"field":"domains","reason":"spec.required","problem":"required array of ASCII DNS domain strings is missing"}}`},
		{"restore", RestoreTestError(nil, RestoreTestDiagnostics{Check: RestoreCheckInvariant, Reason: "invariant_failed", Invariant: &InvariantMismatch{Kind: "row_count", Table: "notes", Expected: 4, Actual: 3}}), `{"code":"restore_test_failed","message":"The isolated restore test failed; error.details names the check and its reason.","retryable":false,"details":{"check":"invariant","reason":"invariant_failed","invariant":{"kind":"row_count","table":"notes","expected":4,"actual":3}}}`},
		{"transport", TransportError(nil, TransportDiagnostics{Operation: "plan", Reason: "output_limit"}), `{"code":"transport_failure","message":"The SSH transport failed; reconcile before retrying any mutation.","retryable":false,"details":{"operation":"plan","reason":"output_limit"}}`},
		{"enrollment", EnrollmentRefusal(nil, EnrollmentDiagnostics{Facts: []RefusedFact{{Fact: "versions.podman", Reason: "unknown"}}}), `{"code":"enrollment_refused","message":"Enrollment refused by host inventory; error.details names each refused host fact.","retryable":false,"details":{"facts":[{"fact":"versions.podman","reason":"unknown"}]}}`},
	}
	for _, tt := range tests {
		raw, err := json.Marshal(Failure("brine plan", tt.err).Error)
		if err != nil || string(raw) != tt.want {
			t.Fatalf("%s: got %s %v", tt.name, raw, err)
		}
	}
	if got := SpecError(nil, SpecDiagnostics{Field: "name", Reason: "spec.invalid_type", Problem: "expected a string"}).Error(); got != "The app spec is invalid at name: expected a string (spec.invalid_type)." {
		t.Fatalf("human spec error %q", got)
	}
	refusal := EnrollmentRefusal(nil, EnrollmentDiagnostics{Facts: []RefusedFact{{Fact: "versions.podman", Reason: "unknown"}, {Fact: "packages.uidmap", Reason: "missing"}}})
	if got := refusal.Error(); got != "Enrollment refused by host inventory: versions.podman unknown, packages.uidmap missing." {
		t.Fatalf("human enrollment error %q", got)
	}
}

func TestVersionDetailLinesEscapeControlCharacters(t *testing.T) {
	client := "0.1.78+1111111111111111111111111111111111111111"
	host := "0.1.77\x1b[31m\nfake\r\u202eline\x7f"
	cmd := "brine upgrade --target vps --admin root@vps.example"
	err := VersionMismatch(VersionDiagnostics{
		ClientSource: &client,
		HostSource:   &host,
		HostVersion:  "0.1.77",
		Command:      cmd,
	})
	lines := err.DetailLines()
	want := []string{
		"client source: " + client,
		"host source: " + strconv.QuoteToASCII(host),
		"run: " + cmd,
	}
	if len(lines) != len(want) || lines[0] != want[0] || lines[1] != want[1] || lines[2] != want[2] {
		t.Fatalf("DetailLines = %q, want %q", lines, want)
	}
	if strings.ContainsAny(lines[1], "\x1b\n\r\x7f") {
		t.Fatalf("escaped line retained raw control bytes: %q", lines[1])
	}
	if got := escapeDisplay("bad\xffutf8"); got != `"bad\xffutf8"` {
		t.Fatalf("escapeDisplay invalid UTF-8 = %q", got)
	}
	raw, marshalErr := json.Marshal(Failure("brine deploy", err).Error)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	var decoded struct {
		Details VersionDiagnostics `json:"details"`
	}
	if unmarshalErr := json.Unmarshal(raw, &decoded); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if decoded.Details.HostSource == nil || *decoded.Details.HostSource != host || decoded.Details.Command != cmd {
		t.Fatalf("JSON details altered: %+v", decoded.Details)
	}
}

func TestUpgradeDetailLinesIncludeReasonWhenSet(t *testing.T) {
	err := UpgradeError(UpgradeRefused, nil, UpgradeDiagnostics{
		Step:     "stage",
		Reason:   "same_version_source_mismatch",
		Commands: []string{"brine upgrade --admin root@box --host-binary PATH --target box"},
	})
	lines := err.DetailLines()
	want := []string{
		"step: stage",
		"reason: same_version_source_mismatch",
		"run: brine upgrade --admin root@box --host-binary PATH --target box",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("DetailLines = %q, want %q", lines, want)
	}
	raw, marshalErr := json.Marshal(Failure("brine upgrade", err).Error)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if !strings.Contains(string(raw), `"reason":"same_version_source_mismatch"`) {
		t.Fatalf("JSON missing reason: %s", raw)
	}
	plain := UpgradeError(UpgradeRefused, nil, UpgradeDiagnostics{Step: "stage"})
	if strings.Join(plain.DetailLines(), "\n") != "step: stage" {
		t.Fatalf("plain DetailLines = %q", plain.DetailLines())
	}
}
