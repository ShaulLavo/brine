package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

const specRefusalBase = `schema_version = 1
name = "hello"
image = "ghcr.io/team/hello@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
container_port = 3000
domains = ["hello.example.com"]
`

type specRefusalCase struct {
	name, spec, field, reason, problem string
}

func specRefusalCases() []specRefusalCase {
	without := func(field string) string {
		return regexp.MustCompile(`(?m)^`+field+` = .*\n`).ReplaceAllString(specRefusalBase, "")
	}
	replace := func(field, value string) string {
		return regexp.MustCompile(`(?m)^`+field+` = .*$`).ReplaceAllString(specRefusalBase, field+" = "+value)
	}
	return []specRefusalCase{
		{"missing-schema-version", without("schema_version"), "schema_version", "spec.required", "required integer is missing"},
		{"missing-name", without("name"), "name", "spec.required", "required string is missing"},
		{"missing-image", without("image"), "image", "spec.required", "required string is missing"},
		{"missing-container-port", without("container_port"), "container_port", "spec.required", "required integer is missing"},
		{"missing-domains", without("domains"), "domains", "spec.required", "required array of ASCII DNS domain strings is missing"},
		{"domains-not-array", replace("domains", `"hello.example.com"`), "domains", "spec.invalid_type", "expected an array of strings"},
		{"domains-empty", replace("domains", "[]"), "domains", "spec.invalid_domain", "at least one domain is required"},
		{"name-wrong-type", replace("name", "7"), "name", "spec.invalid_type", "expected a string"},
	}
}

func TestOfflinePlanNamesRefusedSpecField(t *testing.T) {
	for _, tt := range specRefusalCases() {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "brine.toml")
			if err := os.WriteFile(path, []byte(tt.spec), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"plan", path, "--offline", "--snapshot", offlineExamples + "fresh-host.json", "--policy", offlineExamples + "policy.toml"}
			checkSpecRefusalHuman(t, tt, args)
			checkSpecRefusalMachine(t, tt, append(args, "--json"))
		})
	}
}

func checkSpecRefusalHuman(t *testing.T, tt specRefusalCase, args []string) {
	t.Helper()
	out, diagnostics, exit := offlineExecute(t, args...)
	want := "error: The app spec is invalid at " + tt.field + ": " + tt.problem + " (" + tt.reason + ").\n"
	if exit != 2 || out != "" || diagnostics != want {
		t.Fatalf("exit %d out %q diagnostics %q, want %q", exit, out, diagnostics, want)
	}
}

func checkSpecRefusalMachine(t *testing.T, tt specRefusalCase, args []string) {
	t.Helper()
	out, _, exit := offlineExecute(t, args...)
	if exit != 2 {
		t.Fatalf("exit %d out %s", exit, out)
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error struct {
			Code    result.Code            `json:"code"`
			Message string                 `json:"message"`
			Details result.SpecDiagnostics `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &envelope); err != nil {
		t.Fatal(err)
	}
	want := result.SpecDiagnostics{Field: tt.field, Reason: tt.reason, Problem: tt.problem}
	if envelope.OK || envelope.Error.Code != result.SpecInvalid || envelope.Error.Details != want {
		t.Fatalf("unexpected envelope %s", out)
	}
	if envelope.Error.Message != result.Failure("brine plan", result.New(result.SpecInvalid, nil)).Error.Message {
		t.Fatalf("spec refusal message is not the fixed table message: %s", out)
	}
}

func TestSpecRefusalKeepsOtherParseFailuresAsInvalidUsage(t *testing.T) {
	if err := specRefusal(os.ErrNotExist); result.Classify(err).Code() != result.InvalidUsage {
		t.Fatalf("non-spec parse failure became %v", err)
	}
	if specRefusal(nil) != nil {
		t.Fatal("nil parse error became a refusal")
	}
}
