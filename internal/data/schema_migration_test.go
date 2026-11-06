package data

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func migrationFixture(t *testing.T, source string) (SchemaInitializer, []CatalogRow) {
	t.Helper()
	initializer, err := CompileSchemaFile(t.Context(), "main", "v1", []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := InitializerCatalog(t.Context(), initializer)
	if err != nil {
		t.Fatal(err)
	}
	return initializer, catalog
}

func compileTestMigration(t *testing.T, source, artifact string) AdditiveMigration {
	t.Helper()
	initializer, catalog := migrationFixture(t, source)
	m, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte(artifact))
	if err != nil {
		t.Fatal(err)
	}
	if m.Destination.Marker != "" || m.Source != initializer.Definition || m.Destination.Database != "main" {
		t.Fatalf("unexpected definitions: %+v", m)
	}
	m.Destination.Marker = "v2"
	return m
}

func requireMigrationError(t *testing.T, err error, code string, line int) {
	t.Helper()
	var refusal *MigrationError
	if !errors.As(err, &refusal) || refusal.Code != code || refusal.Line != line {
		t.Fatalf("got %v, want %s line %d", err, code, line)
	}
}

func TestMigrationRefusesConditionalCreate(t *testing.T) {
	initializer, rows := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	for _, statement := range []string{"CREATE TABLE IF NOT EXISTS u(x);", "CREATE VIEW IF NOT EXISTS v AS SELECT x FROM t;", "CREATE INDEX IF NOT EXISTS i ON t(x);"} {
		_, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, rows, []byte("-- header\n\n"+statement))
		requireMigrationError(t, err, "migration_not_additive", 3)
	}
}

func TestMigrationCatalogDeltaRejectsHiddenChanges(t *testing.T) {
	before := []CatalogRow{{Type: "table", Name: "t", TableName: "t", SQL: str("CREATE TABLE t(x TEXT)")}}
	tests := []struct {
		name      string
		after     []CatalogRow
		statement migrationStatement
	}{
		{"no-op", before, migrationStatement{class: CreateTable, name: "u", table: "u"}},
		{"two-additions", append(append([]CatalogRow{}, before...), CatalogRow{Type: "table", Name: "u", TableName: "u", SQL: str("CREATE TABLE u(y)")}, CatalogRow{Type: "view", Name: "v", TableName: "v", SQL: str("CREATE VIEW v AS SELECT 1")}), migrationStatement{class: CreateTable, name: "u", table: "u"}},
		{"drop", nil, migrationStatement{class: AddColumn, name: "t", table: "t"}},
		{"wrong-target", []CatalogRow{{Type: "table", Name: "t", TableName: "t", SQL: str("CREATE TABLE t(x INTEGER)")}}, migrationStatement{class: AddColumn, name: "u", table: "u"}},
		{"internal-change", append(append([]CatalogRow{}, before...), CatalogRow{Type: "table", Name: "brine_hidden", TableName: "brine_hidden", SQL: str("CREATE TABLE brine_hidden(x)")}), migrationStatement{class: CreateTable, name: "u", table: "u"}},
	}
	for _, test := range tests {
		if validateMigrationDelta(before, test.after, test.statement) == nil {
			t.Fatal("accepted non-additive catalog delta")
		}
	}
}

func TestMigrationAddColumnConstraints(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	for _, column := range []string{"y INTEGER PRIMARY KEY", "y TEXT UNIQUE", "y TEXT NOT NULL", "y TEXT NOT NULL DEFAULT NULL", "y TEXT DEFAULT CURRENT_TIMESTAMP", "y TEXT DEFAULT (lower('x'))", "y TEXT REFERENCES t(x) DEFAULT 'x'", "y TEXT GENERATED ALWAYS AS (x) STORED"} {
		t.Run(column, func(t *testing.T) {
			_, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte("ALTER TABLE t ADD COLUMN "+column+";"))
			requireMigrationError(t, err, "migration_not_additive", 1)
		})
	}
}

func TestMigrationAcceptedClasses(t *testing.T) {
	cases := []struct {
		name, sql string
		classes   []StatementClass
	}{
		{"table", "CREATE TABLE u(id INTEGER PRIMARY KEY, value TEXT UNIQUE) STRICT;", []StatementClass{CreateTable}},
		{"without-rowid", "CREATE TABLE u(id TEXT PRIMARY KEY) WITHOUT ROWID;", []StatementClass{CreateTable}},
		{"view", "CREATE VIEW v(value) AS SELECT x FROM t;", []StatementClass{CreateView}},
		{"index", "CREATE INDEX i ON t(x) WHERE x IS NOT NULL;", []StatementClass{CreateIndex}},
		{"unique-new", "CREATE TABLE u(x); CREATE UNIQUE INDEX i ON u(x);", []StatementClass{CreateTable, CreateUniqueIndex}},
		{"add", "ALTER TABLE t ADD COLUMN y TEXT;", []StatementClass{AddColumn}},
		{"constant", "ALTER TABLE t ADD y INTEGER NOT NULL DEFAULT -2;", []StatementClass{AddColumn}},
		{"fk-null", "CREATE TABLE u(id INTEGER PRIMARY KEY);ALTER TABLE t ADD y INTEGER REFERENCES u(id) DEFAULT NULL;", []StatementClass{CreateTable, AddColumn}},
		{"quoted", "CREATE TABLE \"odd\"\" name\"(x);CREATE INDEX `i space` ON \"odd\"\" name\"(x);ALTER TABLE [t] ADD [new name] TEXT DEFAULT 'a; -- /*';", []StatementClass{CreateTable, CreateIndex, AddColumn}},
	}
	for _, test := range cases {
		m := compileTestMigration(t, "CREATE TABLE t(x TEXT);", test.sql)
		if !reflect.DeepEqual(m.Classes, test.classes) {
			t.Fatalf("classes %v, want %v", m.Classes, test.classes)
		}
	}
}

func TestMigrationRefusedClassesAndLines(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	cases := []string{
		"CREATE TEMP TABLE u(x);", "CREATE TEMPORARY VIEW v AS SELECT 1;", "CREATE VIRTUAL TABLE u USING fts5(x);",
		"CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT 1; END;", "DROP TABLE t;", "ALTER TABLE t RENAME TO u;", "ALTER TABLE t DROP COLUMN x;",
		"INSERT INTO t VALUES('x');", "UPDATE t SET x='y';", "DELETE FROM t;", "PRAGMA user_version=1;", "ATTACH ':memory:' AS other;", "VACUUM;", "BEGIN;", "COMMIT;", "ROLLBACK;", "SAVEPOINT x;", "REINDEX;", "ANALYZE;",
		"CREATE TABLE main.u(x);", "CREATE INDEX main.i ON t(x);", "ALTER TABLE main.t ADD y TEXT;", "CREATE TABLE u AS SELECT * FROM t;",
		"CREATE TABLE BrInE_hidden(x);", "CREATE VIEW \"_LiTestream_hidden\" AS SELECT 1;", "CREATE INDEX sqlite_hidden ON t(x);", "ALTER TABLE brine_schema_marker ADD y TEXT;",
		"CREATE INDEX i ON brine_schema_marker(marker);", "CREATE UNIQUE INDEX i ON t(x);", "CREATE TABLE u(x);CREATE UNIQUE INDEX i ON t(x);",
	}
	for _, statement := range cases {
		t.Run(statement, func(t *testing.T) {
			_, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte("-- header\n\n"+statement))
			requireMigrationError(t, err, "migration_not_additive", 3)
		})
	}
}

func TestMigrationReplayMustMatchExactSource(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	for _, rows := range [][]CatalogRow{nil, {{Type: "table", Name: "wrong", TableName: "wrong", SQL: catalog[0].SQL}}} {
		source := initializer.Definition
		_, source.CatalogSHA256, _ = CatalogFingerprint(rows)
		_, err := CompileAdditiveMigration(t.Context(), "main", source, rows, []byte("CREATE TABLE u(x);"))
		requireMigrationError(t, err, "migration_source_unreplayable", 0)
	}
	source := initializer.Definition
	source.CatalogSHA256 = strings.Repeat("a", 64)
	_, err := CompileAdditiveMigration(t.Context(), "main", source, catalog, []byte("CREATE TABLE u(x);"))
	requireMigrationError(t, err, "migration_source_unreplayable", 0)
}

func TestMigrationArtifactBounds(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	for _, artifact := range []string{"", "CREATE TABLE u(x)", ";", "CREATE TABLE u(x);;", "CREATE TABLE u(x);\x00", "CREATE TABLE u(x);\xff", "--" + strings.Repeat("x", maxCatalogBytes), strings.Repeat("CREATE TABLE u(x);", 129)} {
		if _, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte(artifact)); err == nil {
			t.Fatalf("accepted invalid/bounded artifact of %d bytes", len(artifact))
		}
	}
	var artifact strings.Builder
	for i := range 128 {
		fmt.Fprintf(&artifact, "CREATE TABLE u%d(x);", i)
	}
	if _, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte(artifact.String())); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationCanonicalDestination(t *testing.T) {
	source := "CREATE TABLE t(x TEXT);"
	for _, column := range []string{"y", "y TEXT", "y INTEGER NOT NULL DEFAULT 2", "y BLOB DEFAULT X'AB'", "y REAL DEFAULT 1.2e-3"} {
		m := compileTestMigration(t, source, "ALTER TABLE t ADD "+column+";")
		full, err := CompileSchemaFile(t.Context(), "main", "v2", []byte("CREATE TABLE t(x TEXT,"+column+");"))
		if err != nil {
			t.Fatal(err)
		}
		if m.Destination != full.Definition {
			t.Fatalf("catalog mismatch: migration %s, schema %s", m.Destination.CatalogSHA256, full.Definition.CatalogSHA256)
		}
	}
}

func TestMigrationViewNamesPreserved(t *testing.T) {
	for _, view := range []string{"CREATE VIEW v AS SELECT x+1 FROM t;", "CREATE VIEW v AS SELECT 'a'/* gap */||'b' FROM t;", "CREATE VIEW v AS SELECT x + 1 AS n FROM t;"} {
		m := compileTestMigration(t, "CREATE TABLE t(x TEXT);", view)
		before := schemaSemantics(t, "CREATE TABLE t(x TEXT);"+view, "INSERT INTO t VALUES('2')")
		after := schemaSemantics(t, "CREATE TABLE t(x TEXT);"+strings.Join(m.Statements, ";"), "INSERT INTO t VALUES('2')")
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("changed view columns: before %#v, after %#v", before, after)
		}
	}
}

func TestMigrationCatalogGuardRefusesSequenceSideEffect(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	entries, err := schemaDDLEntries("CREATE TABLE u(id INTEGER PRIMARY KEY AUTOINCREMENT);", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := classifyMigration(entries[0]); err != nil {
		t.Fatal("expected token classification to admit CREATE TABLE", err)
	}
	_, err = CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte(entries[0].statement+";"))
	requireMigrationError(t, err, "migration_not_additive", 1)
}

func TestMigrationReplaysExistingReservedNamesWithoutTargetingThem(t *testing.T) {
	compileTestMigration(t, "CREATE TABLE brine_existing(x TEXT);", "CREATE TABLE u(x TEXT);")
}

func TestMigrationForeignKeyDefaultOnEmptyReplay(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE p(id INTEGER PRIMARY KEY);CREATE TABLE t(x TEXT);")
	_, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte("ALTER TABLE t ADD p INTEGER REFERENCES p(id) DEFAULT 1;"))
	requireMigrationError(t, err, "migration_not_additive", 1)
}

func TestMigrationKeepsExactCatalogText(t *testing.T) {
	m := compileTestMigration(t, `CREATE TABLE "t"(x TEXT);`, `ALTER TABLE "t" ADD y TEXT;`)
	full, err := CompileSchemaFile(t.Context(), "main", "v2", []byte("CREATE TABLE t(x TEXT,y TEXT);"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Destination.CatalogSHA256 == full.Definition.CatalogSHA256 {
		t.Fatal("rewrote quoted source text instead of retaining exact catalog")
	}
}

func TestMigrationReportsLaterStatementLine(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	_, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte("-- header\nCREATE TABLE u(x);\n\n-- not DDL\nDELETE FROM t;"))
	requireMigrationError(t, err, "migration_not_additive", 5)
}

func TestMigrationRawByteBoundary(t *testing.T) {
	initializer, catalog := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	artifact := "CREATE TABLE u(x);/*"
	artifact += strings.Repeat("x", maxCatalogBytes-len(artifact)-2) + "*/"
	if _, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte(artifact)); err != nil {
		t.Fatal("refused exact raw byte bound", err)
	}
	_, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, catalog, []byte(artifact+" "))
	requireMigrationError(t, err, "migration_not_additive", 1)
}

func TestMigrationAddUntypedColumn(t *testing.T) {
	compileTestMigration(t, "CREATE TABLE t(x TEXT);", "ALTER TABLE t ADD y;")
}
