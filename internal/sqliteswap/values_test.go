package sqliteswap

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAttemptValidation(t *testing.T) {
	a := testAttempt()
	if a.Validate() != nil {
		t.Fatal("valid attempt refused")
	}
	changes := []func(*Attempt){
		func(a *Attempt) { a.Purpose = "foreign" },
		func(a *Attempt) { a.PlanID = "" },
		func(a *Attempt) { a.PlanID = proof },
		func(a *Attempt) { a.PlanID = "sha256:" + strings.ToUpper(proof) },
		func(a *Attempt) { a.OperationID = "../op" },
		func(a *Attempt) { a.OperationID = strings.Repeat("o", 129) },
		func(a *Attempt) { a.PreparationID = "" },
		func(a *Attempt) { a.PreparedSHA256 = "" },
		func(a *Attempt) { a.ConsumerSHA256 = "" },
		func(a *Attempt) { a.FenceID = "" },
		func(a *Attempt) { a.FenceOwnerOpID = a.OperationID },
		func(a *Attempt) { a.FenceOwnerOpID = "" },
		func(a *Attempt) { a.BindingID = "" },
		func(a *Attempt) { a.SourceEpochID = "" },
		func(a *Attempt) { a.NewEpochID = "" },
		func(a *Attempt) { a.NewEpochID = a.SourceEpochID },
		func(a *Attempt) { a.SourceSealSHA256 = "" },
		func(a *Attempt) { a.ClaimedAt = time.Time{} },
		func(a *Attempt) { a.ClaimedAt = time.Date(1999, 12, 31, 23, 59, 59, 0, time.UTC) },
		func(a *Attempt) { a.ClaimedAt = testTime.In(time.FixedZone("UTC-alias", 0)) },
	}
	for n, change := range changes {
		copy := a
		change(&copy)
		if _, err := Begin(copy); err == nil {
			t.Fatalf("invalid attempt %d accepted", n)
		}
	}
	for _, at := range []time.Time{time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)} {
		a.ClaimedAt = at
		if _, err := Begin(a); err != nil {
			t.Fatal("valid time boundary refused", err)
		}
	}
}

func TestFactsAndReleaseValidation(t *testing.T) {
	f := testFacts()
	if f.Validate() != nil {
		t.Fatal("valid facts refused")
	}
	v := reflect.ValueOf(f)
	for n := range v.NumField() {
		copy := f
		reflect.ValueOf(&copy).Elem().Field(n).Set(reflect.Zero(v.Field(n).Type()))
		if v.Type().Field(n).Name != "Generation" && copy.Validate() == nil {
			t.Fatalf("facts field %s unchecked", v.Type().Field(n).Name)
		}
	}
	f.Generation = math.MaxInt64
	if f.Validate() != nil {
		t.Fatal("max generation refused")
	}
	f.Generation++
	if f.Validate() == nil {
		t.Fatal("generation overflow accepted")
	}
	r := ReleaseRef{ReleaseID: "release", DeclarationSHA256: proof}
	if r.Validate() != nil || (ReleaseRef{ReleaseID: r.ReleaseID}).Validate() == nil || (ReleaseRef{DeclarationSHA256: proof}).Validate() == nil {
		t.Fatal("release reference validation incorrect")
	}
}

func TestPreparedRefValidation(t *testing.T) {
	r := testPrepared()
	if r.Validate() != nil {
		t.Fatal("valid prepared reference refused")
	}
	changes := []func(*PreparedRef){
		func(r *PreparedRef) { r.PreparationID = "" },
		func(r *PreparedRef) { r.PreparedSHA256 = "" },
		func(r *PreparedRef) { r.Source.Origin = "" },
		func(r *PreparedRef) { r.Source.Point.RecordedAt = r.VerifiedAt.Add(time.Nanosecond) },
		func(r *PreparedRef) { r.FenceID = "" },
		func(r *PreparedRef) { r.FenceOwnerOpID = "" },
		func(r *PreparedRef) { r.StoppedSHA256 = "" },
		func(r *PreparedRef) { r.PreparedAt = time.Time{} },
		func(r *PreparedRef) { r.VerifiedAt = time.Time{} },
		func(r *PreparedRef) { r.ExpiresAt = time.Time{} },
		func(r *PreparedRef) { r.VerifiedAt = r.Source.UploadedAt.Add(-time.Nanosecond) },
		func(r *PreparedRef) { r.VerifiedAt = r.PreparedAt.Add(time.Nanosecond) },
		func(r *PreparedRef) { r.ExpiresAt = r.PreparedAt },
		func(r *PreparedRef) { r.ExpiresAt = r.ExpiresAt.Add(time.Nanosecond) },
		func(r *PreparedRef) { r.ExpiresAt = r.ExpiresAt.In(time.FixedZone("alias", 0)) },
	}
	for n, change := range changes {
		copy := r
		change(&copy)
		if copy.Validate() == nil {
			t.Fatalf("invalid prepared reference %d accepted", n)
		}
	}
}

func TestBundleSizeAndUnknownMemberBoundaries(t *testing.T) {
	l := testLayout()
	l.Source.OtherCount = MaxOtherMembers
	l.Source.OtherNamesSHA256 = proof
	l.Source.DB.Size = 1 << 40
	if l.Validate() != nil {
		t.Fatal("valid bundle boundary refused")
	}
	l.Source.DB.Size++
	if l.Validate() == nil {
		t.Fatal("bundle size overflow accepted")
	}
}

func TestMetadataModeIsPreservedAsFound(t *testing.T) {
	l := testLayout()
	l.Source.Metadata.Mode = 0755
	l.Source.Metadata.Links = 1
	if l.Validate() != nil || Classify(l, testObservation(l, OriginalLive)) != OriginalLive {
		t.Fatal("observed metadata permissions should not be repaired by sealing")
	}
}
