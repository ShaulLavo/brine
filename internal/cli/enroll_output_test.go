package cli

import (
	"bytes"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

func TestEnrollmentPrintsOnlyTextTheFinalErrorLineHides(t *testing.T) {
	refusal := result.EnrollmentRefusal(nil, result.EnrollmentDiagnostics{Facts: []result.RefusedFact{{Fact: "versions.podman", Reason: "unknown"}}})
	cleanup := errors.New("enrollment temporary upload cleanup failed")
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"success", nil, ""},
		{"bare refusal", refusal, ""},
		{"refusal with cleanup failure", errors.Join(refusal, cleanup), refusal.Error() + "\n" + cleanup.Error() + "\n"},
		{"unclassified", cleanup, cleanup.Error() + "\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			printUnclassified(&stderr, tt.err)
			if stderr.String() != tt.want {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tt.want)
			}
		})
	}
}
