package data

import (
	"context"
	"database/sql"
)

// Keep insertion order for replay. Fingerprinting sorts its own borrowed copy.
func sqliteCatalogRows(ctx context.Context, tx *sql.Tx) ([]CatalogRow, error) {
	catalog := []CatalogRow{}
	err := scanSQLiteCatalog(ctx, tx, true, func(row CatalogRow) error { catalog = append(catalog, row); return nil })
	return catalog, err
}

func scanSQLiteCatalog(ctx context.Context, tx *sql.Tx, sourceOrder bool, consume func(CatalogRow) error) error {
	query := "SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY type COLLATE BINARY,name COLLATE BINARY"
	if sourceOrder {
		query = "SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY rowid"
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		row, err := scanCatalogRow(rows)
		if err != nil {
			return err
		}
		if err := consume(row); err != nil {
			return err
		}
	}
	return rows.Err()
}

func scanCatalogRow(rows *sql.Rows) (CatalogRow, error) {
	var row CatalogRow
	var statement sql.NullString
	if err := rows.Scan(&row.Type, &row.Name, &row.TableName, &statement); err != nil {
		return CatalogRow{}, err
	}
	if statement.Valid {
		row.SQL = &statement.String
	}
	return row, nil
}
