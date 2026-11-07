//go:build linux

package host

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"golang.org/x/sys/unix"
)

func TestSQLiteChangeWALRefusesBeforeOutputUntilBoundedNormalization(t *testing.T) {
	for _, checkpointed := range []bool{false, true} {
		t.Run(strconv.FormatBool(checkpointed), func(t *testing.T) { sqliteChangeWALRefusal(t, checkpointed) })
	}
}
func sqliteChangeWALRefusal(t *testing.T, checkpointed bool) {
	sourcePath := filepath.Join(sqliteChangePrivateDir(t), "app.sqlite")
	migration := sqliteChangeMigration(t, sourcePath)
	writer, err := sql.Open("sqlite", sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	writer.SetMaxOpenConns(1)
	if _, err = writer.Exec("PRAGMA journal_mode=WAL;PRAGMA wal_autocheckpoint=0;INSERT INTO items(rowid,name) VALUES(9000000,'committed-wal')"); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(sourcePath+"-wal", 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(sourcePath+"-shm", 0600); err != nil {
		t.Fatal(err)
	}
	if checkpointed {
		if _, err = writer.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
		if err = writer.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(sourcePath + "-wal"); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("checkpointed fixture still has WAL", err)
		}
	}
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
	before := sqliteChangeSourceBytes(t, sourcePath)
	_, err = sqliteChangeLaunch(t.Context(), sqliteChangePrivateFixture(t, source, "app.sqlite"), dir, c.files, sqliteChangeHelperInput{Filename: "app.sqlite", Limits: sqliteChangeTestLimits(), Migration: migration})
	if err == nil {
		t.Fatal("unsupported WAL materialization was accepted")
	}
	for _, owned := range c.files {
		info, statErr := owned.file.Stat()
		if statErr != nil || info.Size() != 0 {
			t.Fatal("WAL refusal happened after output", statErr)
		}
	}
	after := sqliteChangeSourceBytes(t, sourcePath)
	for name, raw := range before {
		if string(after[name]) != string(raw) {
			t.Fatal("source member changed", name)
		}
	}

}
func sqliteChangeSourceBytes(t *testing.T, path string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		raw, err := os.ReadFile(path + suffix) //nolint:gosec // Fixed known SQLite member in an owned fixture.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out[suffix] = raw
	}
	return out
}

func TestSQLiteChangeHelperLimitsBeforeOutput(t *testing.T) {
	for _, kind := range []string{"candidate", "journal", "memory-baseline"} {
		t.Run(kind, func(t *testing.T) { sqliteChangeResourceRefusal(t, kind) })
	}
}
func sqliteChangeResourceRefusal(t *testing.T, kind string) {
	sourcePath := filepath.Join(sqliteChangePrivateDir(t), "app.sqlite")
	migration := sqliteChangeMigration(t, sourcePath)
	limits := sqliteChangeTestLimits()
	switch kind {
	case "candidate":
		limits.CandidateBytes = 4096
	case "journal":
		limits.JournalBytes = 4096
	case "memory-baseline":
		limits.MemoryBytes = 128 << 20
	}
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
	before := sqliteChangeSourceBytes(t, sourcePath)
	if _, err = sqliteChangeLaunch(t.Context(), sqliteChangePrivateFixture(t, source, "app.sqlite"), dir, c.files, sqliteChangeHelperInput{Filename: "app.sqlite", Limits: limits, Migration: migration}); err == nil {
		t.Fatal("limit ignored", kind)
	}
	after := sqliteChangeSourceBytes(t, sourcePath)
	if string(before[""]) != string(after[""]) {
		t.Fatal("live source changed")
	}
	total := int64(0)
	for _, owned := range c.files {
		info, err := owned.file.Stat()
		if err != nil || info.Size() > sqliteChangeWritableBytes(limits) {
			t.Fatal("per-file bound exceeded", info, err)
		}
		total += info.Size()
	}
	if total > limits.CandidateBytes+limits.JournalBytes {
		t.Fatal("aggregate bound exceeded", total)
	}
	if kind == "memory-baseline" && total != 0 {
		t.Fatal("output before memory admission")
	}
	if err = c.cleanup(); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteChangeOwnedCleanupRefusesForeignAndWrongInode(t *testing.T) {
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
	foreign := filepath.Join(dir.Name(), "foreign")
	if err = os.WriteFile(foreign, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = c.cleanup(); err == nil {
		t.Fatal("foreign member removed")
	}
	if _, err = os.Stat(foreign); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(dir.Name(), "app.sqlite")
	if err = os.Rename(original, original+".held"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(original, []byte("foreign inode"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = c.unlink(c.files[0]); err == nil {
		t.Fatal("wrong inode removed")
	}
	if err = unix.Unlinkat(int(dir.Fd()), "app.sqlite.held", 0); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteChangeLargeIndexSortUsesOnlyAdmittedLeaves(t *testing.T) {
	path := filepath.Join(sqliteChangePrivateDir(t), "app.sqlite")
	migration := sqliteChangeMigration(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<12000) INSERT INTO items(name) SELECT printf('%0512d',12001-x) FROM n")
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	source, err := openPathNoFollow(filepath.Dir(path))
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
	private := sqliteChangePrivateFixture(t, source, "app.sqlite")
	result, err := sqliteChangeLaunch(t.Context(), private, dir, c.files, sqliteChangeHelperInput{Filename: "app.sqlite", Limits: sqliteChangeTestLimits(), Migration: migration, Invariants: []data.RestoreInvariant{{Database: "main", Kind: "row_count", Table: "items", Count: 12002}}})
	if err != nil || !result.ChildDrained {
		t.Fatal(result, err)
	}
	sourceInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	outputInfo, err := c.files[0].file.Stat()
	if err != nil || outputInfo.Size() <= sourceInfo.Size()*11/10 {
		t.Fatal("large index growth was not exercised", err)
	}
	names, err := sqliteSwapNames(dir, 2)
	if err != nil || len(names) != 2 {
		t.Fatal("unexpected SQLite output", names, err)
	}
	if err = c.cleanup(); err != nil {
		t.Fatal(err)
	}
}
