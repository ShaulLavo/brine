//go:build linux

package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// HoldCheckpointLock takes the database file's exclusive lock, as the last
// connection to close does while it checkpoints the WAL, and keeps it until
// the returned release runs.
func holdCheckpointLock(t *testing.T, dir string) func() {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, controlFilename)}
	q := u.Query()
	q.Set("mode", "rw")
	q.Add("_pragma", "locking_mode(EXCLUSIVE)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("UPDATE target SET store_revision=store_revision WHERE singleton=1"); err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	released := make(chan error, 1)
	release := func() { released <- db.Close() }
	t.Cleanup(func() {
		select {
		case err := <-released:
			if err != nil {
				t.Error(err)
			}
		default:
			_ = db.Close()
		}
	})
	return release
}

func busy(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqlite3.SQLITE_BUSY
}

// A detached worker starts while its launcher may still be checkpointing on
// close. A passive reader gives up on that lock, but a mutating open must wait
// as long as its writer would instead of refusing startup.
func TestMutatingOpenWaitsOutACheckpointLock(t *testing.T) {
	s := openTest(t)
	id := operation(t, s)
	dir := s.dir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	release := holdCheckpointLock(t, dir)
	if read, err := OpenReadOnly(ctx, dir); !busy(err) {
		if read != nil {
			_ = read.Close()
		}
		t.Fatalf("passive reader waited out the lock: %v", err)
	}
	timer := time.AfterFunc(300*time.Millisecond, release)
	defer timer.Stop()
	w, err := OpenReadWrite(ctx, dir)
	if err != nil {
		t.Fatalf("mutating open refused behind a checkpoint: %v", err)
	}
	defer func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := w.AppendEvent(ctx, id, Event{Kind: "launch", Payload: []byte(`{"outcome":"completed"}`)}); err != nil {
		t.Fatal(err)
	}
}
