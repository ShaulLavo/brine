package sqliteswap

import (
	"bytes"
	"encoding/json"
	"time"
)

type Disposition string

const (
	Continue Disposition = "continue"
	Abandon  Disposition = "abandon"
)

type Input struct {
	App                 string      `json:"app"`
	PlanID              string      `json:"plan_id"`
	OriginalOperationID string      `json:"original_operation_id"`
	Disposition         Disposition `json:"disposition"`
}

func (i Input) Validate() error {
	if !appName.MatchString(i.App) || len(i.PlanID) != 71 || i.PlanID[:7] != "sha256:" || !digest(i.PlanID[7:]) {
		return ErrRecord
	}
	if i.OriginalOperationID == "" && i.Disposition == "" {
		return nil
	}
	if !operationID.MatchString(i.OriginalOperationID) || i.Disposition != Continue && i.Disposition != Abandon {
		return ErrRecord
	}
	return nil
}
func EncodeInput(i Input) ([]byte, error) {
	if i.Validate() != nil {
		return nil, ErrRecord
	}
	return encode(i)
}
func DecodeInput(raw []byte) (Input, error) {
	var i Input
	if decode(raw, &i) != nil {
		return i, ErrRecord
	}
	canonical, err := EncodeInput(i)
	if err != nil || !bytes.Equal(raw, canonical) {
		return Input{}, ErrRecord
	}
	return i, nil
}

type Receipt struct {
	AuthorizationSHA256 string    `json:"authorization_sha256,omitempty"`
	AttemptOperationID  string    `json:"attempt_operation_id"`
	OperationID         string    `json:"operation_id"`
	InputSHA256         string    `json:"input_sha256"`
	PlanID              string    `json:"plan_id"`
	Outcome             Stage     `json:"outcome"`
	EventSHA256         string    `json:"event_sha256"`
	RecoverUntil        time.Time `json:"recover_until"`
	CompletedAt         time.Time `json:"completed_at"`
	NoEffect            bool      `json:"no_effect"`
}

func (r Receipt) Validate() error {
	in := Input{App: "sqlite-change", PlanID: r.PlanID}
	if in.Validate() != nil || !operationID.MatchString(r.AttemptOperationID) || !operationID.MatchString(r.OperationID) || !digest(r.InputSHA256) || !terminal(r.Outcome) || !digest(r.EventSHA256) || !utc(r.CompletedAt) || !utc(r.RecoverUntil) {
		return ErrRecord
	}
	if (r.Outcome == Completed && !digest(r.AuthorizationSHA256)) || (r.Outcome == Abandoned && r.AuthorizationSHA256 != "") {
		return ErrRecord
	}
	if r.NoEffect && r.AttemptOperationID == r.OperationID {
		return ErrRecord
	}
	return nil
}
func EncodeReceipt(r Receipt) ([]byte, error) {
	if r.Validate() != nil {
		return nil, ErrRecord
	}
	return encode(r)
}
func DecodeReceipt(raw []byte) (Receipt, error) {
	var r Receipt
	if decode(raw, &r) != nil {
		return r, ErrRecord
	}
	canonical, err := EncodeReceipt(r)
	if err != nil || !bytes.Equal(canonical, raw) {
		return Receipt{}, ErrRecord
	}
	return r, nil
}

// Refusal describes a known no-effect error. The Store independently confirms
// absence of a claim before the runner may record failure.
type Refusal struct{ Code string }

func (r *Refusal) Error() string { return "SQLite change refused: " + r.Code }

func CanonicalSHA256(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return hash(raw), nil
}
