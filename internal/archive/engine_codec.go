package archive

import (
	"encoding/json"

	"github.com/ShaulLavo/brine/internal/strictjson"
)

func (d *Database) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || len(raw) > MaxManifestBytes {
		return ErrRefused
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return ErrRefused
	}
	if fields["engine"] == nil {
		if exactArchiveObject(raw, []string{"binding", "epochs", "written", "definitions", "invariants", "retention"}, "allocation") != nil {
			return ErrRefused
		}
		var record SQLiteDatabase
		if json.Unmarshal(raw, &record) != nil {
			return ErrRefused
		}
		*d = SQLiteDatabaseVariant(record)
		return nil
	}
	return ErrRefused
}

func (c *Coverage) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || len(raw) > MaxManifestBytes {
		return ErrRefused
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return ErrRefused
	}
	if fields["engine"] == nil {
		if exactArchiveObject(raw, []string{"database_id", "writers_quiesced_at", "observation"}, "never_written", "point", "restore_receipt", "prepared") != nil || !optionalPreparedCoverage(fields["prepared"]) {
			return ErrRefused
		}
		var record SQLiteCoverage
		if json.Unmarshal(raw, &record) != nil {
			return ErrRefused
		}
		*c = SQLiteCoverageVariant(record)
		return nil
	}
	return ErrRefused
}

func exactArchiveObject(raw []byte, required []string, optional ...string) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return ErrRefused
	}
	allowed := append([]string(nil), required...)
	for _, field := range optional {
		if _, exists := fields[field]; exists {
			allowed = append(allowed, field)
		}
	}
	if _, err := strictjson.Object(raw, allowed...); err != nil {
		return ErrRefused
	}
	return nil
}
