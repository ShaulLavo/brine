package sqliteswap

import (
	"bytes"
	"math"
	"time"
)

const eventFormat = "brine-sqlite-swap-event-v1"

type eventRecord struct {
	Format         string      `json:"format"`
	AttemptSHA256  string      `json:"attempt_sha256"`
	Sequence       uint64      `json:"sequence"`
	Stage          Stage       `json:"stage"`
	At             time.Time   `json:"at"`
	PreviousSHA256 string      `json:"previous_sha256"`
	ProofSHA256    string      `json:"proof_sha256"`
	Layout         LayoutState `json:"layout"`
}

// Event can only be constructed through the edge rules or canonical decoding.
// A proof digest must still be authenticated in the store's settlement tx.
type Event struct {
	record eventRecord
	raw    []byte
	hash   string
}

func (e Event) Stage() Stage        { return e.record.Stage }
func (e Event) Sequence() uint64    { return e.record.Sequence }
func (e Event) At() time.Time       { return e.record.At }
func (e Event) SHA256() string      { return e.hash }
func (e Event) Bytes() []byte       { return bytes.Clone(e.raw) }
func (e Event) ProofSHA256() string { return e.record.ProofSHA256 }
func (e Event) Layout() LayoutState { return e.record.Layout }
func (e Event) Pending() bool       { return pending(e.record.Stage) }
func (e Event) Terminal() bool      { return terminal(e.record.Stage) }

func Begin(a Attempt) (Event, error) {
	raw, err := EncodeAttempt(a)
	if err != nil {
		return Event{}, err
	}
	anchor := hash(raw)
	return encodeEvent(eventRecord{Format: eventFormat, AttemptSHA256: anchor, Sequence: 1, Stage: Claimed, At: a.ClaimedAt, PreviousSHA256: anchor, ProofSHA256: a.ConsumerSHA256})
}

func matches(a Attempt, last Event, at time.Time) bool {
	raw, err := EncodeAttempt(a)
	return err == nil && last.hash != "" && last.record.AttemptSHA256 == hash(raw) && utc(at) && !at.Before(last.At()) && last.Sequence() < math.MaxInt64
}

func RecordIntent(a Attempt, last Event, intent Stage, at time.Time) (Event, error) {
	if !matches(a, last, at) || !Next(a.Purpose, last.Stage(), intent) || !pending(intent) || intent == AbandonIntent {
		return Event{}, ErrRecord
	}
	if intent == RevertIntent && last.Layout() != OriginalPreserved {
		return Event{}, ErrRecord
	}
	return successor(last, intent, "", last.Layout(), at)
}

// RecordAbandon also handles interruption before a pending intent is settled.
// In particular target_live is forward-only even before promoted is recorded.
func RecordAbandon(a Attempt, last Event, layout LayoutState, proofSHA256 string, at time.Time) (Event, error) {
	if !matches(a, last, at) || !CanAbandon(a.Purpose, last.Stage(), layout) || !digest(proofSHA256) {
		return Event{}, ErrRecord
	}
	return successor(last, AbandonIntent, proofSHA256, layout, at)
}

func Settle(a Attempt, last Event, done Stage, proofSHA256 string, layout LayoutState, at time.Time) (Event, error) {
	if !matches(a, last, at) || !Next(a.Purpose, last.Stage(), done) || pending(done) || !digest(proofSHA256) || layout != settledLayout(done) {
		return Event{}, ErrRecord
	}
	if done == Abandoned && last.Stage() == AbandonIntent && last.Layout() != OriginalLive {
		return Event{}, ErrRecord
	}
	return successor(last, done, proofSHA256, layout, at)
}

func settledLayout(stage Stage) LayoutState {
	switch stage {
	case Staged, Reverted, Abandoned:
		return OriginalLive
	case Preserved:
		return OriginalPreserved
	case Promoted, UnitsInstalled, Completed:
		return TargetLive
	default:
		return Conflict
	}
}

func successor(last Event, stage Stage, proof string, layout LayoutState, at time.Time) (Event, error) {
	r := last.record
	r.Sequence, r.Stage, r.At, r.PreviousSHA256, r.ProofSHA256, r.Layout = r.Sequence+1, stage, at, last.hash, proof, layout
	return encodeEvent(r)
}

func encodeEvent(r eventRecord) (Event, error) {
	raw, err := encode(r)
	if err != nil {
		return Event{}, err
	}
	return Event{record: r, raw: raw, hash: hash(raw)}, nil
}

// DecodeEvent re-derives the next event from its predecessor. Canonical byte
// equality rejects duplicate, unknown, aliased, omitted and reordered fields.
func DecodeEvent(a Attempt, previous *Event, raw []byte) (Event, error) {
	var r eventRecord
	if err := decode(raw, &r); err != nil {
		return Event{}, err
	}
	derived, err := derive(a, previous, r)
	if err != nil || !bytes.Equal(derived.raw, raw) {
		return Event{}, ErrRecord
	}
	return derived, nil
}

func derive(a Attempt, previous *Event, r eventRecord) (Event, error) {
	if previous == nil {
		return Begin(a)
	}
	if r.Stage == AbandonIntent {
		return RecordAbandon(a, *previous, r.Layout, r.ProofSHA256, r.At)
	}
	if pending(r.Stage) {
		return RecordIntent(a, *previous, r.Stage, r.At)
	}
	return Settle(a, *previous, r.Stage, r.ProofSHA256, r.Layout, r.At)
}
