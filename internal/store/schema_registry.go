package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ShaulLavo/brine/internal/data"
)

const (
	maxSchemaDefinitions      = 16 * 128
	maxSchemaDefinitionsBytes = 1 << 20
)

// RegisterSchemaDefinitions preserves the first digest registered for a marker.
func (s *Store) RegisterSchemaDefinitions(ctx context.Context, incarnation data.AppIncarnationID, definitions []data.SQLiteSchemaDefinition) error {
	if !data.ValidID(string(incarnation)) || len(definitions) > maxSchemaDefinitions {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return registerSchemaDefinitions(ctx, tx, incarnation, definitions)
	})
}

func registerSchemaDefinitions(ctx context.Context, tx *sql.Tx, incarnation data.AppIncarnationID, definitions []data.SQLiteSchemaDefinition) error {
	seen := map[[2]string]bool{}
	byDB := map[data.DatabaseName][]data.SQLiteSchemaDefinition{}
	var order []data.DatabaseName
	for _, d := range definitions {
		key := [2]string{string(d.Database), d.Marker}
		if !validDefinition(d.Marker, d.CatalogSHA256) || seen[key] {
			return ErrInvalid
		}
		seen[key] = true
		if _, ok := byDB[d.Database]; !ok {
			order = append(order, d.Database)
		}
		byDB[d.Database] = append(byDB[d.Database], d)
	}
	for _, name := range order {
		if err := registerDatabaseSchemas(ctx, tx, incarnation, name, byDB[name]); err != nil {
			return err
		}
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM databases d,json_each(CAST(d.definitions AS TEXT)) WHERE d.app_id=?`, incarnation).Scan(&count); err != nil {
		return err
	}
	if count > maxSchemaDefinitions {
		return fmt.Errorf("%w: schema registry exceeds %d definitions", ErrInvalid, maxSchemaDefinitions)
	}
	return nil
}

func registerDatabaseSchemas(ctx context.Context, tx *sql.Tx, incarnation data.AppIncarnationID, name data.DatabaseName, batch []data.SQLiteSchemaDefinition) error {
	var id data.DatabaseID
	var body []byte
	err := tx.QueryRowContext(ctx, "SELECT id,definitions FROM databases WHERE app_id=? AND name=?", incarnation, name).Scan(&id, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	current, err := decodeSchemaRegistry(body)
	if err != nil {
		return err
	}
	changed := false
	for _, d := range batch {
		if previous, exists := current[d.Marker]; exists {
			if previous != d.CatalogSHA256 {
				return ErrConflict
			}
			continue
		}
		current[d.Marker] = d.CatalogSHA256
		changed = true
	}
	if !changed {
		return nil
	}
	raw, err := json.Marshal(current)
	if err != nil || len(raw) > maxSchemaDefinitionsBytes {
		return fmt.Errorf("%w: schema registry exceeds size limit", ErrInvalid)
	}
	_, err = tx.ExecContext(ctx, "UPDATE databases SET definitions=? WHERE id=?", raw, id)
	return err
}

func validDefinition(marker, hash string) bool {
	return data.ValidMarker(marker) && data.ValidCatalogHash(hash) && (marker != data.EmptyMarker || hash == data.EmptyCatalogSHA256)
}

func decodeSchemaRegistry(raw []byte) (map[string]string, error) {
	var definitions map[string]string
	if len(raw) == 0 || len(raw) > maxSchemaDefinitionsBytes || json.Unmarshal(raw, &definitions) != nil || definitions == nil || definitions[data.EmptyMarker] != data.EmptyCatalogSHA256 {
		return nil, &IntegrityError{}
	}
	canonical, err := json.Marshal(definitions)
	if err != nil || string(canonical) != string(raw) {
		return nil, &IntegrityError{}
	}
	for marker, hash := range definitions {
		if !validDefinition(marker, hash) {
			return nil, &IntegrityError{}
		}
	}
	return definitions, nil
}

func readSchemaDefinitions(ctx context.Context, q dataQuerier, incarnation data.AppIncarnationID) ([]data.SQLiteSchemaDefinition, error) {
	rows, err := q.QueryContext(ctx, "SELECT name,definitions FROM databases WHERE app_id=? ORDER BY name", incarnation)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	definitions := []data.SQLiteSchemaDefinition{}
	for rows.Next() {
		scanned, err := scanSchemaDefinitions(rows)
		if err != nil {
			return nil, err
		}
		definitions = append(definitions, scanned...)
		if len(definitions) > maxSchemaDefinitions {
			return nil, &IntegrityError{}
		}
	}
	return definitions, rows.Err()
}

func scanSchemaDefinitions(row interface{ Scan(...any) error }) ([]data.SQLiteSchemaDefinition, error) {
	var name data.DatabaseName
	var body []byte
	if err := row.Scan(&name, &body); err != nil {
		return nil, err
	}
	definitions, err := decodeSchemaRegistry(body)
	if err != nil {
		return nil, err
	}
	result := make([]data.SQLiteSchemaDefinition, 0, len(definitions))
	for _, marker := range slices.Sorted(maps.Keys(definitions)) {
		result = append(result, data.SQLiteSchemaDefinition{Database: name, Marker: marker, CatalogSHA256: definitions[marker]})
	}
	return result, nil
}

func (s *Store) ReadSchemaDefinitions(ctx context.Context, incarnation data.AppIncarnationID) ([]data.SQLiteSchemaDefinition, error) {
	if !data.ValidID(string(incarnation)) {
		return nil, ErrInvalid
	}
	return readSchemaDefinitions(ctx, s.db, incarnation)
}
