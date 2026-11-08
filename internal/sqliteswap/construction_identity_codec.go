package sqliteswap

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

func EncodeConstructionIdentityRecord(r ConstructionIdentityRecord) ([]byte, error) {
	if r.Validate() != nil {
		return nil, ErrRecord
	}
	raw, err := json.Marshal(r.fields)
	if err != nil {
		return nil, ErrRecord
	}
	if len(raw) > ConstructionIdentityLimit {
		return nil, ErrLimit
	}
	return raw, nil
}

func DecodeConstructionIdentityRecord(raw []byte) (ConstructionIdentityRecord, error) {
	if len(raw) == 0 || len(raw) > ConstructionIdentityLimit {
		return ConstructionIdentityRecord{}, ErrLimit
	}
	if !utf8.Valid(raw) {
		return ConstructionIdentityRecord{}, ErrRecord
	}
	var fields ConstructionIdentityFields
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&fields) != nil {
		return ConstructionIdentityRecord{}, ErrRecord
	}
	record, err := NewConstructionIdentityRecord(fields)
	if err != nil {
		return ConstructionIdentityRecord{}, err
	}
	canonical, err := EncodeConstructionIdentityRecord(record)
	if err != nil || !bytes.Equal(raw, canonical) {
		return ConstructionIdentityRecord{}, ErrRecord
	}
	return record, nil
}

// MarshalJSON preserves the validated canonical representation when this record
// is nested later. DecodeConstructionIdentityRecord is the bounded read boundary;
// encoding/json cannot populate the record's private owned state directly.
func (r ConstructionIdentityRecord) MarshalJSON() ([]byte, error) {
	return EncodeConstructionIdentityRecord(r)
}
