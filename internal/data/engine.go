package data

import (
	"bytes"
	"errors"

	"github.com/ShaulLavo/brine/internal/strictjson"
)

type EngineKind string

const (
	EngineSQLite EngineKind = "sqlite"
)

var ErrUnsupportedEngine = errors.New("data engine operation is not admitted")

func (k EngineKind) Valid() bool { return k == EngineSQLite }

// EngineObservation keeps catalog evidence confined to SQLite.
type EngineObservation struct {
	kind   EngineKind
	sqlite SQLiteSchemaObservation
}

func SQLiteObservation(o SQLiteSchemaObservation) EngineObservation {
	return EngineObservation{kind: EngineSQLite, sqlite: o}
}
func (o EngineObservation) SQLite() (SQLiteSchemaObservation, bool) {
	return o.sqlite, o.kind == EngineSQLite
}
func engineRecord(raw []byte, required, optional []string) error {
	fields, err := strictjson.OptionalObject(raw, required, optional)
	if err != nil {
		return ErrInvalid
	}
	for _, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return ErrInvalid
		}
	}
	return nil
}
