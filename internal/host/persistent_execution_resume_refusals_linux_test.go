//go:build linux

package host

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/replicapermits"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/systemd"
)

func persistentResumePreparation(r *sqlitePrepRig, services *preparedServices) DataPreparation {
	manager := &systemd.Fake{DaemonReloadFunc: func(context.Context) error { return nil }, JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil }, ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
		if services.active {
			return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
		}
		return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
	}}
	return DataPreparation{State: r.state, StateRoot: r.root, Home: r.home, Runner: &sqliteRootMappingRunner{}, Services: services, Units: manager, Permits: replicapermits.StorePermits{State: r.state, Configs: replication.DiskConfigs{}}, Publisher: replication.ArtifactPublisher{StateRoot: r.root, UnitRoot: filepath.Join(r.home, ".config/systemd/user")}}
}

func TestPersistentExecutionCursorInspectionRefusesAnyDatabaseFence(t *testing.T) {
	sources, _ := newRemovalSources(t, true)
	r := sources[0]
	_, d, facts := inplaceCadencePlan(t, r)
	d.Databases[1].SyncInterval = 2 * time.Minute
	facts.Input.Desired = d
	p, err := plan.Build(facts.Input)
	if err != nil || p.Lifecycle != plan.ReviseReplica {
		t.Fatal("two-database cadence plan", p.Conflicts, err)
	}
	if _, err := r.state.SavePlan(t.Context(), p, d); err != nil {
		t.Fatal(err)
	}
	op, _, err := r.state.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, "fixture", "review-multi-cursor")
	if err != nil {
		t.Fatal(err)
	}
	persistentHostIntent(t, r.state, op.ID)
	execution := data.PersistentExecution{ExecutingOperationID: op.ID, SourceOperationID: op.ID}
	services := &preparedServices{active: true}
	preparation := persistentResumePreparation(r, services)
	artifacts, bindings, err := preparation.expected(t.Context(), p, d)
	if err != nil {
		t.Fatal(err)
	}
	for i, binding := range bindings {
		current, err := r.state.ReadReplicaPermitByBinding(t.Context(), binding.BindingID)
		if err != nil {
			t.Fatal(err)
		}
		cursor := data.ReplicaRevision{ID: revisionID(execution.ExecutingOperationID, binding), App: p.App, Before: current.Replica, After: binding, Stage: data.RevisionStored}
		if err := r.state.WriteReplicaRevision(t.Context(), "", cursor); err != nil {
			t.Fatal(err)
		}
		if _, err := preparation.inspectReplicaCursor(t.Context(), execution.ExecutingOperationID, artifacts[i], binding, d); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.state.HoldDataFence(t.Context(), bindings[1].DatabaseID, "review-fence"); err != nil {
		t.Fatal(err)
	}
	ready, err := preparation.InspectReplicaRevision(t.Context(), execution, p, d)
	if err != nil {
		t.Fatal(err)
	}
	if ready {
		t.Fatal("multi-database inspection returned ready=true with the second database fenced")
	}
	starts, stops := services.starts, services.stops
	if err = preparation.ResumeReplicaRevision(t.Context(), execution, p, d); err == nil {
		t.Fatal("fenced database allowed cursor resume")
	}
	if services.starts != starts || services.stops != stops {
		t.Fatal("resume changed an earlier database before refusing the fence")
	}
}

func TestPersistentExecutionCursorResumeChecksQualificationBeforeEffects(t *testing.T) {
	r := sqlitePreparationIdentityRig(t)
	p, d, _ := inplaceCadencePlan(t, r)
	o := persistentHostSource(t, r.state, p)
	resolver := persistentHostResolver(t, r.state, p, o, "review-qualified-cursor")
	persistentHostIntent(t, r.state, resolver.ID)
	e := data.PersistentExecution{ExecutingOperationID: resolver.ID, SourceOperationID: o.ID}
	services := &preparedServices{active: true, unknownStop: true}
	preparation := persistentResumePreparation(r, services)
	if err := preparation.PreparePersistent(t.Context(), e, p, d); !errors.Is(err, replication.ErrRestartUnknown) {
		t.Fatal("unknown stop not established", err)
	}
	if _, err := r.state.ReadSQLiteRootQualification(t.Context(), resolver.ID, r.database.DatabaseID); err != nil {
		t.Fatal("real qualification required", err)
	}
	if err := r.state.SetOperationState(t.Context(), resolver.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	successor := persistentHostResolver(t, r.state, p, resolver, "review-qualified-resume")
	e.ExecutingOperationID = successor.ID
	services.unknownStop, services.active = false, false
	db, err := sql.Open("sqlite", filepath.Join(r.root, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := db.Exec("DROP TRIGGER data_sqlite_root_qualifications_no_update; UPDATE data_sqlite_root_qualifications SET sha256=? WHERE operation_id=?", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", resolver.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.state.ReadSQLiteRootQualification(t.Context(), resolver.ID, r.database.DatabaseID); err == nil {
		t.Fatal("qualification corruption not established")
	}
	beforeStarts, beforeStops := services.starts, services.stops
	err = preparation.ResumeReplicaRevision(t.Context(), e, p, d)
	t.Logf("resume error=%v, starts=%d -> %d, stops=%d -> %d", err, beforeStarts, services.starts, beforeStops, services.stops)
	if services.starts != beforeStarts || services.stops != beforeStops {
		t.Fatal("cursor effects occurred before corrupt selected qualification was refused")
	}
	if err == nil {
		t.Fatal("corrupt selected qualification accepted")
	}
}
