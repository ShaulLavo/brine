package drop

import (
	"encoding/base32"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

var ErrIdentity = errors.New("invalid drop identity")
var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)
var operationIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

type IncarnationID string
type GrantID string
type UploadID string
type OperationID string

func ParseIncarnation(raw string) (IncarnationID, error) {
	if !validRandomID(raw, 'd') {
		return "", ErrIdentity
	}
	return IncarnationID(raw), nil
}

func NewIncarnation(random io.Reader) (IncarnationID, error) {
	raw, err := newRandomID(random, 'd')
	return IncarnationID(raw), err
}

func ParseGrantID(raw string) (GrantID, error) {
	if !validRandomID(raw, 'g') {
		return "", ErrIdentity
	}
	return GrantID(raw), nil
}

func NewGrantID(random io.Reader) (GrantID, error) {
	raw, err := newRandomID(random, 'g')
	return GrantID(raw), err
}

// ParseOperationID applies the existing operation grammar without a host adapter.
func ParseOperationID(raw string) (OperationID, error) {
	if !operationIDPattern.MatchString(raw) {
		return "", ErrIdentity
	}
	return OperationID(raw), nil
}

// ParseUploadID accepts the actual preparation operation ID, not independent entropy.
func ParseUploadID(raw string) (UploadID, error) {
	if !operationIDPattern.MatchString(raw) {
		return "", ErrIdentity
	}
	return UploadID(raw), nil
}

func newRandomID(random io.Reader, prefix byte) (string, error) {
	var bits [16]byte
	if _, err := io.ReadFull(random, bits[:]); err != nil {
		return "", err
	}
	return string(prefix) + strings.ToLower(idEncoding.EncodeToString(bits[:])), nil
}

func validRandomID(raw string, prefix byte) bool {
	if len(raw) != 27 || raw[0] != prefix || raw != strings.ToLower(raw) {
		return false
	}
	bits, err := idEncoding.DecodeString(strings.ToUpper(raw[1:]))
	return err == nil && len(bits) == 16 && strings.ToLower(idEncoding.EncodeToString(bits)) == raw[1:]
}

func (i *IncarnationID) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return ErrIdentity
	}
	value, err := ParseIncarnation(text)
	if err == nil {
		*i = value
	}
	return err
}

func (i *GrantID) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return ErrIdentity
	}
	value, err := ParseGrantID(text)
	if err == nil {
		*i = value
	}
	return err
}

func (i *UploadID) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return ErrIdentity
	}
	value, err := ParseUploadID(text)
	if err == nil {
		*i = value
	}
	return err
}

func (i IncarnationID) MarshalJSON() ([]byte, error) { return marshalRandomID(string(i), 'd') }
func (i GrantID) MarshalJSON() ([]byte, error)       { return marshalRandomID(string(i), 'g') }
func (i UploadID) MarshalJSON() ([]byte, error)      { return marshalOperationID(string(i)) }
func (i OperationID) MarshalJSON() ([]byte, error)   { return marshalOperationID(string(i)) }

func marshalRandomID(raw string, prefix byte) ([]byte, error) {
	if !validRandomID(raw, prefix) {
		return nil, ErrIdentity
	}
	return json.Marshal(raw)
}

func marshalOperationID(raw string) ([]byte, error) {
	if !operationIDPattern.MatchString(raw) {
		return nil, ErrIdentity
	}
	return json.Marshal(raw)
}

func (i *OperationID) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return ErrIdentity
	}
	value, err := ParseOperationID(text)
	if err == nil {
		*i = value
	}
	return err
}
