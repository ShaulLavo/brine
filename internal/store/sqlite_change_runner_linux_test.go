//go:build linux

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func (r *changeFixture) queued() ops.Operation {
	r.t.Helper()
	if err := r.cap.Close(); err != nil {
		r.t.Fatal(err)
	}
	if err := r.physical.guard.Release(); err != nil {
		r.t.Fatal(err)
	}
	var raw []byte
	if err := r.fx.s.db.QueryRowContext(r.t.Context(), "SELECT canonical FROM data_sqlite_change_reviews WHERE id=?", r.manifest.Review.SHA256).Scan(&raw); err != nil {
		r.t.Fatal(err)
	}
	review, err := sqliteswap.DecodeReview(raw)
	if err != nil {
		r.t.Fatal(err)
	}
	epoch, err := data.NewID()
	if err != nil {
		r.t.Fatal(err)
	}
	r.manifest.NewEpoch = data.ReplicaEpochID(epoch)
	r.manifest.NewPrefix, err = data.RemotePrefix(r.fx.reserved.Replica.Destination.BasePrefix, r.manifest.Facts.IncarnationID, r.manifest.Facts.DatabaseID, r.manifest.NewEpoch)
	if err != nil {
		r.t.Fatal(err)
	}
	r.planID, err = r.fx.s.SaveSQLiteChangePlan(r.t.Context(), r.manifest, review)
	if err != nil {
		r.t.Fatal(err)
	}
	input, err := r.fx.s.SaveSQLiteChangeInput(r.t.Context(), sqliteswap.Input{App: r.fx.app, PlanID: r.planID})
	if err != nil {
		r.t.Fatal(err)
	}
	op, _, err := r.fx.s.CreateOperation(r.t.Context(), ops.Intent{Kind: ops.SQLiteMigrate, App: r.fx.app, SecretRef: input}, prepRequester, fmt.Sprintf("queued-%d", time.Now().UnixNano()))
	if err != nil {
		r.t.Fatal(err)
	}
	r.op = op
	return op
}
func (r *changeFixture) bindRunner(op ops.Operation) {
	r.bind(op)
	_, id := r.deliver()
	destination := r.fx.reserved.Replica.Destination
	r.physical.observation.NewPrefix = &SQLiteChangePrefixObservation{EpochID: r.manifest.NewEpoch, Endpoint: destination.Endpoint, Bucket: destination.Bucket, Prefix: r.manifest.NewPrefix, AccessID: id, Probe: restore.RemoteProbe{State: restore.RemoteEmpty, ObservedAt: time.Now().UTC()}}
}
func TestSQLiteChangeRunnerPreclaimAndClaimedSettlement(t *testing.T) {
	for _, claim := range []bool{false, true} {
		t.Run(fmt.Sprint(claim), func(t *testing.T) { testChangeRunnerSettlement(t, claim) })
	}
}
func testChangeRunnerSettlement(t *testing.T, claim bool) {
	r := newChangeFixture(t)
	op := r.queued()
	refusal := &sqliteswap.Refusal{Code: "local_uncertainty"}
	runner := jobs.Runner{Store: r.fx.s, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.SQLiteMigrate: func(ctx context.Context, current ops.Operation) (json.RawMessage, error) {
		if err := r.claimRunnerIf(ctx, current, claim); err != nil {
			return nil, err
		}
		return nil, refusal
	}}}
	err := runner.Run(t.Context(), op.ID)
	wanted := ops.Failed
	if claim {
		wanted = ops.RecoveryRequired
	}
	if err == nil || r.fx.state(op.ID) != wanted {
		t.Fatal("wrong task settlement", r.fx.state(op.ID), err)
	}
	if _, err = r.fx.s.ReadTaskOutcome(t.Context(), op.ID); err != nil {
		t.Fatal("public joined readback", err)
	}
}
func TestSQLiteChangeRunnerLostTerminalReply(t *testing.T) {
	r := newChangeFixture(t)
	op := r.queued()
	runner := jobs.Runner{Store: r.fx.s, TaskHandlers: map[ops.Kind]jobs.TaskHandler{ops.SQLiteMigrate: func(ctx context.Context, current ops.Operation) (json.RawMessage, error) {
		r.bindRunner(current)
		if _, err := r.journal.Claim(ctx); err != nil {
			return nil, err
		}
		if _, err := r.journal.Intent(ctx, sqliteswap.AbandonIntent); err != nil {
			return nil, err
		}
		r.physical.observation.Durability = SQLiteChangeSynced
		r.physical.observation.ConstructionAbsent = true
		if _, err := r.journal.Abandon(ctx); err != nil {
			return nil, err
		}
		return nil, errPrepFault
	}}}
	if err := runner.Run(t.Context(), op.ID); !errors.Is(err, errPrepFault) || r.fx.state(op.ID) != ops.Succeeded {
		t.Fatal("lost reply overwrote committed outcome", err)
	}
	called := false
	runner.TaskHandlers[ops.SQLiteMigrate] = func(context.Context, ops.Operation) (json.RawMessage, error) { called = true; return nil, errPrepFault }
	if err := runner.Run(t.Context(), op.ID); err != nil || called {
		t.Fatal("replayed known terminal handler", err, called)
	}
}
func TestSQLiteChangeAcceptanceAndFailedHistory(t *testing.T) {
	r := newChangeFixture(t)
	original := r.op
	intent := ops.Intent{Kind: ops.SQLiteMigrate, App: original.App, SecretRef: original.SecretRef}
	repeated, existing, err := r.fx.s.CreateOperation(t.Context(), intent, prepRequester, "another-client-key")
	if err != nil || !existing || repeated.ID != original.ID {
		t.Fatal("second apply accepted another operation", err)
	}
	if err = r.fx.s.FailUnclaimedSQLiteChange(t.Context(), original, "local_uncertainty"); err != nil {
		t.Fatal(err)
	}
	retry, existing, err := r.fx.s.CreateOperation(t.Context(), intent, prepRequester, "genuine-retry")
	if err != nil || existing || retry.ID == original.ID {
		t.Fatal("known no-claim failure blocked later genuine claim", err)
	}
	if err = r.fx.s.TransitionOperation(t.Context(), retry.ID, ops.Queued, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err = r.cap.Close(); err != nil {
		t.Fatal(err)
	}
	if err = r.physical.guard.Release(); err != nil {
		t.Fatal(err)
	}
	prefix := r.physical.observation.NewPrefix
	r.bind(retry)
	r.physical.observation.NewPrefix = prefix
	if _, err = r.journal.Claim(t.Context()); err != nil {
		t.Fatal("genuine later claim", err)
	}
	if _, err = r.fx.s.ReadSQLiteChangeOutcome(t.Context(), original.ID); err != nil {
		t.Fatal("later claim invalidated original no-claim failure", err)
	}
}

func (r *changeFixture) claimRunnerIf(ctx context.Context, current ops.Operation, claim bool) error {
	if !claim {
		return nil
	}
	r.bindRunner(current)
	_, err := r.journal.Claim(ctx)
	return err
}
