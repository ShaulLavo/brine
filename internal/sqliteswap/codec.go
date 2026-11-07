package sqliteswap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"unicode/utf8"
)

func encode(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, ErrRecord
	}
	if len(raw) > RecordLimit {
		return nil, ErrLimit
	}
	return raw, nil
}

func decode(raw []byte, v any) error {
	if len(raw) == 0 || len(raw) > RecordLimit {
		return ErrLimit
	}
	if !utf8.Valid(raw) || json.Unmarshal(raw, v) != nil {
		return ErrRecord
	}
	return nil
}

func hash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
