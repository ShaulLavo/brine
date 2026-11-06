package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type StatementClass string

const (
	CreateTable       StatementClass = "create_table"
	CreateView        StatementClass = "create_view"
	CreateIndex       StatementClass = "create_index"
	CreateUniqueIndex StatementClass = "create_unique_index"
	AddColumn         StatementClass = "add_column"
)

type AdditiveMigration struct {
	Database    DatabaseName           `json:"database"`
	Source      SQLiteSchemaDefinition `json:"source"`
	Destination SQLiteSchemaDefinition `json:"destination"`
	Statements  []string               `json:"statements"`
	Classes     []StatementClass       `json:"classes"`
	Catalog     []CatalogRow           `json:"catalog"`
}

type MigrationError struct {
	Code string
	Line int
}

func (e *MigrationError) Error() string {
	if e.Line != 0 {
		return fmt.Sprintf("%s at line %d", e.Code, e.Line)
	}
	return e.Code
}

func migrationRefused(code string, line int) error { return &MigrationError{Code: code, Line: line} }

// CompileAdditiveMigration executes only against a private in-memory replay.
// Destination.Marker remains empty until the store matches a declared definition.
func CompileAdditiveMigration(ctx context.Context, database DatabaseName, source SQLiteSchemaDefinition, rows []CatalogRow, raw []byte) (AdditiveMigration, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	entries, err := schemaDDLEntries(string(raw), true)
	if err != nil {
		return AdditiveMigration{}, migrationParseError(err)
	}
	if source.Database != database || !namePattern.MatchString(string(database)) || !ValidMarker(source.Marker) || source.Marker == EmptyMarker || !ValidCatalogHash(source.CatalogSHA256) {
		return AdditiveMigration{}, migrationRefused("migration_source_unreplayable", 0)
	}
	sourceEntries, err := migrationSourceEntries(rows, source.CatalogSHA256)
	if err != nil {
		return AdditiveMigration{}, err
	}
	return compileMigrationEntries(ctx, database, source, sourceEntries, entries)
}

func migrationParseError(err error) error {
	var e *SchemaError
	if errors.As(err, &e) {
		return migrationRefused("migration_not_additive", e.Line)
	}
	return err
}

func migrationSourceEntries(rows []CatalogRow, expected string) ([]schemaEntry, error) {
	_, hash, err := CatalogFingerprint(rows)
	if err != nil || hash != expected || hash == EmptyCatalogSHA256 {
		return nil, migrationRefused("migration_source_unreplayable", 0)
	}
	ordered := slices.Clone(rows)
	ranks := map[string]int{"table": 1, "index": 2, "view": 3}
	slices.SortStableFunc(ordered, func(a, b CatalogRow) int { return ranks[a.Type] - ranks[b.Type] })
	entries := make([]schemaEntry, 0, len(rows))
	for _, row := range ordered {
		if ranks[row.Type] == 0 {
			return nil, migrationRefused("migration_source_unreplayable", 0)
		}
		entry, err := migrationSourceEntry(row)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func migrationSourceEntry(row CatalogRow) (schemaEntry, error) {
	if row.SQL == nil {
		return schemaEntry{}, migrationRefused("migration_source_unreplayable", 0)
	}
	entries, err := schemaEntries(*row.SQL, false)
	if err != nil || len(entries) != 1 {
		return schemaEntry{}, migrationRefused("migration_source_unreplayable", 0)
	}
	entry := entries[0]
	entry.statement = *row.SQL
	entry.original = *row.SQL
	return entry, nil
}

func compileMigrationEntries(ctx context.Context, database DatabaseName, source SQLiteSchemaDefinition, sourceEntries, entries []schemaEntry) (AdditiveMigration, error) {
	db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(ON)&_txlock=immediate")
	if err != nil {
		return AdditiveMigration{}, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return AdditiveMigration{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := replayMigrationSource(ctx, tx, sourceEntries, source.CatalogSHA256); err != nil {
		return AdditiveMigration{}, err
	}
	classes, err := runMigrationEntries(ctx, tx, entries)
	if err != nil {
		return AdditiveMigration{}, err
	}
	combined := slices.Concat(sourceEntries, entries)
	_, preserved, err := preserveViewColumns(ctx, tx, combined)
	if err != nil {
		return AdditiveMigration{}, migrationRefused("migration_not_additive", entries[len(entries)-1].line)
	}
	if preserved {
		return compileMigrationEntries(ctx, database, source, sourceEntries, combined[len(sourceEntries):])
	}
	catalog, err := initializerCatalogRows(ctx, tx)
	if err != nil {
		return AdditiveMigration{}, migrationRefused("migration_not_additive", entries[len(entries)-1].line)
	}
	_, hash, err := CatalogFingerprint(catalog)
	if err != nil || hash == source.CatalogSHA256 || finishInitializer(ctx, tx, "compiler", hash) != nil {
		return AdditiveMigration{}, migrationRefused("migration_not_additive", entries[len(entries)-1].line)
	}
	statements := make([]string, len(entries))
	for i, entry := range entries {
		statements[i] = entry.statement
	}
	return AdditiveMigration{Database: database, Source: source, Destination: SQLiteSchemaDefinition{Database: database, CatalogSHA256: hash}, Statements: statements, Classes: classes, Catalog: catalog}, nil
}

func replayMigrationSource(ctx context.Context, tx *sql.Tx, entries []schemaEntry, expected string) error {
	for _, entry := range entries {
		if _, err := tx.ExecContext(ctx, entry.statement); err != nil {
			return migrationRefused("migration_source_unreplayable", 0)
		}
	}
	hash, err := initializerCatalog(ctx, tx)
	if err != nil || hash != expected {
		return migrationRefused("migration_source_unreplayable", 0)
	}
	return nil
}

func runMigrationEntries(ctx context.Context, tx *sql.Tx, entries []schemaEntry) ([]StatementClass, error) {
	created := map[string]bool{}
	classes := make([]StatementClass, 0, len(entries))
	for _, entry := range entries {
		statement, err := classifyMigration(entry)
		if err != nil {
			return nil, err
		}
		if statement.class == CreateUniqueIndex && !created[sqliteIdentifierKey(statement.table)] {
			return nil, migrationRefused("migration_not_additive", entry.line)
		}
		if err := executeMigrationStatement(ctx, tx, entry, statement); err != nil {
			return nil, err
		}
		if statement.class == CreateTable {
			created[sqliteIdentifierKey(statement.name)] = true
		}
		classes = append(classes, statement.class)
	}
	return classes, nil
}

// ApplyAdditiveMigration accepts only a caller-owned private candidate transaction.
// The caller begins it immediately with foreign_keys=ON, rolls back on any error,
// and commits only after success. This function never opens a database path.
func ApplyAdditiveMigration(ctx context.Context, tx *sql.Tx, m AdditiveMigration) error {
	if !validMigrationDestination(m) {
		return migrationRefused("migration_data_refused", 0)
	}
	var foreignKeys int
	if err := tx.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		return migrationRefused("migration_data_refused", 0)
	}
	observed := ObserveSQLiteSchemaTransaction(ctx, tx, m.Database, []SQLiteSchemaDefinition{m.Source})
	if observed.State != VerifiedSchema {
		return migrationRefused("migration_data_refused", 0)
	}
	entries, err := appliedMigrationEntries(m.Statements)
	if err != nil {
		return err
	}
	classes, err := runMigrationEntries(ctx, tx, entries)
	if err != nil || !slices.Equal(classes, m.Classes) {
		return migrationRefused("migration_data_refused", 0)
	}
	hash, err := migrationCandidateHash(ctx, tx)
	if err != nil || hash != m.Destination.CatalogSHA256 {
		return migrationRefused("migration_data_refused", 0)
	}
	result, err := tx.ExecContext(ctx, "UPDATE brine_schema_marker SET marker=?,catalog_sha256=? WHERE id=1 AND marker=? AND catalog_sha256=?", m.Destination.Marker, hash, m.Source.Marker, m.Source.CatalogSHA256)
	if err != nil {
		return migrationRefused("migration_data_refused", 0)
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return migrationRefused("migration_data_refused", 0)
	}
	observed = ObserveSQLiteSchemaTransaction(ctx, tx, m.Database, []SQLiteSchemaDefinition{m.Destination})
	if observed.State != VerifiedSchema {
		return migrationRefused("migration_data_refused", 0)
	}
	return migrationForeignKeys(ctx, tx)
}

func validMigrationDestination(m AdditiveMigration) bool {
	_, hash, err := CatalogFingerprint(m.Catalog)
	return err == nil && m.Database == m.Source.Database && m.Database == m.Destination.Database && ValidMarker(m.Destination.Marker) && m.Destination.Marker != EmptyMarker && m.Destination.Marker != m.Source.Marker && hash == m.Destination.CatalogSHA256 && hash != m.Source.CatalogSHA256
}

func appliedMigrationEntries(statements []string) ([]schemaEntry, error) {
	entries, err := schemaDDLEntries(strings.Join(statements, ";")+";", true)
	if err != nil || len(entries) != len(statements) {
		return nil, migrationRefused("migration_data_refused", 0)
	}
	for i := range entries {
		entries[i].statement = entries[i].original
	}
	return entries, nil
}

func migrationCandidateHash(ctx context.Context, tx *sql.Tx) (string, error) {
	rows, err := sqliteCatalogRows(ctx, tx)
	if err != nil {
		return "", err
	}
	application := slices.DeleteFunc(rows, func(row CatalogRow) bool {
		return strings.HasPrefix(row.Name, "sqlite_") || row.Name == "brine_schema_marker" || row.Name == "_litestream_seq" || row.Name == "_litestream_lock"
	})
	_, hash, err := CatalogFingerprint(application)
	return hash, err
}

func migrationForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return migrationRefused("migration_data_refused", 0)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() || rows.Err() != nil {
		return migrationRefused("migration_data_refused", 0)
	}
	return nil
}
