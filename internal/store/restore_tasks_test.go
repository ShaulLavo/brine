//go:build linux

package store

import (
	"context"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
)

func TestRestoreTaskInputImmutableAndRequesterScoped(t *testing.T) {
	ctx := context.Background()
	dir := bootstrapTestDirectory(t)
	if err := Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	state, err := OpenReadWrite(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	if _, err := state.ReserveDatabase(ctx, dataRequest()); err != nil {
		t.Fatal(err)
	}
	input := ops.RestoreTaskInput{App: "example", Database: "audit", TXID: "7"}
	op, _, err := state.CreateRestoreTestOperation(ctx, "requester1", "key", input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.LoadRestoreTaskInput(ctx, op.ID, "requester2"); err == nil {
		t.Fatal("restore reference crossed requester")
	}
	got, err := state.LoadRestoreTaskInput(ctx, op.ID, "requester1")
	if err != nil || got != input {
		t.Fatal("restore selector lost", err)
	}
	readonly, err := OpenReadOnly(ctx, state.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readonly.Close() }()
	got, err = readonly.LoadRestoreTaskInput(ctx, op.ID, "requester1")
	if err != nil || got != input {
		t.Fatal("restore input not durable", err)
	}

	if _, err := state.db.ExecContext(ctx, "UPDATE operations SET input=? WHERE id=?", []byte("{}"), op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := readonly.LoadRestoreTaskInput(ctx, op.ID, "requester1"); err == nil {
		t.Fatal("corrupt restore input passed the protected reader")
	}
}
