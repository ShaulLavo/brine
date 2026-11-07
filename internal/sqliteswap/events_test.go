package sqliteswap

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func assertRoundTrip(t *testing.T, a Attempt, previous *Event, want Event) {
	t.Helper()
	got, err := DecodeEvent(a, previous, want.Bytes())
	if err != nil || !bytes.Equal(got.Bytes(), want.Bytes()) || got.SHA256() != want.SHA256() {
		t.Fatalf("event round trip %s: %v", want.Stage(), err)
	}
}

func TestForwardChain(t *testing.T) {
	for _, purpose := range []Purpose{MigrateSchema, LiveRestore} {
		a := testAttempt()
		a.Purpose = purpose
		events := testHistory(t, a)
		for n, event := range events {
			checkChainEvent(t, a, events, n, event)
		}
	}
}
func checkChainEvent(t *testing.T, a Attempt, events []Event, n int, event Event) {
	t.Helper()
	var prior *Event
	if n > 0 {
		prior = &events[n-1]
	}
	assertRoundTrip(t, a, prior, event)
	expected := uint64(1)
	if prior != nil {
		expected = prior.Sequence() + 1
	}
	if event.ProofSHA256() != event.record.ProofSHA256 || event.Sequence() != expected || event.SHA256() != hash(event.Bytes()) || event.Terminal() != (event.Stage() == Completed) || event.Pending() != pending(event.Stage()) {
		t.Fatal("event metadata mismatch")
	}
	raw := event.Bytes()
	raw[0] = '!'
	if event.Bytes()[0] != '{' {
		t.Fatal("Bytes exposed mutable event storage")
	}
}

func TestEveryEventTransition(t *testing.T) {
	a := testAttempt()
	for _, last := range testHistory(t, a) {
		checkEventTransitions(t, a, last)
	}
}
func checkEventTransitions(t *testing.T, a Attempt, last Event) {
	t.Helper()
	for _, stage := range allStages {
		_, intentErr := RecordIntent(a, last, stage, last.At())
		wantIntent := Next(a.Purpose, last.Stage(), stage) && pending(stage) && stage != AbandonIntent
		if (intentErr == nil) != wantIntent {
			t.Fatalf("intent %s -> %s: %v", last.Stage(), stage, intentErr)
		}
		_, settleErr := Settle(a, last, stage, proof, settledLayout(stage), last.At())
		wantSettle := Next(a.Purpose, last.Stage(), stage) && !pending(stage)
		if (settleErr == nil) != wantSettle {
			t.Fatalf("settle %s -> %s: %v", last.Stage(), stage, settleErr)
		}
	}
}

func TestSettlementRequiresProofAndExactLayout(t *testing.T) {
	a := testAttempt()
	for _, last := range testHistory(t, a) {
		checkSettlementEvidence(t, a, last)
	}
}
func checkSettlementEvidence(t *testing.T, a Attempt, last Event) {
	t.Helper()
	for _, done := range []Stage{Staged, Preserved, Promoted, UnitsInstalled, Completed, Reverted, Abandoned} {
		_, err := Settle(a, last, done, "", settledLayout(done), last.At())
		if err == nil {
			t.Fatalf("%s -> %s settled without proof", last.Stage(), done)
		}
		_, err = Settle(a, last, done, proof, Conflict, last.At())
		if err == nil {
			t.Fatal("conflict layout settled")
		}
	}
}

func TestAttemptMismatchRejectsEvents(t *testing.T) {
	a := testAttempt()
	last := testHistory(t, a)[1]
	changes := []func(*Attempt){
		func(a *Attempt) { a.Purpose = LiveRestore },
		func(a *Attempt) { a.PlanID = "sha256:" + strings.Repeat("b", 64) },
		func(a *Attempt) { a.OperationID += "x" },
		func(a *Attempt) { a.PreparationID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" },
		func(a *Attempt) { a.PreparedSHA256 = strings.Repeat("b", 64) },
		func(a *Attempt) { a.ConsumerSHA256 = strings.Repeat("b", 64) },
		func(a *Attempt) { a.FenceID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" },
		func(a *Attempt) { a.FenceOwnerOpID += "x" },
		func(a *Attempt) { a.BindingID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" },
		func(a *Attempt) { a.SourceEpochID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" },
		func(a *Attempt) { a.NewEpochID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" },
		func(a *Attempt) { a.SourceSealSHA256 = strings.Repeat("b", 64) },
		func(a *Attempt) { a.ClaimedAt = a.ClaimedAt.Add(time.Second) },
	}
	for n, change := range changes {
		changed := a
		change(&changed)
		_, err := Settle(changed, last, Staged, proof, OriginalLive, last.At())
		if err == nil || changed.Validate() != nil {
			t.Fatalf("valid but foreign attempt member %d accepted", n)
		}
	}
}

func TestMalformedChains(t *testing.T) {
	a := testAttempt()
	events := testHistory(t, a)
	changes := []func(*eventRecord){
		func(r *eventRecord) { r.Format += "x" },
		func(r *eventRecord) { r.AttemptSHA256 = strings.Repeat("b", 64) },
		func(r *eventRecord) { r.Sequence++ },
		func(r *eventRecord) { r.Sequence = 0 },
		func(r *eventRecord) { r.Sequence = math.MaxUint64 },
		func(r *eventRecord) { r.Stage = Completed },
		func(r *eventRecord) { r.Stage = "foreign" },
		func(r *eventRecord) { r.PreviousSHA256 = strings.Repeat("b", 64) },
		func(r *eventRecord) { r.ProofSHA256 = "" },
		func(r *eventRecord) { r.ProofSHA256 = strings.ToUpper(proof) },
		func(r *eventRecord) { r.Layout = TargetLive },
		func(r *eventRecord) { r.At = testTime.Add(-time.Second) },
	}
	for n, change := range changes {
		r := events[2].record
		change(&r)
		assertBadEventRecord(t, a, &events[1], n, r)
	}
	if _, err := DecodeEvent(a, &events[0], events[2].Bytes()); err == nil {
		t.Fatal("skipped predecessor accepted")
	}
	if _, err := DecodeEvent(a, &events[2], events[1].Bytes()); err == nil {
		t.Fatal("reordered chain accepted")
	}
	if _, err := DecodeEvent(a, nil, events[1].Bytes()); err == nil {
		t.Fatal("intent accepted as chain root")
	}
	if _, err := RecordIntent(a, Event{}, StageIntent, testTime); err == nil {
		t.Fatal("zero predecessor accepted")
	}
}
func assertBadEventRecord(t *testing.T, a Attempt, previous *Event, n int, r eventRecord) {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = DecodeEvent(a, previous, raw); err == nil {
		t.Fatalf("malformed event %d accepted", n)
	}
}

func TestEventTimeAndSequenceBoundaries(t *testing.T) {
	a := testAttempt()
	last, err := Begin(a)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{testTime.Add(-time.Nanosecond), {}, testTime.In(time.FixedZone("UTC-alias", 0)), time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)} {
		if _, err := RecordIntent(a, last, StageIntent, at); err == nil {
			t.Fatalf("invalid event time %s accepted", at)
		}
	}
	if _, err := RecordIntent(a, last, StageIntent, last.At()); err != nil {
		t.Fatal("equal timestamps must be legal", err)
	}
	last.record.Sequence = math.MaxInt64
	if _, err := RecordIntent(a, last, StageIntent, last.At()); err == nil {
		t.Fatal("sequence overflow accepted")
	}
	last.record.Sequence--
	if _, err := RecordIntent(a, last, StageIntent, last.At()); err != nil {
		t.Fatal("last representable sequence refused", err)
	}
}

func TestCanonicalCodecRefusals(t *testing.T) {
	a := testAttempt()
	first, err := Begin(a)
	if err != nil {
		t.Fatal(err)
	}
	attemptRaw, err := EncodeAttempt(a)
	if err != nil {
		t.Fatal(err)
	}
	assertNoncanonical(t, first.Bytes(), func(raw []byte) error { _, err := DecodeEvent(a, nil, raw); return err })
	assertNoncanonical(t, attemptRaw, func(raw []byte) error { _, err := DecodeAttempt(raw); return err })
	decoded, err := DecodeAttempt(attemptRaw)
	if err != nil || decoded != a {
		t.Fatal("attempt round trip failed", err)
	}
}
func assertNoncanonical(t *testing.T, raw []byte, decodeRecord func([]byte) error) {
	t.Helper()
	keyEnd := bytes.IndexByte(raw[2:], '"') + 2
	key := string(raw[1 : keyEnd+1])
	cases := [][]byte{
		append(bytes.Clone(raw), '\n'), append([]byte{' '}, raw...),
		bytes.Replace(raw, []byte(","), []byte(", "), 1),
		bytes.Replace(raw, []byte("{"), []byte("{\"unknown\":0,"), 1),
		bytes.Replace(raw, []byte("{"), []byte("{"+key+":null,"), 1),
		bytes.Replace(raw, []byte("{"+key), []byte("{\""+strings.ToUpper(key[1:len(key)-1])+"\""), 1),
		append(bytes.Clone(raw), []byte("{}")...), []byte("null"), []byte("{}"), []byte("[]"), {0xff}, nil,
	}
	for n, changed := range cases {
		if decodeRecord(changed) == nil {
			t.Fatalf("noncanonical record %d accepted", n)
		}
	}
}

func TestRecordSizeBoundary(t *testing.T) {
	for _, size := range []int{RecordLimit - 1, RecordLimit, RecordLimit + 1} {
		payload := strings.Repeat("x", size-2)
		raw, err := encode(payload)
		if size <= RecordLimit && (err != nil || len(raw) != size) {
			t.Fatalf("encoded size %d: %v", size, err)
		}
		if size > RecordLimit && !errors.Is(err, ErrLimit) {
			t.Fatal("encoder exceeded 4 KiB")
		}
		assertOversizeDecode(t, size)
	}
}
func assertOversizeDecode(t *testing.T, size int) {
	t.Helper()
	raw := bytes.Repeat([]byte{' '}, size)
	_, attemptErr := DecodeAttempt(raw)
	_, eventErr := DecodeEvent(testAttempt(), nil, raw)
	if size > RecordLimit && (!errors.Is(attemptErr, ErrLimit) || !errors.Is(eventErr, ErrLimit)) {
		t.Fatal("decoder exceeded bound")
	}
}

func TestRevertRequiresPreservedAbandon(t *testing.T) {
	a := testAttempt()
	begin, err := Begin(a)
	if err != nil {
		t.Fatal(err)
	}
	abandon, err := RecordAbandon(a, begin, OriginalLive, proof, begin.At())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordIntent(a, abandon, RevertIntent, abandon.At()); err == nil {
		t.Fatal("original-live abandonment allowed a revert")
	}
}

func TestJSONEncodingErrorsAndEventLimit(t *testing.T) {
	if _, err := encode(make(chan int)); !errors.Is(err, ErrRecord) {
		t.Fatal("encoding failure was not refused")
	}
	if _, err := encodeEvent(eventRecord{Format: strings.Repeat("x", RecordLimit)}); !errors.Is(err, ErrLimit) {
		t.Fatal("oversize event accepted")
	}
}

func TestTamperedPredecessorBreaksChain(t *testing.T) {
	a := testAttempt()
	events := testHistory(t, a)
	r := events[2].record
	r.ProofSHA256 = strings.Repeat("b", 64)
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := DecodeEvent(a, &events[1], raw)
	if err != nil {
		t.Fatal("proof references are syntax, not store authority", err)
	}
	if _, err := DecodeEvent(a, &changed, events[3].Bytes()); err == nil {
		t.Fatal("altered predecessor did not break the retained chain")
	}
}
