package drop

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/ShaulLavo/brine/internal/strictjson"
)

var ErrRecord = errors.New("invalid drop record")

// object keeps the existing strictjson boundary, including duplicate-key and
// exact-case rejection, while allowing explicitly listed optional fields.
func object(raw []byte, required, optional []string) error {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return ErrRecord
	}
	names := make([]string, 0, len(values))
	for name, value := range values {
		if !slices.Contains(required, name) && !slices.Contains(optional, name) || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return ErrRecord
		}
		names = append(names, name)
	}
	for _, name := range required {
		if _, ok := values[name]; !ok {
			return ErrRecord
		}
	}
	if _, err := strictjson.Object(raw, names...); err != nil {
		return ErrRecord
	}
	return nil
}

func decodeRecord[T any](raw []byte, limit int, required, optional []string) (T, error) {
	var value T
	if len(raw) == 0 || len(raw) > limit || object(raw, required, optional) != nil {
		return value, ErrRecord
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, ErrRecord
	}
	return value, nil
}

func digestValid(raw string) bool {
	if len(raw) != 71 || !strings.HasPrefix(raw, "sha256:") || strings.ToLower(raw) != raw {
		return false
	}
	_, err := hex.DecodeString(raw[7:])
	return err == nil
}

func identityPair(name Name, id IncarnationID) bool {
	if !validName(string(name)) || !validRandomID(string(id), 'd') {
		return false
	}
	n := Namespace{}
	return !n.reserved(string(name))
}
