//go:build linux

package store

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/ops"
)

func startHelper(t *testing.T, dir, op, stage string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStoreCrashHelper$")
	cmd.Env = append(os.Environ(), "BRINE_STORE_CHILD=1", "BRINE_STORE_DIR="+dir, "BRINE_STORE_OP="+op, "BRINE_STORE_STAGE="+stage)
	stdout, e := cmd.StdoutPipe()
	if e != nil {
		t.Fatal(e)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	ready := make(chan error, 1)
	go func() {
		s := bufio.NewScanner(stdout)
		if s.Scan() && s.Text() == "ready" {
			ready <- nil
		} else {
			ready <- fmt.Errorf("child failed before barrier: %s", stderr.String())
		}
	}()
	select {
	case e = <-ready:
		if e != nil {
			t.Fatal(e)
		}
	case <-ctx.Done():
		t.Fatal("child barrier timeout")
	}
	return cmd
}
func killHelper(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if e := cmd.Process.Kill(); e != nil {
		t.Fatal(e)
	}
	if e := cmd.Wait(); e == nil {
		t.Fatal("child was not killed")
	}
}
func TestStoreCrashHelper(t *testing.T) {
	if os.Getenv("BRINE_STORE_CHILD") != "1" {
		return
	}
	s, e := OpenReadWrite(t.Context(), os.Getenv("BRINE_STORE_DIR"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	op := os.Getenv("BRINE_STORE_OP")
	switch os.Getenv("BRINE_STORE_STAGE") {
	case "lock", "launch-lock":
		acquire := s.AcquireHostLock
		if os.Getenv("BRINE_STORE_STAGE") == "launch-lock" {
			acquire = s.AcquireLaunchLock
		}
		lock, e := acquire(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer lock.Release()
	case "event":
		if _, e = s.AppendEvent(ctx, op, Event{Kind: "launch", Payload: []byte(`{"outcome":"intent"}`)}); e != nil {
			t.Fatal(e)
		}
	case "state":
		if e = s.SetOperationState(ctx, op, ops.Preflight); e != nil {
			t.Fatal(e)
		}
	case "state-uncommitted":
		tx, e := s.db.BeginTx(ctx, nil)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		if _, e = tx.ExecContext(ctx, "UPDATE operations SET state='preflight',updated_at=? WHERE id=?", timestamp(), op); e != nil {
			t.Fatal(e)
		}
		if _, e = appendEvent(ctx, tx, op, Event{Kind: "state", State: ops.Preflight}); e != nil {
			t.Fatal(e)
		}
	case "release":
		r := release(t, s, "release-0002")
		commitTestRelease(t, s, "hello", r, "release-0002")
	case "release-uncommitted":
		r := release(t, s, "release-0002")
		newOp, _, e := s.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: r.PlanID}, "crash-test", "release-uncommitted")
		if e != nil {
			t.Fatal(e)
		}
		r.ID = newOp.ID
		raw, _ := json.Marshal(r)
		tx, e := s.db.BeginTx(ctx, nil)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		var appID, prevID string
		if e = tx.QueryRowContext(ctx, "SELECT id,current_release_id FROM apps WHERE name='hello' AND retired_at IS NULL").Scan(&appID, &prevID); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO releases(id,app_id,plan_id,operation_id,previous_id,content,content_hash,committed_at) VALUES(?,?,?,?,?,?,?,?)", r.ID, appID, r.PlanID, newOp.ID, prevID, raw, digest(raw), timestamp()); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.ExecContext(ctx, "UPDATE apps SET current_release_id=? WHERE id=?", r.ID, appID); e != nil {
			t.Fatal(e)
		}
	default:
		t.Fatal("unknown child stage")
	}
	fmt.Println("ready")
	<-time.After(time.Hour)
}
func TestSIGKILLJournalConsistency(t *testing.T) {
	for _, stage := range []string{"event", "state", "state-uncommitted", "release", "release-uncommitted"} {
		t.Run(stage, func(t *testing.T) {
			assertSIGKILLJournalConsistency(t, stage)
		})
	}
}
func assertSIGKILLJournalConsistency(t *testing.T, stage string) {
	t.Helper()
	ctx := context.Background()
	dir := stateDir(t)
	if e := Initialize(t.Context(), dir); e != nil {
		t.Fatal(e)
	}
	s, e := OpenReadWrite(t.Context(), dir)
	if e != nil {
		t.Fatal(e)
	}
	op := operation(t, s)
	r1 := commitTestRelease(t, s, "hello", release(t, s, "release-0001"), "release-0001")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := startHelper(t, dir, op, stage)
	killHelper(t, cmd)
	s, e = OpenReadWrite(t.Context(), dir)
	if e != nil {
		t.Fatal(e)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	var integrity string
	if e = s.db.QueryRow("PRAGMA integrity_check").Scan(&integrity); e != nil || integrity != "ok" {
		t.Fatalf("database integrity %s %v", integrity, e)
	}
	current, e := s.CurrentRelease(ctx, "hello")
	if e != nil {
		t.Fatal(e)
	}
	if stage == "release" {
		if current.ID == r1.ID {
			t.Fatalf("release head did not advance from %s", r1.ID)
		}
	} else if current.ID != r1.ID {
		t.Fatalf("release head %s want %s", current.ID, r1.ID)
	}
	operation, e := s.GetOperation(ctx, op)
	if e != nil {
		t.Fatal(e)
	}
	wantState := ops.Queued
	if stage == "state" {
		wantState = ops.Preflight
	}
	if operation.State != wantState {
		t.Fatalf("state %s want %s", operation.State, wantState)
	}
	events, e := s.EventsAfter(ctx, op, 0, 100)
	if e != nil {
		t.Fatal(e)
	}
	wantEvents := 0
	if stage == "event" || stage == "state" {
		wantEvents = 1
	}
	if len(events) != wantEvents {
		t.Fatalf("events %d want %d", len(events), wantEvents)
	}
}

func TestHostLockExclusionAndSIGKILLRecovery(t *testing.T) {
	dir := stateDir(t)
	if e := Initialize(t.Context(), dir); e != nil {
		t.Fatal(e)
	}
	cmd := startHelper(t, dir, "", "lock")
	s, e := OpenReadWrite(t.Context(), dir)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if lock, e := s.AcquireHostLock(ctx); e == nil {
		lock.Release()
		t.Fatal("second process acquired lock")
	}
	killHelper(t, cmd)
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	lock, e := s.AcquireHostLock(ctx2)
	if e != nil {
		t.Fatalf("stale holder recovery %v", e)
	}
	defer lock.Release()
	ctx3, cancel3 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel3()
	if l, e := s.AcquireHostLock(ctx3); e == nil {
		l.Release()
		t.Fatal("same process concurrent acquisition")
	}
	if e = lock.Release(); e != nil {
		t.Fatal(e)
	}
	if e = lock.Release(); e != nil {
		t.Fatal("release not idempotent")
	}
}
