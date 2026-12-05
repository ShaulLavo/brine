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

// The last connection to close checkpoints the WAL under the database file's
// exclusive lock. A run-op worker does that right after recording its final
// state, while a client is polling that operation, and a detached worker starts
// while its launcher may still be closing. Every open and every read waits out
// that short lock instead of failing with SQLITE_BUSY. A connection that is
// already open keeps the closer from being last, so only opens meet it.
func TestOpensAndReadsWaitOutACheckpointLock(t *testing.T) {
	s := openTest(t)
	id := operation(t, s)
	dir := s.dir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	held := func() {
		t.Helper()
		release := holdCheckpointLock(t, dir)
		time.AfterFunc(300*time.Millisecond, release)
	}

	held()
	poll, err := OpenReadOnly(ctx, dir)
	if err != nil {
		t.Fatalf("operation poll refused to open behind a checkpoint: %v", err)
	}
	if _, err := poll.GetOperation(ctx, id); err != nil {
		t.Fatal(err)
	}
	// The timer above can release the lock before a descheduled reader reaches
	// it, so also pin the wait itself on the read-only connection.
	var timeout int64
	if err := poll.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != lockWait.Milliseconds() {
		t.Fatalf("read-only busy_timeout = %dms, want %dms", timeout, lockWait.Milliseconds())
	}
	if err := poll.Close(); err != nil {
		t.Fatal(err)
	}

	held()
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
