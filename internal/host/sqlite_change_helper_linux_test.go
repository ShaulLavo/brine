//go:build linux

package host

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"golang.org/x/sys/unix"
)

func init() {
	if SQLiteChangeHelperRequested(os.Args[1:]) {
		os.Exit(RunSQLiteChangeHelper(context.Background(), os.Stdin, os.Stdout))
	}
}

func sqliteChangeTestLimits() sqliteChangeLimits {
	return sqliteChangeLimits{InputDBBytes: 32 << 20, InputWALBytes: 32 << 20, PrivateSHMBytes: 32 << 20, ConstructionBytes: (96 << 20) + 8192, SourceBytes: 32 << 20, CandidateBytes: 32 << 20, JournalBytes: 32 << 20, MemoryBytes: 4 << 30, FreeFloorBytes: 4 << 30}
}

func sqliteChangeMigration(t *testing.T, path string) data.AdditiveMigration {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	source, err := data.CompileSchemaFile(t.Context(), "main", "v1", []byte("CREATE TABLE items (name TEXT);"))
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{source.Statements[0], data.MarkerTableSQL} {
		if _, err = db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Exec("INSERT INTO brine_schema_marker VALUES(1,?,?)", source.Definition.Marker, source.Definition.CatalogSHA256); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO items(rowid,name) VALUES(7,'seven'),(1000000,'sparse')"); err != nil {
		t.Fatal(err)
	}
	rows, err := data.InitializerCatalog(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	migration, err := data.CompileAdditiveMigration(t.Context(), "main", source.Definition, rows, []byte("CREATE INDEX by_name ON items(name);"))
	if err != nil {
		t.Fatal(err)
	}
	migration.Destination.Marker = "v2"
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	return migration
}

func TestSQLiteChangeHelperConfinedCandidate(t *testing.T) {
	sourcePath := filepath.Join(sqliteChangePrivateDir(t), "app.sqlite")
	migration := sqliteChangeMigration(t, sourcePath)
	source, err := openPathNoFollow(filepath.Dir(sourcePath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	dir, err := openPathNoFollow(sqliteChangePrivateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	c, err := sqliteChangeCreate(dir, "app.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	before, err := os.ReadFile(sourcePath) //nolint:gosec // Owned temporary SQLite fixture.
	if err != nil {
		t.Fatal(err)
	}
	result, err := sqliteChangeLaunch(t.Context(), sqliteChangePrivateFixture(t, source, "app.sqlite"), dir, c.files, sqliteChangeHelperInput{Filename: "app.sqlite", Limits: sqliteChangeTestLimits(), Migration: migration})
	if err != nil {
		t.Fatalf("bounded helper refused: %+v %v", result, err)
	}
	after, err := os.ReadFile(sourcePath) //nolint:gosec // Owned temporary SQLite fixture.
	if err != nil || string(before) != string(after) {
		t.Fatal("source changed", err)
	}
	info, statErr := c.files[0].file.Stat()
	sourceInfo, sourceErr := os.Stat(sourcePath)
	if statErr != nil || sourceErr != nil || info.Size() <= sourceInfo.Size()*11/10 {
		t.Fatal("index-growth fixture did not exceed ten percent", statErr, sourceErr)
	}
	if err = c.removeJournal(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir.Name(), "app.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var rowid int64
	if err = db.QueryRow("SELECT rowid FROM items WHERE name='sparse'").Scan(&rowid); err != nil || rowid != 1000000 {
		t.Fatalf("sparse rowid changed to %d: %v", rowid, err)
	}
}

func TestSQLiteChangeHelperClosedArgv(t *testing.T) {
	for _, args := range [][]string{nil, {"host", "serve"}, {sqliteChangeHelperArg, "extra"}, {"__sqlite-change-helper"}} {
		if SQLiteChangeHelperRequested(args) {
			t.Fatal(args)
		}
	}
	if !SQLiteChangeHelperRequested([]string{sqliteChangeHelperArg}) {
		t.Fatal("fixed helper missing")
	}
	if RunSQLiteChangeHelper(t.Context(), strings.NewReader(`{"limits":{}}`), os.Stdout) == 0 {
		t.Fatal("missing inherited capabilities admitted")
	}
}

func TestSQLiteChangeTreeAnchoredAbsence(t *testing.T) {
	root := sqliteChangePrivateDir(t)
	b := sqliteChangeTestBinding(t, root)
	tree, err := openSQLiteSwapTree(b, strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.close() }()
	p, err := tree.parent("staged")
	if err != nil || p.Absence == nil || p.Absence.From != "sqlite-changes" {
		t.Fatal(p, err)
	}
	if err = tree.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, err = tree.parent("staged")
	if err != nil || p.Absence != nil || p.Directory.Inode == 0 {
		t.Fatal(p, err)
	}
}

func sqliteChangeTestBinding(t *testing.T, root string) data.SQLiteDatabaseBinding {
	t.Helper()
	inc := data.AppIncarnationID(strings.Repeat("1", 32))
	id := data.DatabaseID(strings.Repeat("2", 32))
	relative, err := data.RelativeDirectory(inc, id)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(root, relative), 0700); err != nil {
		t.Fatal(err)
	}
	return data.SQLiteDatabaseBinding{Root: data.PersistentRoot(root), RelativeDirectory: relative, IncarnationID: inc, DatabaseID: id, Name: "main", Filename: "app.sqlite"}
}

func TestSQLiteChangeTreeNoReplace(t *testing.T) {
	root := sqliteChangePrivateDir(t)
	b := sqliteChangeTestBinding(t, root)
	tree, err := openSQLiteSwapTree(b, strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.close() }()
	if err = tree.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	parent := tree.dirs[tree.branch("preserved")]
	if err = unix.Mkdirat(int(parent.Fd()), string(b.DatabaseID), 0700); err != nil {
		t.Fatal(err)
	}
	err = tree.rename(int(tree.dirs[tree.live()].Fd()), string(b.DatabaseID), int(parent.Fd()), string(b.DatabaseID), unix.RENAME_NOREPLACE)
	if !errors.Is(err, unix.EEXIST) {
		t.Fatalf("overwrote preserved: %v", err)
	}
}

func sqliteChangePrivateDir(t *testing.T) string {
	t.Helper()
	p := t.TempDir()
	if err := os.Chmod(p, 0700); err != nil { //nolint:gosec // Private directory requires traversal permission.
		t.Fatal(err)
	}
	return p
}

func sqliteChangePrivateFixture(t *testing.T, original *os.File, filename string) *sqliteChangePrivateInput {
	t.Helper()
	source := &sqliteSource{root: original, dir: original, filename: filename, members: map[string]*os.File{}, proofs: map[string]memberProof{}}
	var err error
	source.location, err = source.observeLocation()
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range sqliteSourceSuffixes {
		if err = source.retain(filename + suffix); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, f := range source.members {
			_ = f.Close()
		}
	})
	dir, err := openPathNoFollow(sqliteChangePrivateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	private, err := sqliteChangeCopyInput(t.Context(), source, dir, sqliteChangeTestLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = private.construction.close() })
	return private
}
