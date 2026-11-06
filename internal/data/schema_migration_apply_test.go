package data

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func migrationCandidate(t *testing.T, initializer SchemaInitializer, file bool) *sql.DB {
	t.Helper()
	name := ":memory:"
	if file {
		name = filepath.Join(t.TempDir(), "candidate.sqlite")
	}
	db, err := sql.Open("sqlite", name+"?_pragma=foreign_keys(ON)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := applyInitializer(t.Context(), tx, initializer); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db
}

func applyTestMigration(t *testing.T, db *sql.DB, m AdditiveMigration) error {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ApplyAdditiveMigration(t.Context(), tx, m); err != nil {
		return err
	}
	return tx.Commit()
}

func candidateObservation(t *testing.T, db *sql.DB, definition SQLiteSchemaDefinition) SQLiteSchemaObservation {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	return ObserveSQLiteSchemaTransaction(t.Context(), tx, "main", []SQLiteSchemaDefinition{definition})
}

func TestMigrationApplyKeepsRowsAndCommitsMarker(t *testing.T) {
	source := "CREATE TABLE t(x TEXT);"
	initializer, _ := migrationFixture(t, source)
	m := compileTestMigration(t, source, "ALTER TABLE t ADD y TEXT NOT NULL DEFAULT 'new';CREATE INDEX i ON t(x);CREATE VIEW v AS SELECT x||y FROM t;")
	for _, file := range []bool{false, true} {
		db := migrationCandidate(t, initializer, file)
		if file {
			migrationExec(t, db, "PRAGMA journal_mode=WAL")
		}
		migrationExec(t, db, "INSERT INTO t(rowid,x) VALUES(2,'a'),(1000000001,'b')")
		before := schemaQuery(t, db, "SELECT rowid,x FROM t ORDER BY rowid")
		if err := applyTestMigration(t, db, m); err != nil {
			t.Fatal(err)
		}
		after := schemaQuery(t, db, "SELECT rowid,x FROM t ORDER BY rowid")
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("rows changed: %#v -> %#v", before, after)
		}
		var count int
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM t WHERE y='new'").Scan(&count); err != nil || count != 2 {
			t.Fatalf("default missing: %d, %v", count, err)
		}
		observed := candidateObservation(t, db, m.Destination)
		if observed.State != VerifiedSchema || observed.Marker != "v2" {
			t.Fatalf("destination not observed: %+v", observed)
		}
	}
}

func migrationExec(t *testing.T, db *sql.DB, statement string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationDataCheckRollsBackEarlierDDL(t *testing.T) {
	source := "CREATE TABLE t(x INTEGER);"
	initializer, _ := migrationFixture(t, source)
	m := compileTestMigration(t, source, "CREATE TABLE u(x);ALTER TABLE t ADD y INTEGER DEFAULT -1 CHECK(y>0);")
	for _, file := range []bool{false, true} {
		db := migrationCandidate(t, initializer, file)
		migrationExec(t, db, "INSERT INTO t VALUES(7)")
		before := schemaQuery(t, db, "SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY rowid")
		requireMigrationError(t, applyTestMigration(t, db, m), "migration_data_refused", 0)
		if got := schemaQuery(t, db, "SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY rowid"); !reflect.DeepEqual(before, got) {
			t.Fatal("partial DDL survived owner rollback")
		}
		if got := candidateObservation(t, db, initializer.Definition); got.State != VerifiedSchema || got.Marker != "v1" {
			t.Fatalf("source marker changed: %+v", got)
		}
		var x int
		if err := db.QueryRowContext(t.Context(), "SELECT x FROM t").Scan(&x); err != nil || x != 7 {
			t.Fatalf("data changed: %d %v", x, err)
		}
	}
}

func TestMigrationForeignKeyCheckRollsBackMarker(t *testing.T) {
	source := "CREATE TABLE p(id INTEGER PRIMARY KEY);CREATE TABLE t(x INTEGER REFERENCES p(id));"
	initializer, _ := migrationFixture(t, source)
	m := compileTestMigration(t, source, "CREATE TABLE u(x);")
	db := migrationCandidate(t, initializer, false)
	migrationExec(t, db, "PRAGMA foreign_keys=OFF")
	migrationExec(t, db, "INSERT INTO t VALUES(10)")
	migrationExec(t, db, "PRAGMA foreign_keys=ON")
	before := schemaQuery(t, db, "SELECT * FROM brine_schema_marker")
	requireMigrationError(t, applyTestMigration(t, db, m), "migration_data_refused", 0)
	if after := schemaQuery(t, db, "SELECT * FROM brine_schema_marker"); !reflect.DeepEqual(before, after) {
		t.Fatal("marker survived failed foreign-key check")
	}
	if len(schemaQuery(t, db, "SELECT name FROM sqlite_schema WHERE name='u'")) != 1 {
		t.Fatal("DDL survived failed foreign-key check")
	}
}

func TestMigrationCandidateRefusals(t *testing.T) {
	source := "CREATE TABLE t(x INTEGER);"
	initializer, _ := migrationFixture(t, source)
	m := compileTestMigration(t, source, "ALTER TABLE t ADD y TEXT;")
	for _, test := range []struct{ name, alter string }{
		{"marker", "UPDATE brine_schema_marker SET marker='other'"},
		{"catalog", "CREATE TABLE foreign_table(x)"},
		{"marker-structure", "ALTER TABLE brine_schema_marker ADD other TEXT"},
		{"marker-trigger", "CREATE TRIGGER tr AFTER UPDATE ON brine_schema_marker BEGIN SELECT 1;END"},
		{"litestream-structure", "CREATE TABLE _litestream_lock(other TEXT)"},
		{"foreign-keys-off", "PRAGMA foreign_keys=OFF"},
	} {
		db := migrationCandidate(t, initializer, false)
		migrationExec(t, db, test.alter)
		before := schemaQuery(t, db, "SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY rowid")
		requireMigrationError(t, applyTestMigration(t, db, m), "migration_data_refused", 0)
		if after := schemaQuery(t, db, "SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY rowid"); !reflect.DeepEqual(before, after) {
			t.Fatal("refused candidate changed")
		}
	}
}

func TestMigrationApplyPreservesInternalCatalog(t *testing.T) {
	source := "CREATE TABLE t(x TEXT);"
	initializer, _ := migrationFixture(t, source)
	db := migrationCandidate(t, initializer, false)
	migrationExec(t, db, "CREATE TABLE _litestream_seq (id INTEGER PRIMARY KEY, seq INTEGER)")
	migrationExec(t, db, "CREATE TABLE _litestream_lock (id INTEGER)")
	migrationExec(t, db, "INSERT INTO _litestream_seq VALUES(1,42)")
	m := compileTestMigration(t, source, "CREATE TABLE u(x TEXT UNIQUE);")
	if err := applyTestMigration(t, db, m); err != nil {
		t.Fatal(err)
	}
	var seq int
	if err := db.QueryRowContext(t.Context(), "SELECT seq FROM _litestream_seq").Scan(&seq); err != nil || seq != 42 {
		t.Fatal("internal data changed", err)
	}
}

func TestMigrationApplyRequiresDestinationMatch(t *testing.T) {
	initializer, _ := migrationFixture(t, "CREATE TABLE t(x TEXT);")
	m := compileTestMigration(t, "CREATE TABLE t(x TEXT);", "ALTER TABLE t ADD y TEXT;")
	db := migrationCandidate(t, initializer, false)
	for _, destination := range []SQLiteSchemaDefinition{
		{Database: "main", CatalogSHA256: m.Destination.CatalogSHA256},
		{Database: "main", Marker: "v1", CatalogSHA256: m.Destination.CatalogSHA256},
		{Database: "other", Marker: "v2", CatalogSHA256: m.Destination.CatalogSHA256},
		{Database: "main", Marker: "v2", CatalogSHA256: strings.Repeat("a", 64)},
	} {
		candidate := m
		candidate.Destination = destination
		requireMigrationError(t, applyTestMigration(t, db, candidate), "migration_data_refused", 0)
	}
}

func TestMigrationIntegrityFailureKeepsCandidate(t *testing.T) {
	source := "CREATE TABLE t(x INTEGER CHECK(x>0));"
	initializer, _ := migrationFixture(t, source)
	m := compileTestMigration(t, source, "CREATE TABLE u(x);")
	db := migrationCandidate(t, initializer, true)
	migrationExec(t, db, "PRAGMA ignore_check_constraints=ON")
	migrationExec(t, db, "INSERT INTO t VALUES(-1)")
	migrationExec(t, db, "PRAGMA ignore_check_constraints=OFF")
	requireMigrationError(t, applyTestMigration(t, db, m), "migration_data_refused", 0)
	var marker string
	if err := db.QueryRowContext(t.Context(), "SELECT marker FROM brine_schema_marker").Scan(&marker); err != nil || marker != "v1" {
		t.Fatal("failed integrity changed marker", err)
	}
}
