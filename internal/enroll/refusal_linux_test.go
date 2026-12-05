package enroll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

func TestClientRestoresHostEnrollmentRefusal(t *testing.T) {
	facts := []result.RefusedFact{{Fact: "versions.podman", Reason: "unknown"}, {Fact: "packages.uidmap", Reason: "missing"}}
	envelope, err := json.Marshal(result.Failure("brine host enrollment", result.EnrollmentRefusal(nil, result.EnrollmentDiagnostics{Facts: facts})))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"probe", "verify"} {
		t.Run(action, func(t *testing.T) {
			o, f := fakeClientOptions(t)
			f.refuseAction, f.refusalStdout = action, envelope
			output := &bytes.Buffer{}
			err := Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: output, Terminal: true}.Run(context.Background(), o)
			var refused *result.Error
			if !errors.As(err, &refused) || refused.Code() != result.EnrollmentRefused {
				t.Fatalf("error = %v, want enrollment_refused", err)
			}
			details, ok := refused.Details().(*result.EnrollmentDiagnostics)
			if !ok || !reflect.DeepEqual(details.Facts, facts) {
				t.Fatalf("details = %#v", refused.Details())
			}
			if !strings.Contains(err.Error(), "versions.podman unknown, packages.uidmap missing") {
				t.Fatalf("human error %q does not name the facts", err)
			}
			if strings.Contains(output.String(), "host refusal") {
				t.Fatalf("remote stderr repeated the typed refusal: %q", output)
			}
		})
	}
}

func TestClientKeepsGenericFailureForUntrustedRefusalText(t *testing.T) {
	for name, fact := range map[string]result.RefusedFact{
		"escape in fact": {Fact: "versions.\x1b[31mpodman", Reason: "unknown"},
		"unknown reason": {Fact: "versions.podman", Reason: "timed out"},
	} {
		t.Run(name, func(t *testing.T) {
			envelope, err := json.Marshal(result.Failure("brine host enrollment", result.EnrollmentRefusal(nil, result.EnrollmentDiagnostics{Facts: []result.RefusedFact{fact}})))
			if err != nil {
				t.Fatal(err)
			}
			o, f := fakeClientOptions(t)
			f.refuseAction, f.refusalStdout = "probe", envelope
			err = Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: &bytes.Buffer{}, Terminal: true}.Run(context.Background(), o)
			if err == nil || result.Classify(err).Code() == result.EnrollmentRefused {
				t.Fatalf("error = %v, want the generic SSH failure", err)
			}
		})
	}
}
