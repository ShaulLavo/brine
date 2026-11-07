package sqliteswap

import (
	"bytes"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

const RecordLimit = 4096

// Attempt is the immutable claim identity. Seals and observations are retained
// separately and joined by digest, so staging cannot rewrite the claim hash.
type Attempt struct {
	Purpose          Purpose               `json:"purpose"`
	PlanID           string                `json:"plan_id"`
	OperationID      string                `json:"operation_id"`
	PreparationID    string                `json:"preparation_id"`
	PreparedSHA256   string                `json:"prepared_sha256"`
	ConsumerSHA256   string                `json:"consumer_sha256"`
	FenceID          data.FenceID          `json:"fence_id"`
	FenceOwnerOpID   string                `json:"fence_owner_op_id"`
	BindingID        data.ReplicaBindingID `json:"binding_id"`
	SourceEpochID    data.ReplicaEpochID   `json:"source_epoch_id"`
	NewEpochID       data.ReplicaEpochID   `json:"new_epoch_id"`
	SourceSealSHA256 string                `json:"source_seal_sha256"`
	ClaimedAt        time.Time             `json:"claimed_at"`
}

func (a Attempt) Validate() error {
	if !validPurpose(a.Purpose) || len(a.PlanID) != len("sha256:")+64 || a.PlanID[:7] != "sha256:" || !digest(a.PlanID[7:]) || !operationID.MatchString(a.OperationID) || !data.ValidID(a.PreparationID) || !digest(a.PreparedSHA256) || !digest(a.ConsumerSHA256) || !data.ValidID(string(a.FenceID)) || !operationID.MatchString(a.FenceOwnerOpID) || a.FenceOwnerOpID == a.OperationID || !data.ValidID(string(a.BindingID)) || !data.ValidID(string(a.SourceEpochID)) || !data.ValidID(string(a.NewEpochID)) || a.NewEpochID == a.SourceEpochID || !digest(a.SourceSealSHA256) || !utc(a.ClaimedAt) {
		return ErrRecord
	}
	return nil
}

func EncodeAttempt(a Attempt) ([]byte, error) {
	if a.Validate() != nil {
		return nil, ErrRecord
	}
	return encode(a)
}

func DecodeAttempt(raw []byte) (Attempt, error) {
	var a Attempt
	if err := decode(raw, &a); err != nil {
		return Attempt{}, err
	}
	canonical, err := EncodeAttempt(a)
	if err != nil || !bytes.Equal(canonical, raw) {
		return Attempt{}, ErrRecord
	}
	return a, nil
}
