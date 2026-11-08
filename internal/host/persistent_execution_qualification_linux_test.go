//go:build linux

package host

import (
	"context"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/replicapermits"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
)

// The Store and root effects are real. The container exchange and running unit
// observations are scripted, not Podman/provider or reboot acceptance.
func testPersistentResolverProbeCommit(t *testing.T, required bool) {
	t.Helper()
	r := newSQLitePrepRig(t, []string{"v1"}, "v1")
	release, err := r.state.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	p, d, err := r.state.LoadPlan(t.Context(), release.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	o := persistentHostSource(t, r.state, p)
	resolver := persistentHostResolver(t, r.state, p, o, "fresh-qualified-resolver")
	execution := data.PersistentExecution{ExecutingOperationID: resolver.ID, SourceOperationID: o.ID}
	if b, err := r.state.ReadPersistentPreparationBasis(t.Context(), execution, p, d); err != nil || b.Attempted() {
		t.Fatal("queued inspection", err)
	}
	persistentHostIntent(t, r.state, resolver.ID)
	runner := &sqliteRootMappingRunner{}
	manager := &systemd.Fake{JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil }, ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
		return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
	}}
	preparation := DataPreparation{State: r.state, StateRoot: r.root, Home: r.home, Runner: runner, Permits: replicapermits.StorePermits{State: r.state, Configs: replication.DiskConfigs{}}, Publisher: replication.ArtifactPublisher{StateRoot: r.root, UnitRoot: r.home + "/.config/systemd/user"}, Services: &preparedServices{active: true}, Units: manager}
	lock, err := r.state.AcquireHostLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()
	if err = preparation.PreparePersistent(t.Context(), execution, p, d); err != nil {
		t.Fatal(err)
	}
	q, err := r.state.ReadSQLiteRootQualification(t.Context(), resolver.ID, r.database.DatabaseID)
	if errors.Is(err, store.ErrNotFound) && !required {
		t.Skip("actual root identity unsupported; no resolver physical qualification claimed")
	}
	if err != nil || q.SourceOperationID != o.ID || q.OperationID != resolver.ID {
		t.Fatal("resolver physical provenance", err)
	}
	if err = preparation.PreparePersistent(t.Context(), execution, p, d); err != nil {
		t.Fatal("lost-result readback", err)
	}
	if runner.mappings != 1 {
		t.Fatal("lost result repeated real root/container probes", runner.mappings)
	}
	if _, err = r.state.AppendEvent(t.Context(), resolver.ID, ops.Event{Kind: "step", Payload: []byte(`{"step":"prepare_data","outcome":"completed"}`)}); err != nil {
		t.Fatal(err)
	}
	for _, state := range []ops.State{ops.Starting, ops.Checking, ops.Committing} {
		if err = r.state.SetOperationState(t.Context(), resolver.ID, state); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = r.state.AppendEvent(t.Context(), resolver.ID, ops.Event{Kind: "step", Payload: []byte(`{"step":"commit","outcome":"intent"}`)}); err != nil {
		t.Fatal(err)
	}
	release.ID = resolver.ID
	if err = r.state.CommitRelease(t.Context(), p.App, release); err != nil {
		t.Fatal("fresh resolver forward commit", err)
	}
	history, err := r.state.ReadSQLiteStorageHistory(t.Context(), r.database.DatabaseID)
	if err != nil || history.Placement.ReleaseID != resolver.ID || history.RootQualification.OperationID != resolver.ID {
		t.Fatal("exact committed resolver baseline", err)
	}
	if err = r.state.CommitRelease(t.Context(), p.App, release); err != nil {
		t.Fatal("lost commit acknowledgement", err)
	}
	if runner.mappings != 1 {
		t.Fatal("commit readback repeated probes")
	}
	if err = lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err = r.state.SetOperationState(t.Context(), resolver.ID, ops.Succeeded); err != nil {
		t.Fatal(err)
	}
	sqlitePreparationIdentityConnected(t, r)

	t.Log("real fresh resolver root probe, retained identity, exact Store commit and lost acknowledgements passed with scripted container exchange")
}

func TestPersistentExecutionResolverProbeCommit(t *testing.T) {
	testPersistentResolverProbeCommit(t, false)
}
