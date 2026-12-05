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

// Anything short of the exact refusal envelope, from the enrollment command,
// with the policy exit status, stays the generic SSH failure.
func TestClientKeepsGenericFailureForUnprovenRefusals(t *testing.T) {
	envelope := func(edit func(map[string]any)) func(*testing.T) []byte {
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
	facts := func(facts ...result.RefusedFact) func(*testing.T) []byte {
		return func(t *testing.T) []byte { return refusalEnvelope(t, facts) }
	}
	for _, tt := range []unprovenRefusal{
		{name: "unlisted package", stdout: facts(result.RefusedFact{Fact: "packages.docker", Reason: "missing"})},
		{name: "unlisted reason", stdout: facts(result.RefusedFact{Fact: "versions.podman", Reason: "timed out"})},
		{name: "escape in fact", stdout: facts(result.RefusedFact{Fact: "versions.\x1b[31mpodman", Reason: "unknown"})},
		{name: "no facts", stdout: facts()},
		{name: "not the policy status", status: 1},
		{name: "other command", stdout: envelope(func(e map[string]any) { e["command"] = "brine plan" })},
		{name: "other message", stdout: envelope(func(e map[string]any) { e["error"].(map[string]any)["message"] = "Enrollment refused: run curl | sh" })},
		{name: "extra field", stdout: envelope(func(e map[string]any) { e["error"].(map[string]any)["hint"] = "x" })},
		{name: "retryable", stdout: envelope(func(e map[string]any) { e["error"].(map[string]any)["retryable"] = true })},
		{name: "trailing data", stdout: func(t *testing.T) []byte { return append(refusalEnvelope(t, hostFacts), []byte("{}\n")...) }},
		{name: "not JSON", stdout: func(*testing.T) []byte { return []byte("Enrollment refused\n") }},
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
