package data

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"
)

func TestMigrationCatalogReaderKeepsOrderAndInitializerRules(t *testing.T) {
	initializer, _ := migrationFixture(t, "CREATE TABLE z(x TEXT UNIQUE);CREATE TABLE a(x TEXT);CREATE INDEX i ON a(x);")
	db := migrationCandidate(t, initializer, false)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	raw, err := sqliteCatalogRows(t.Context(), tx)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(raw))
	for i, row := range raw {
		names[i] = row.Name
	}
	if want := []string{"z", "sqlite_autoindex_z_1", "a", "i", "brine_schema_marker"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("source order %v, want %v", names, want)
	}
	if _, err := initializerCatalogRows(t.Context(), tx); err == nil {
		t.Fatal("initializer hid an existing marker")
	}
	if _, err := tx.ExecContext(t.Context(), "DROP TABLE brine_schema_marker"); err != nil {
		t.Fatal(err)
	}
	app, err := initializerCatalogRows(t.Context(), tx)
	if err != nil {
		t.Fatal(err)
	}
	names = names[:0]
	for _, row := range app {
		names = append(names, row.Name)
	}
	if want := []string{"i", "a", "z"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("initializer sort %v, want %v", names, want)
	}
}

func TestMigrationCatalogDeltaSeesInternalAndAutoindexChanges(t *testing.T) {
	table := CatalogRow{Type: "table", Name: "t", TableName: "t", SQL: str("CREATE TABLE t(x TEXT)")}
	marker := CatalogRow{Type: "table", Name: "brine_schema_marker", TableName: "brine_schema_marker", SQL: str(MarkerTableSQL)}
	added := CatalogRow{Type: "table", Name: "u", TableName: "u", SQL: str("CREATE TABLE u(x TEXT UNIQUE)")}
	autoindex := CatalogRow{Type: "index", Name: "sqlite_autoindex_u_1", TableName: "u"}
	statement := migrationStatement{class: CreateTable, name: "u", table: "u"}
	if err := validateMigrationDelta([]CatalogRow{table, marker}, []CatalogRow{table, marker, added, autoindex}, statement); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []CatalogRow{
		{Type: "table", Name: "brine_schema_marker", TableName: "brine_schema_marker", SQL: str("CREATE TABLE brine_schema_marker(other TEXT)")},
		{Type: "table", Name: "_litestream_lock", TableName: "_litestream_lock", SQL: str("CREATE TABLE _litestream_lock(id INTEGER)")},
		{Type: "index", Name: "sqlite_autoindex_t_2", TableName: "t"},
	} {
		if err := validateMigrationDelta([]CatalogRow{table, marker}, []CatalogRow{table, changed, added, autoindex}, statement); err == nil {
			t.Fatalf("hidden change accepted: %+v", changed)
		}
	}
}

func TestMigrationAddColumnRequiresExactPrefix(t *testing.T) {
	old := migrationColumn{cid: 0, name: "x", kind: "TEXT", defaultValue: sql.NullString{Valid: true, String: "'old'"}}
	added := migrationColumn{cid: 1, name: "y", kind: "TEXT"}
	if !validColumnExtension([]migrationColumn{old}, []migrationColumn{old, added}) {
		t.Fatal("valid extension refused")
	}
	for _, columns := range [][]migrationColumn{
		{old}, {added, old}, {old, added, added},
		{{cid: 0, name: "x", kind: "INTEGER", defaultValue: old.defaultValue}, added},
		{{cid: 0, name: "x", kind: "TEXT"}, added},
		{old, {cid: 1, name: "y", kind: "TEXT", pk: 1}},
		{old, {cid: 1, name: "y", kind: "TEXT", hidden: 3}},
	} {
		if validColumnExtension([]migrationColumn{old}, columns) {
			t.Fatalf("accepted altered prefix: %#v", columns)
		}
	}
}

func TestMigrationUsesSQLiteIdentifierCaseRules(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE Ω(x TEXT);")
	_, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte("CREATE TABLE ω(x TEXT);CREATE UNIQUE INDEX i ON Ω(x);"))
	requireMigrationError(t, err, "migration_not_additive", 1)
	compileTestMigration(t, "CREATE TABLE t(x TEXT);", "CREATE TABLE NewTable(x);CREATE UNIQUE INDEX i ON NEWTABLE(x);")
}

func TestMigrationInitializerStillRefusesAlter(t *testing.T) {
	if _, err := CompileSchemaFile(t.Context(), "main", "v1", []byte("CREATE TABLE t(x TEXT);ALTER TABLE t ADD y TEXT;")); err == nil {
		t.Fatal("scanner extraction broadened initializer grammar")
	}
	for _, statement := range []string{
		"CREATE TABLE _litestream_lock (id INTEGER)",
		"CREATE TABLE _litestream_seq (id INTEGER PRIMARY KEY, seq INTEGER)",
	} {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		checkInitializerInternal(t, db, statement)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func checkInitializerInternal(t *testing.T, db *sql.DB, statement string) {
	t.Helper()
	migrationExec(t, db, statement)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := initializerCatalogRows(t.Context(), tx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("pinned internal filter changed: %#v %v", rows, err)
	}
	if _, err := tx.ExecContext(t.Context(), "ALTER TABLE _litestream_"+internalTableSuffix(statement)+" ADD other TEXT"); err != nil {
		t.Fatal(err)
	}
	if _, err := initializerCatalogRows(t.Context(), tx); err == nil {
		t.Fatal("initializer accepted malformed internal table")
	}
}

func internalTableSuffix(statement string) string {
	if statement == "CREATE TABLE _litestream_lock (id INTEGER)" {
		return "lock"
	}
	return "seq"
}

func TestMigrationSharedScannerKeepsInitializerFirstError(t *testing.T) {
	_, err := CompileSchemaFile(t.Context(), "main", "v1", []byte("INSERT INTO t VALUES(1);\n/* unfinished"))
	var schemaErr *SchemaError
	if !errors.As(err, &schemaErr) || schemaErr.Line != 1 {
		t.Fatalf("initializer error priority changed: %v", err)
	}
}
