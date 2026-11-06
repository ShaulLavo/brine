package data

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

func executeMigrationStatement(ctx context.Context, tx *sql.Tx, entry schemaEntry, statement migrationStatement) error {
	before, err := sqliteCatalogRows(ctx, tx)
	if err != nil {
		return err
	}
	var columns []migrationColumn
	if statement.class == AddColumn {
		columns, err = migrationColumns(ctx, tx, statement.table)
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, entry.statement); err != nil {
		return migrationRefused("migration_not_additive", entry.line)
	}
	after, err := sqliteCatalogRows(ctx, tx)
	if err != nil {
		return err
	}
	if err := validateMigrationDelta(before, after, statement); err != nil {
		return migrationRefused("migration_not_additive", entry.line)
	}
	if statement.class == AddColumn {
		return validateAddedColumn(ctx, tx, statement.table, columns, entry.line)
	}
	return nil
}

func validateMigrationDelta(before, after []CatalogRow, statement migrationStatement) error {
	old := catalogByIdentity(before)
	added := []CatalogRow{}
	changed := []CatalogRow{}
	for _, row := range after {
		previous, exists := old[catalogIdentity(row)]
		if !exists {
			added = append(added, row)
			continue
		}
		delete(old, catalogIdentity(row))
		if !equalCatalogRow(previous, row) {
			changed = append(changed, row)
		}
	}
	if len(old) != 0 {
		return ErrInvalid
	}
	if statement.class == AddColumn {
		if len(added) != 0 || len(changed) != 1 || !migrationTargetRow(changed[0], "table", statement.table, statement.table) {
			return ErrInvalid
		}
		return nil
	}
	if len(changed) != 0 {
		return ErrInvalid
	}
	return validateCreatedRows(added, statement)
}

type catalogRowIdentity struct{ kind, name string }

func catalogIdentity(row CatalogRow) catalogRowIdentity {
	return catalogRowIdentity{row.Type, row.Name}
}

func catalogByIdentity(rows []CatalogRow) map[catalogRowIdentity]CatalogRow {
	result := make(map[catalogRowIdentity]CatalogRow, len(rows))
	for _, row := range rows {
		result[catalogIdentity(row)] = row
	}
	return result
}

func equalCatalogRow(a, b CatalogRow) bool {
	if a.Type != b.Type || a.Name != b.Name || a.TableName != b.TableName {
		return false
	}
	if a.SQL == nil || b.SQL == nil {
		return a.SQL == nil && b.SQL == nil
	}
	return *a.SQL == *b.SQL
}

func migrationTargetRow(row CatalogRow, kind, name, table string) bool {
	return row.Type == kind && sqliteIdentifierKey(row.Name) == sqliteIdentifierKey(name) && sqliteIdentifierKey(row.TableName) == sqliteIdentifierKey(table) && row.SQL != nil
}

func validateCreatedRows(rows []CatalogRow, statement migrationStatement) error {
	kind := "index"
	if statement.class == CreateTable {
		kind = "table"
	}
	if statement.class == CreateView {
		kind = "view"
	}
	found := false
	for _, row := range rows {
		if migrationTargetRow(row, kind, statement.name, statement.table) && !found {
			found = true
			continue
		}
		if statement.class == CreateTable && row.Type == "index" && row.TableName == statement.table && strings.HasPrefix(row.Name, "sqlite_autoindex_") && row.SQL == nil {
			continue
		}
		return ErrInvalid
	}
	if !found {
		return ErrInvalid
	}
	return nil
}

type migrationColumn struct {
	cid          int
	name         string
	kind         string
	notNull      int
	defaultValue sql.NullString
	pk           int
	hidden       int
}

func migrationColumns(ctx context.Context, tx *sql.Tx, table string) ([]migrationColumn, error) {
	rows, err := tx.QueryContext(ctx, "SELECT cid,name,type,\"notnull\",dflt_value,pk,hidden FROM pragma_table_xinfo(?) ORDER BY cid", table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := []migrationColumn{}
	for rows.Next() {
		var column migrationColumn
		if err := rows.Scan(&column.cid, &column.name, &column.kind, &column.notNull, &column.defaultValue, &column.pk, &column.hidden); err != nil {
			return nil, err
		}
		result = append(result, column)
	}
	return result, rows.Err()
}

func validateAddedColumn(ctx context.Context, tx *sql.Tx, table string, before []migrationColumn, line int) error {
	after, err := migrationColumns(ctx, tx, table)
	if err != nil {
		return err
	}
	if !validColumnExtension(before, after) {
		return migrationRefused("migration_not_additive", line)
	}
	added := after[len(before)]
	var references int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_list(?) WHERE "from"=?`, table, added.name).Scan(&references); err != nil {
		return err
	}
	nonnullDefault := added.defaultValue.Valid && !strings.EqualFold(added.defaultValue.String, "NULL")
	if references != 0 && nonnullDefault {
		return migrationRefused("migration_not_additive", line)
	}
	return nil
}

func validColumnExtension(before, after []migrationColumn) bool {
	if len(before) == 0 || len(after) != len(before)+1 || !slices.Equal(before, after[:len(before)]) {
		return false
	}
	added := after[len(before)]
	if added.pk != 0 || added.hidden == 3 || !migrationConstantDefault(added.defaultValue) {
		return false
	}
	return added.notNull == 0 || added.defaultValue.Valid && !strings.EqualFold(added.defaultValue.String, "NULL")
}

// Empty replay tables do not exercise SQLite's populated-table ADD restrictions.
func migrationConstantDefault(value sql.NullString) bool {
	if !value.Valid {
		return true
	}
	entries, err := schemaDDLEntries("SELECT "+value.String, false)
	if err != nil || len(entries) != 1 {
		return false
	}
	tokens := entries[0].tokens[1:]
	if len(tokens) == 2 && (tokens[0].text == "+" || tokens[0].text == "-") {
		return schemaNumber.FindString(tokens[1].text) == tokens[1].text
	}
	if len(tokens) != 1 {
		return false
	}
	text := tokens[0].text
	if strings.EqualFold(text, "NULL") || strings.EqualFold(text, "TRUE") || strings.EqualFold(text, "FALSE") {
		return true
	}
	if strings.HasPrefix(text, "'") || strings.HasPrefix(text, `"`) || strings.HasPrefix(strings.ToUpper(text), "X'") {
		return true
	}
	return schemaNumber.FindString(text) == text
}
