package data

import (
	"reflect"
	"testing"
)

func TestMigrationNestedLiteralDefaults(t *testing.T) {
	for _, test := range []struct{ column, value string }{
		{"y TEXT DEFAULT ((NULL))", "NULL"},
		{"y INTEGER NOT NULL DEFAULT ((1))", "1"},
		{"y TEXT DEFAULT (('x'))", "'x'"},
		{"y INTEGER DEFAULT (((-2)))", "-2"},
		{"y INTEGER DEFAULT (((+2)))", "2"},
		{"y INTEGER REFERENCES p(id) DEFAULT (((NULL)))", "NULL"},
	} {
		t.Run(test.column, func(t *testing.T) { testMigrationNestedLiteral(t, test.column, test.value) })
	}
}

func testMigrationNestedLiteral(t *testing.T, column, value string) {
	t.Helper()
	source := "CREATE TABLE p(id INTEGER PRIMARY KEY);CREATE TABLE t(x TEXT);"
	initializer, rows := migrationFixture(t, source)
	db := migrationCandidate(t, initializer, false)
	migrationExec(t, db, "INSERT INTO t VALUES('kept')")
	migrationExec(t, db, "ALTER TABLE t ADD "+column)
	t.Log("SQLite accepted the exact ADD COLUMN on a populated table")
	m, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, rows, []byte("ALTER TABLE t ADD "+column+";"))
	if err != nil {
		t.Fatalf("refused constant default supported by populated SQLite: %v", err)
	}
	full, err := CompileSchemaFile(t.Context(), "main", "v2", []byte("CREATE TABLE p(id INTEGER PRIMARY KEY);CREATE TABLE t(x TEXT,"+column+");"))
	if err != nil {
		t.Fatal(err)
	}
	m.Destination.Marker = "v2"
	if m.Destination != full.Definition {
		t.Fatalf("canonical full schema mismatch: %+v != %+v", m.Destination, full.Definition)
	}
	candidate := migrationCandidate(t, initializer, true)
	migrationExec(t, candidate, "INSERT INTO t(rowid,x) VALUES(17,'kept')")
	before := schemaQuery(t, candidate, "SELECT rowid,x FROM t")
	if err := applyTestMigration(t, candidate, m); err != nil {
		t.Fatal(err)
	}
	if after := schemaQuery(t, candidate, "SELECT rowid,x FROM t"); !reflect.DeepEqual(before, after) {
		t.Fatal("original row changed")
	}
	var got string
	if err := candidate.QueryRowContext(t.Context(), "SELECT quote(y) FROM t").Scan(&got); err != nil || got != value {
		t.Fatalf("default %q, want %q: %v", got, value, err)
	}
	if observed := candidateObservation(t, candidate, full.Definition); observed.State != VerifiedSchema || observed.Marker != "v2" {
		t.Fatalf("destination not verified: %+v", observed)
	}
}

func TestMigrationNestedDefaultRefusals(t *testing.T) {
	initializer, rows := migrationFixture(t, "CREATE TABLE p(id INTEGER PRIMARY KEY);CREATE TABLE t(x TEXT);")
	for _, column := range []string{
		"y TEXT NOT NULL DEFAULT (((NULL)))",
		"y INTEGER REFERENCES p(id) DEFAULT (((1)))",
		"y INTEGER DEFAULT ((1)+(1))",
		"y INTEGER DEFAULT (((1+1)))",
		"y TEXT DEFAULT ((lower('x')))",
		"y TEXT DEFAULT ((CURRENT_DATE))",
		"y TEXT DEFAULT ((CURRENT_TIMESTAMP))",
		"y TEXT GENERATED ALWAYS AS (x) STORED",
	} {
		t.Run(column, func(t *testing.T) {
			_, err := CompileAdditiveMigration(t.Context(), "main", initializer.Definition, rows, []byte("ALTER TABLE t ADD "+column+";"))
			requireMigrationError(t, err, "migration_not_additive", 1)
		})
	}
}
