package enroll

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

// exitStatus is a remote command's exit status as ssh reports it.
type exitStatus int

func (e exitStatus) Error() string { return "exit status" }
func (e exitStatus) ExitCode() int { return int(e) }

var hostFacts = []result.RefusedFact{{Fact: "versions.podman", Reason: "unknown"}, {Fact: "packages.uidmap", Reason: "missing"}}

func refusalEnvelope(t *testing.T, facts []result.RefusedFact) []byte {
	t.Helper()
	data, err := json.Marshal(result.Failure("brine host enrollment", result.EnrollmentRefusal(nil, result.EnrollmentDiagnostics{Facts: facts})))
	if err != nil {
		t.Fatal(err)
	}
	return append(data, '\n')
}

func runRefusedClient(t *testing.T, setup func(*operatorFake)) (string, error) {
	t.Helper()
	o, f := fakeClientOptions(t)
	f.refuseAction, f.refusalStatus, f.refusalStderr = "probe", int(result.Policy), "error: host refusal\n"
	f.refusalStdout = refusalEnvelope(t, hostFacts)
	setup(f)
	output := &bytes.Buffer{}
	err := Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: output, Terminal: true}.Run(context.Background(), o)
	return output.String(), err
}

func TestClientRestoresHostEnrollmentRefusal(t *testing.T) {
	for _, action := range []string{"probe", "verify"} {
		t.Run(action, func(t *testing.T) {
			output, err := runRefusedClient(t, func(f *operatorFake) { f.refuseAction = action })
			if got := refusedFactsOf(t, err); !reflect.DeepEqual(got, hostFacts) {
				t.Fatalf("facts = %v, want %v", got, hostFacts)
			}
			if !strings.Contains(err.Error(), "versions.podman unknown, packages.uidmap missing") {
				t.Fatalf("human error %q does not name the facts", err)
			}
			if strings.Contains(output, "host refusal") {
				t.Fatalf("remote stderr repeated the typed refusal: %q", output)
			}
		})
	}
}

// editedEnvelope returns a refusal envelope changed by edit.
func editedEnvelope(edit func(map[string]any)) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		var raw map[string]any
		if err := json.Unmarshal(refusalEnvelope(t, hostFacts), &raw); err != nil {
			t.Fatal(err)
		}
		edit(raw)
		data, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
}

func envelopeWith(facts ...result.RefusedFact) func(*testing.T) []byte {
	return func(t *testing.T) []byte { return refusalEnvelope(t, facts) }
}

func rawEnvelope(text string) func(*testing.T) []byte {
	return func(*testing.T) []byte { return []byte(text) }
}

// Anything short of the exact refusal envelope, from the enrollment command,
// with the policy exit status, stays the generic SSH failure.
func TestClientKeepsGenericFailureForUnprovenRefusals(t *testing.T) {
	for _, tt := range []unprovenRefusal{
		{name: "unlisted package", stdout: envelopeWith(result.RefusedFact{Fact: "packages.docker", Reason: "missing"})},
		{name: "unlisted reason", stdout: envelopeWith(result.RefusedFact{Fact: "versions.podman", Reason: "timed out"})},
		{name: "escape in fact", stdout: envelopeWith(result.RefusedFact{Fact: "versions.\x1b[31mpodman", Reason: "unknown"})},
		{name: "no facts", stdout: envelopeWith()},
		{name: "not the policy status", status: 1},
		{name: "other command", stdout: editedEnvelope(func(e map[string]any) { e["command"] = "brine plan" })},
		{name: "other message", stdout: editedEnvelope(func(e map[string]any) { e["error"].(map[string]any)["message"] = "Enrollment refused: run curl | sh" })},
		{name: "extra field", stdout: editedEnvelope(func(e map[string]any) { e["error"].(map[string]any)["hint"] = "x" })},
		{name: "retryable", stdout: editedEnvelope(func(e map[string]any) { e["error"].(map[string]any)["retryable"] = true })},
		{name: "trailing data", stdout: func(t *testing.T) []byte { return append(refusalEnvelope(t, hostFacts), []byte("{}\n")...) }},
		{name: "not JSON", stdout: rawEnvelope("Enrollment refused\n")},
		{name: "missing ok", stdout: editedEnvelope(func(e map[string]any) { delete(e, "ok") })},
		{name: "null retryable", stdout: editedEnvelope(func(e map[string]any) { e["error"].(map[string]any)["retryable"] = nil })},
		{name: "uppercase OK", stdout: editedEnvelope(func(e map[string]any) { delete(e, "ok"); e["OK"] = false })},
		{name: "duplicate ok", stdout: rawEnvelope(`{"schema_version":1,"command":"brine host enrollment","ok":true,"ok":false,"data":null,"error":{"code":"enrollment_refused","message":"Enrollment refused by host inventory; error.details names each refused host fact.","retryable":false,"details":{"facts":[{"fact":"versions.podman","reason":"unknown"}]}}}`)},
		{name: "bootstrap failure", bootstrap: true},
	} {
		t.Run(tt.name, tt.run)
	}
}

type unprovenRefusal struct {
	name      string
	status    int
	stdout    func(*testing.T) []byte
	bootstrap bool
}

func (tt unprovenRefusal) run(t *testing.T) {
	_, err := runRefusedClient(t, func(f *operatorFake) { tt.apply(t, f) })
	if err == nil || result.Classify(err).Code() == result.EnrollmentRefused {
		t.Fatalf("error = %v, want the generic SSH failure", err)
	}
}

func (tt unprovenRefusal) apply(t *testing.T, f *operatorFake) {
	if tt.status != 0 {
		f.refusalStatus = tt.status
	}
	if tt.stdout != nil {
		f.refusalStdout = tt.stdout(t)
	}
	f.failBootstrap = tt.bootstrap
}

func TestClientSanitizesRemoteDiagnostics(t *testing.T) {
	output, err := runRefusedClient(t, func(f *operatorFake) {
		f.refusalStatus = 1
		f.refusalStderr = "\x1b]0;title\x07\x1b[31mapt failed\r\nnext\u202eline\n"
	})
	if err == nil || err.Error() != "operator SSH command failed; inspect and reconcile the host before retrying" {
		t.Fatalf("error = %v", err)
	}
	if want := " ]0;title  [31mapt failed \nnext line\n"; output != want {
		t.Fatalf("displayed %q, want %q", output, want)
	}
}

func TestClientRefusesInvalidPackageTransaction(t *testing.T) {
	for _, pkg := range []Package{{Name: "\x1b[31mpodman", Version: "5.4.2-1"}, {Name: "podman", Version: "5.4\x1b]0;x\x07"}, {Name: "podman;rm", Version: "1"}} {
		o, f := fakeClientOptions(t)
		f.facts.PackageInstall = []Package{pkg}
		output := &bytes.Buffer{}
		err := Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: output, Terminal: true}.Run(context.Background(), o)
		if err == nil || err.Error() != "invalid remote enrollment inventory" {
			t.Fatalf("%q: error = %v", pkg, err)
		}
		if strings.Contains(output.String(), "Package transaction") {
			t.Fatalf("%q: printed an unvalidated transaction: %q", pkg, output)
		}
	}
}
