//go:build linux

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

func TestResolveSQLitePointRetainsExactOrigin(t *testing.T) {
	for _, kind := range []data.RestorePointKind{data.RestorePointLTX, data.RestorePointSnapshot} {
		t.Run(string(kind), func(t *testing.T) { checkExactSQLiteOrigin(t, kind) })
	}
}

func checkExactSQLiteOrigin(t *testing.T, kind data.RestorePointKind) {
	fixture := newSQLitePointFixture(t, kind)
	active := sqlitePointScope{app: fixture.scope.App}
	ordinary, err := fixture.resolve(fixture.point.ID, active)
	if err != nil || ordinary.point.ID != fixture.point.ID || ordinary.prepared != nil {
		t.Fatalf("ordinary origin: %+v, %v", ordinary, err)
	}
	successor := fixture.prepareSuccessor()
	prepared, err := fixture.resolve(successor, active)
	if err != nil || prepared.selector != successor || prepared.point.ID != fixture.point.ID || prepared.prepared == nil || !prepared.cutoff.Equal(fixture.point.RecordedAt) {
		t.Fatalf("prepared successor: %+v, %v", prepared, err)
	}
	if !equalPointEvidence(prepared.point, fixture.point) {
		t.Fatal("successor changed the original restore evidence")
	}
	foreign := sqlitePointScope{app: fixture.scope.App, database: "other"}
	if _, err := fixture.resolve(successor, foreign); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign database returned %v", err)
	}
	fixture.exec("UPDATE backup_points SET prepared=1 WHERE id=?", fixture.point.ID)
	_, err = fixture.resolve(fixture.point.ID, active)
	var integrity *IntegrityError
	if !errors.As(err, &integrity) {
		t.Fatalf("invalid prepared metadata on a direct point returned %v", err)
	}
	fixture.exec("UPDATE backup_points SET cutoff=? WHERE id=?", fixture.point.RecordedAt.Add(-time.Second).Format(time.RFC3339Nano), successor)
	if _, err = fixture.resolve(successor, active); !errors.As(err, &integrity) {
		t.Fatalf("changed successor cutoff returned %v", err)
	}
}

func equalPointEvidence(a, b data.SQLiteRestorePoint) bool {
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	return leftErr == nil && rightErr == nil && string(left) == string(right)
}

type sqlitePointFixture struct {
	t     *testing.T
	db    *sql.DB
	point data.SQLiteRestorePoint
	scope sqliteprep.Scope
}

func newSQLitePointFixture(t *testing.T, kind data.RestorePointKind) sqlitePointFixture {
	t.Helper()
	dir := bootstrapTestDirectory(t)
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	db, err := openControlDB(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := sqlitePointFixture{t: t, db: db}
	request := dataRequest()
	binding := data.SQLiteDatabaseBinding{
		DatabaseID:       data.DatabaseID(strings.Repeat("a", 32)),
		IncarnationID:    data.AppIncarnationID(strings.Repeat("b", 32)),
		ReplicaBindingID: data.ReplicaBindingID(strings.Repeat("c", 32)),
		Name:             request.Database.Name, Root: request.Database.PersistentRoot,
		MountPath: request.Database.MountPath, Filename: request.Database.Filename,
	}
	binding.RelativeDirectory, err = data.RelativeDirectory(binding.IncarnationID, binding.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	replica := data.ReplicaBinding{
		BindingID: binding.ReplicaBindingID, DatabaseID: binding.DatabaseID,
		EpochID: data.ReplicaEpochID(strings.Repeat("d", 32)), Destination: request.Destination,
	}
	replica.RemotePrefix, err = data.RemotePrefix(request.Destination.BasePrefix, binding.IncarnationID, binding.DatabaseID, replica.EpochID)
	if err != nil {
		t.Fatal(err)
	}
	f.exec("INSERT INTO apps(id,name) VALUES(?,?)", binding.IncarnationID, request.App)
	f.exec(`INSERT INTO databases(id,app_id,name,policy_hash,binding_id,epoch_id,endpoint,bucket,prefix,binding,replica)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, binding.DatabaseID, binding.IncarnationID, binding.Name,
		request.PolicyHash, replica.BindingID, replica.EpochID, replica.Destination.Endpoint,
		replica.Destination.Bucket, replica.RemotePrefix, pointFixtureJSON(t, binding), pointFixtureJSON(t, replica))
	f.makePoint(request, binding, replica, kind)
	return f
}

func (f *sqlitePointFixture) makePoint(request DataReservation, binding data.SQLiteDatabaseBinding, replica data.ReplicaBinding, kind data.RestorePointKind) {
	now := time.Now().UTC().Truncate(time.Second)
	f.point = data.SQLiteRestorePoint{
		ID: strings.Repeat("e", 32), BindingID: replica.BindingID, EpochID: replica.EpochID,
		Kind: kind, RecordedAt: now,
		Schema: data.SQLiteSchemaObservation{DatabaseID: binding.DatabaseID, State: data.VerifiedEmpty,
			Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256, ObservedAt: now},
	}
	if kind == data.RestorePointLTX {
		barrier := data.RestoreUploadBarrier{BindingID: replica.BindingID, EpochID: replica.EpochID, TXID: 7, ReplicaTXID: 7, ObservedAt: now}
		f.point.LTX = &data.RestoreLTXPoint{TXID: 7, Barrier: barrier}
	}
	if kind == data.RestorePointSnapshot {
		key := strings.TrimSuffix(replica.RemotePrefix, "/") + "/restore-points/" + f.point.ID + "/snapshot.sqlite"
		f.point.Snapshot = &data.RestoreSnapshotPoint{ObjectKey: key, SHA256: strings.Repeat("a", 64), Size: 4096}
	}
	f.exec("INSERT INTO backup_points(id,database_id,binding_id,epoch_id,source) VALUES(?,?,?,?,?)",
		f.point.ID, binding.DatabaseID, replica.BindingID, replica.EpochID, pointFixtureJSON(f.t, f.point))
	f.scope = sqliteprep.Scope{
		App: request.App, DatabaseName: binding.Name, IncarnationID: binding.IncarnationID,
		DatabaseID: binding.DatabaseID, BindingID: replica.BindingID, EpochID: replica.EpochID,
		CredentialVersion: 1, PolicySHA256: strings.Repeat("1", 64), DeclarationSHA256: strings.Repeat("2", 64),
		TargetSHA256: sqliteHash(pointFixtureJSON(f.t, replica.Destination)),
		RemotePrefix: strings.TrimSuffix(replica.RemotePrefix, "/") + "/", Schema: f.point.Schema,
		Checks: []data.RestoreInvariant{}, Retention: sqliteprep.Retention{
			EvidenceSHA256: strings.Repeat("3", 64), ObservedAt: now, FreshUntil: now.Add(time.Hour), RetainUntil: now.Add(24 * time.Hour),
		},
	}
}

func (f sqlitePointFixture) prepareSuccessor() string {
	f.t.Helper()
	selector := strings.Repeat("f", 32)
	input := sqliteprep.Input{Kind: sqliteprep.PrepareTask, PreparationID: selector,
		App: f.scope.App, DatabaseID: f.scope.DatabaseID, Supersedes: f.point.ID}
	raw, err := sqliteprep.Encode(input)
	if err != nil {
		f.t.Fatal(err)
	}
	task := sqliteprep.Task{OperationID: "prepare-operation", Kind: input.Kind,
		Requester: "deploy:" + strings.Repeat("1", 64), App: input.App, InputSHA256: sqliteHash(raw)}
	cutoff := f.point.RecordedAt.Format(time.RFC3339Nano)
	preparedAt := f.point.RecordedAt.Add(time.Second)
	loc := sqliteprep.Location{Device: 1, Inode: 2, MountID: 3, Mode: 0700}
	absent := sqliteprep.Member{Presence: sqliteprep.Absent}
	stopped := sqliteprep.StoppedBundle{Location: loc, DB: absent, WAL: absent, SHM: absent, Journal: absent}
	source := sqliteprep.RemoteSource{Origin: f.point.ID, Point: f.point, Cutoff: f.point.RecordedAt, UploadedAt: f.point.RecordedAt}
	verification := pointFixtureReceipt(task.OperationID, f.point, f.point.RecordedAt, preparedAt)
	prepared := sqliteprep.PreparedPoint{
		PreparationID: selector, IntentSHA256: strings.Repeat("5", 64),
		Stopped: stopped, Source: source, Verification: verification,
		PreparedAt: preparedAt, ExpiresAt: preparedAt.Add(sqliteprep.PointLifetime),
	}
	scopeRaw := pointFixtureJSON(f.t, preparedPointRecord{Scope: f.scope, Point: prepared})
	fence := data.QuiescenceFence{ID: data.FenceID(strings.Repeat("6", 32)), IncarnationID: f.scope.IncarnationID,
		DatabaseID: f.scope.DatabaseID, OperationID: task.OperationID, State: data.FenceHeld}
	hash, err := sqliteprep.Fingerprint(prepared)
	if err != nil {
		f.t.Fatal(err)
	}
	receipt := sqliteprep.Receipt{Task: task, PreparationID: selector, SourcePointID: f.point.ID,
		PreparedSHA256: hash, Fence: fence, Outcome: sqliteprep.PreparedOutcome, CompletedAt: preparedAt}
	receiptRaw, err := sqliteprep.Encode(receipt)
	if err != nil {
		f.t.Fatal(err)
	}
	outcome := pointFixtureJSON(f.t, ops.TaskOutcome{Receipt: receiptRaw})
	f.exec(`INSERT INTO operations(id,requester,idempotency_key,state,created_at,updated_at,kind,app,app_id,secret_ref,input,input_hash,outcome)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, task.OperationID, task.Requester, "prepare-key", ops.Succeeded,
		cutoff, cutoff, task.Kind, task.App, f.scope.IncarnationID, task.InputSHA256, raw, digest(raw), outcome)
	f.exec(`INSERT INTO backup_points(id,database_id,binding_id,epoch_id,origin_id,prepared,prepared_scope,cutoff,producing_operation_id)
		VALUES(?,?,?,?,?,1,?,?,?)`, selector, f.scope.DatabaseID, f.scope.BindingID, f.scope.EpochID,
		f.point.ID, scopeRaw, cutoff, task.OperationID)
	return selector
}

func (f sqlitePointFixture) resolve(id string, scope sqlitePointScope) (sqlitePointSelection, error) {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	return resolveSQLitePoint(f.t.Context(), tx, id, scope)
}

func (f sqlitePointFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func pointFixtureJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestV38SQLiteStatusReadsPreparedSuccessor(t *testing.T) {
	for _, kind := range []data.RestorePointKind{data.RestorePointLTX, data.RestorePointSnapshot} {
		t.Run(string(kind), func(t *testing.T) { checkSQLiteStatusSuccessor(t, kind) })
	}
}

func checkSQLiteStatusSuccessor(t *testing.T, kind data.RestorePointKind) {
	fixture := newSQLitePointFixture(t, kind)
	successor := fixture.prepareSuccessor()
	state := Store{db: fixture.db}
	input := ops.RestoreTaskInput{App: fixture.scope.App, Database: string(fixture.scope.DatabaseName), Point: successor}
	at := fixture.point.RecordedAt.Add(time.Second)
	receipt := fixture.completeRestore(&state, input, "first", fixture.point.RecordedAt, at)
	status, err := state.ReadSQLiteStatus(t.Context(), input.App, input.Database)
	if err != nil || status.Facts.LastVerified == nil {
		t.Fatalf("successful successor missing from status: %+v %v", status, err)
	}
	last := status.Facts.LastVerified
	if last.OperationID != receipt.OperationID || !last.VerifiedAt.Equal(at) || !reflect.DeepEqual(last.Source, receipt.Source) {
		t.Fatalf("historical verification changed: %+v", last)
	}
	if status.Credential != nil {
		t.Fatal("fixture unexpectedly supplied a current credential")
	}
	fixture.completeRestore(&state, input, "newer", fixture.point.RecordedAt.Add(-time.Second), at.Add(time.Second))
	_, err = state.ReadSQLiteStatus(t.Context(), input.App, input.Database)
	var integrity *IntegrityError
	if !errors.As(err, &integrity) {
		t.Fatalf("inconsistent newest receipt returned %v", err)
	}
}

func (f sqlitePointFixture) completeRestore(state *Store, input ops.RestoreTaskInput, key string, cutoff, at time.Time) restore.SQLiteReceipt {
	f.t.Helper()
	op, _, err := state.CreateRestoreTestOperation(f.t.Context(), "fixture", key, input)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := state.TransitionOperation(f.t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		f.t.Fatal(err)
	}
	receipt := pointFixtureReceipt(op.ID, f.point, cutoff, at)
	body := pointFixtureJSON(f.t, receipt)
	if err := state.CompleteTask(f.t.Context(), op.ID, ops.Succeeded, ops.TaskOutcome{Receipt: body}); err != nil {
		f.t.Fatal(err)
	}
	return receipt
}

func pointFixtureReceipt(id string, p data.SQLiteRestorePoint, cutoff, at time.Time) restore.SQLiteReceipt {
	r := restore.SQLiteReceipt{
		OperationID: id, ObservedAt: at, IntegrityCheck: "passed", ForeignKeyCheck: "passed", InvariantCheck: "unknown",
		Schema: restore.SQLiteSchemaObservation{State: restore.SchemaState(p.Schema.State), Marker: p.Schema.Marker, CatalogSHA256: p.Schema.CatalogSHA256},
		LossWindow: restore.LossWindow{State: restore.LossBounded, From: cutoff, To: at,
			Reason: "Independent source-bound coverage proof bounds possible loss; later writes may be absent."},
	}
	binding, epoch := string(p.BindingID), string(p.EpochID)
	if p.LTX != nil {
		r.ToolVersion = restore.LitestreamVersion
		r.RequestedTXID = p.LTX.TXID
		r.RecoveredTXID = p.LTX.TXID
		r.PositionEvidence = "pinned_cli_exact_plan_and_successful_restore"
		barrier := &restore.BarrierReceipt{BindingID: binding, Epoch: epoch, TXID: p.LTX.TXID,
			ReplicaTXID: p.LTX.Barrier.ReplicaTXID, ObservedAt: p.LTX.Barrier.ObservedAt, Succeeded: true}
		r.Source = restore.SQLiteSource{Kind: restore.LitestreamLTX, LTX: &restore.LTXSource{BindingID: binding, Epoch: epoch, TXID: p.LTX.TXID, Barrier: barrier}}
		r.Barrier = barrier
	}
	if snapshot := p.Snapshot; snapshot != nil {
		r.ToolVersion = restore.SnapshotToolVersion
		r.Source = restore.SQLiteSource{Kind: restore.SQLiteSnapshot, Snapshot: &restore.SnapshotSource{
			BindingID: binding, Epoch: epoch, PointID: p.ID, ObjectKey: snapshot.ObjectKey, SHA256: snapshot.SHA256, Size: snapshot.Size,
		}}
	}
	r.Coverage = &restore.CoverageEvidence{Source: r.Source, CoveredThrough: cutoff}
	return r
}
