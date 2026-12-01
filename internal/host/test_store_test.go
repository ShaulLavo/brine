package host

import (
	"context"
	"os"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
)

func openInitializedStore(t testing.TB, dir string) (*store.Store, error) {
	t.Helper()
	// #nosec G302,G703 -- Private fixture state directory from testing.TB.TempDir requires owner traversal.
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	if err := store.Initialize(t.Context(), dir); err != nil {
		return nil, err
	}
	return store.OpenReadWrite(t.Context(), dir)
}

func commitHostTestRelease(t testing.TB, state *store.Store, app string, r store.Release, key string) store.Release {
	t.Helper()
	ctx := context.Background()
	op, _, err := state.CreateOperation(ctx, ops.Intent{Kind: ops.Deploy, PlanID: r.PlanID}, "host-test-requester", key)
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]ops.State{{ops.Queued, ops.Preflight}, {ops.Preflight, ops.Preparing}, {ops.Preparing, ops.Committing}} {
		if err := state.TransitionOperation(ctx, op.ID, pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	r.ID = op.ID
	if err := state.CommitRelease(ctx, app, r); err != nil {
		t.Fatal(err)
	}
	if err := state.TransitionOperation(ctx, op.ID, ops.Committing, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	return r
}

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
