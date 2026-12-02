//go:build linux

package host

import (
	"context"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
)

func holdHostTestFence(t testing.TB, state *store.Store, dbID data.DatabaseID, app, key string) data.QuiescenceFence {
	t.Helper()
	ctx := context.Background()
	op, _, err := state.CreateOperation(ctx, ops.Intent{Kind: ops.RestoreTest, App: app, SecretRef: "test-fence"}, "host-test-requester", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.TransitionOperation(ctx, op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	fence, err := state.HoldDataFence(ctx, dbID, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	return fence
}

func startHostInitOp(t testing.TB, state *store.Store, p datainit.Plan, key string) ops.Operation {
	t.Helper()
	ctx := context.Background()
	op, _, err := state.CreateOperation(ctx, ops.Intent{Kind: ops.DataInitApply, App: p.Request.App, SecretRef: p.ID}, p.Requester.String(), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.TransitionOperation(ctx, op.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	return op
}
