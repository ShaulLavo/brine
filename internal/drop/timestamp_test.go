package drop

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

type timestampRecordCase struct {
	name, field, value string
	raw                []byte
	decode             func([]byte) (any, error)
}

func timestampCases(t *testing.T) []timestampRecordCase {
	t.Helper()
	manifest, err := json.Marshal(manifestFixture())
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := json.Marshal(receiptFixture(t, Create))
	if err != nil {
		t.Fatal(err)
	}
	decodeManifest := func(raw []byte) (any, error) { return DecodeManifest(raw, 1) }
	return []timestampRecordCase{
		{"creation", "created_at", "2026-11-06T10:00:00", manifest, decodeManifest},
		{"window", "window_start", "2026-11-06T10:00:00", manifest, decodeManifest},
		{"grant", "expires_at", "2026-11-06T10:01:00", manifest, decodeManifest},
		{"receipt", "expires_at", "2026-11-07T10:00:00", receipt, func(raw []byte) (any, error) { return DecodeReceipt(raw) }},
	}
}

func TestRecordTimestampRoundTrips(t *testing.T) {
	for _, record := range timestampCases(t) {
		checkRecordTimestampOffsets(t, record)
	}
}

func checkRecordTimestampOffsets(t *testing.T, record timestampRecordCase) {
	t.Helper()
	for _, offset := range []string{"+24:00", "-24:00", "Z", "+02:00", "-02:30", "+23:59", "-23:59"} {
		t.Run(record.name+offset, func(t *testing.T) { checkRecordTimestamp(t, record, offset) })
	}
}

func checkRecordTimestamp(t *testing.T, record timestampRecordCase, offset string) {
	t.Helper()
	before := []byte(`"` + record.field + `":"` + record.value + `Z"`)
	after := []byte(`"` + record.field + `":"` + record.value + offset + `"`)
	raw := bytes.Replace(record.raw, before, after, 1)
	if bytes.Equal(raw, record.raw) && offset != "Z" {
		t.Fatal("timestamp fixture did not change")
	}
	decoded, err := record.decode(raw)
	if offset == "+24:00" || offset == "-24:00" {
		if err == nil {
			t.Fatal("accepted a timestamp that cannot be encoded")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := record.decode(encoded); err != nil {
		t.Fatal(err)
	}
}

func TestLifetimeRejectsUnencodableTimeValues(t *testing.T) {
	for _, value := range []time.Time{
		time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("invalid", 24*60*60)),
	} {
		lifetime := lifetimeFixture().Lifetime
		lifetime.WindowStart = value
		if lifetime.valid() {
			t.Fatal("accepted unencodable lifetime")
		}
	}
}
