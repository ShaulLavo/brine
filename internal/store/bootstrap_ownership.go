package store

import (
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/strictjson"
)

type BootstrapFile struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// BootstrapProof is the enrollment-owned control store identity. Every field is
// always encoded, so EncodeBootstrapProof output is the only shape
// DecodeBootstrapProof accepts.
type BootstrapProof struct {
	Generation uint64           `json:"generation"`
	Revision   uint64           `json:"revision"`
	Files      [3]BootstrapFile `json:"files"`
	Partial    bool             `json:"partial"`
}

const maxBootstrapProofBytes = 4096

var ErrBootstrapProof = errors.New("invalid control store bootstrap proof")

// EncodeBootstrapProof returns the canonical wire bytes of a proof.
func EncodeBootstrapProof(proof BootstrapProof) ([]byte, error) {
	return json.Marshal(proof)
}

// DecodeBootstrapProof accepts only the exact bytes EncodeBootstrapProof produces.
func DecodeBootstrapProof(raw []byte) (BootstrapProof, error) {
	var proof BootstrapProof
	if len(raw) == 0 || len(raw) > maxBootstrapProofBytes || strictjson.DecodeExact(raw, &proof) != nil {
		return BootstrapProof{}, ErrBootstrapProof
	}
	canonical, err := EncodeBootstrapProof(proof)
	if err != nil || string(canonical) != string(raw) {
		return BootstrapProof{}, ErrBootstrapProof
	}
	return proof, nil
}
