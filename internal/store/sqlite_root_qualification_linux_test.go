//go:build linux

package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/target"
)

// These literal identities exercise real protected Store joins, not physical
// UUID/handle or Podman authority. Physical positives have a separate test tag.
type sqliteRootStoreFixture struct {
	s           *Store
	p           plan.Plan
	d           policy.Desired
	operation   Operation
	proposal    data.AllocationProposal
	receipt     data.AllocationReceipt
	observation data.SQLiteRootObservation
}

func newSQLiteRootStoreFixture(t *testing.T) sqliteRootStoreFixture {
	t.Helper()
	s := openTest(t)
	in := fixture(t)
	req := dataRequest()
	in.Desired.Runtime = &data.RuntimeIdentity{UID: 10001, GID: 10001}
	in.Desired.Databases = []data.SQLiteDatabase{req.Database}
	in.Desired.BackupDestinations = []data.Destination{req.Destination}
	in.Desired.PersistentRoots = []data.PersistentRoot{req.Database.PersistentRoot}
	root := data.RootEvidence{Root: req.Database.PersistentRoot, Device: 7, Inode: 8, Filesystem: "xfs", FreeBytes: 1 << 50, FreeInodes: 10000, ObservedAt: time.Now().UTC(), POSIXLocks: true, DurableRename: true}
	proposal, err := data.NewAllocationProposal(req.Database, req.Destination, data.AppIncarnationID(strings.Repeat("a", 32)))
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.BuildDataPreparation(in, []data.AllocationProposal{proposal}, []data.RootEvidence{root})
	if err != nil || len(p.Conflicts) != 0 {
		t.Fatal(p.Conflicts, err)
	}
	req.App = p.App
	req.PolicyHash = p.PolicyHash
	req.Proposed = &proposal
	if _, err = s.ReserveDatabase(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SavePlan(t.Context(), p, in.Desired); err != nil {
		t.Fatal(err)
	}
	operation := sqliteRootStoreOperation(t, s, p, "first-allocation")
	root.ObservedAt = time.Now().UTC()
	mapping := data.MappingEvidence{Runtime: *in.Desired.Runtime, RunnerUID: 1000, RunnerGID: 1000, Root: root.Root, Device: root.Device, Image: data.MappingProbeImage, ObservedAt: root.ObservedAt, KeepID: true, PrivateModes: true, HostReadWrite: true, ContainerReadWrite: true}
	receipt := data.AllocationReceipt{DatabaseID: proposal.Database.DatabaseID, IncarnationID: proposal.Database.IncarnationID, RootDevice: 7, RootInode: 8, DirectoryDevice: 7, DirectoryInode: 9, AllocatedAt: time.Now().UTC(), RootProof: &root, MappingProof: &mapping}
	key := data.SQLiteFileIdentity{Profile: data.SQLiteFileIdentityXFSLE, FilesystemUUID: "00112233445566778899aabbccddeeff", HandleType: 1, HandleHex: "0102030405060708"}
	dirKey := key
	dirKey.HandleHex = "1102030405060708"
	location := data.SQLiteRootLocation{Device: 7, Inode: 8, MountID: 10, UID: 1000, GID: 1000, Mode: 0700}
	directory := location
	directory.Inode = 9
	observed := data.SQLiteRootObservation{BootID: "11111111-2222-3333-4444-555555555555", Root: root, Mapping: mapping, RootLocation: location, RootKey: key, Directory: directory, DirectoryKey: dirKey, CapturedAt: time.Now().UTC()}
	return sqliteRootStoreFixture{s, p, in.Desired, operation, proposal, receipt, observed}
}
func sqliteRootStoreOperation(t *testing.T, s *Store, p plan.Plan, key string) Operation {
	t.Helper()
	operation, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, prepRequester, key)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetOperationState(t.Context(), operation.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err = s.SetOperationState(t.Context(), operation.ID, ops.Preparing); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ops.StepPayload{Step: "prepare_data", Outcome: "intent"})
	if _, err = s.AppendEvent(t.Context(), operation.ID, ops.Event{Kind: "step", Payload: raw}); err != nil {
		t.Fatal(err)
	}
	return operation
}
func (f sqliteRootStoreFixture) record(t *testing.T) data.SQLiteRootQualification {
	t.Helper()
	q, err := f.s.RecordSQLiteAllocationQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt, f.observation)
	if err != nil {
		t.Fatal(err)
	}
	return q
}
func TestSQLiteRootQualificationAtomicAndHistoricalRead(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	q := f.record(t)
	if q.OperationID != f.operation.ID || q.PlanID != f.p.Hash || q.Requester != prepRequester || q.Origin != "allocation" || !reflect.DeepEqual(q.Observation, f.observation) {
		t.Fatal("scope or measurements changed")
	}
	duplicate, err := f.s.RecordSQLiteAllocationQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt, f.observation)
	if err != nil || !reflect.DeepEqual(q, duplicate) {
		t.Fatal("duplicate", err)
	}
	if err = f.s.RecordWriterAttempt(t.Context(), f.receipt.IncarnationID, f.operation.ID); err != nil {
		t.Fatal(err)
	}
	if err = f.s.SetOperationState(t.Context(), f.operation.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	// Immutable historical read remains exact after writer history and failure.
	read, err := f.s.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID)
	if err != nil || !reflect.DeepEqual(q, read) {
		t.Fatal("lost-result history", err)
	}
	original, err := f.s.ReadSQLiteAllocationQualification(t.Context(), f.receipt.DatabaseID)
	if err != nil || !reflect.DeepEqual(q, original) {
		t.Fatal("allocation selector", err)
	}
	untouched, err := f.s.ReadAllocation(t.Context(), f.receipt.DatabaseID)
	if err != nil || untouched != nil {
		t.Fatal("qualification revived empty authority", err)
	}
	eligible, err := f.s.SQLiteRootQualificationProducer(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.p, f.d)
	if err != nil || eligible {
		t.Fatal("recovery source owner minted producer", err)
	}
	if _, err = f.s.ReadSQLiteReleaseRootQualification(t.Context(), f.p.App, f.operation.ID, f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal("uncommitted release accepted", err)
	}
}
func TestSQLiteRootQualificationRollbackFirstAllocation(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	_, err := f.s.db.ExecContext(t.Context(), `CREATE TRIGGER fixture_root_qualification_failure BEFORE INSERT ON data_sqlite_root_qualifications BEGIN SELECT RAISE(ABORT,'fixture failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.RecordSQLiteAllocationQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt, f.observation); err == nil {
		t.Fatal("failed insert accepted")
	}
	receipt, err := f.s.ReadAllocation(t.Context(), f.receipt.DatabaseID)
	if err != nil || receipt != nil {
		t.Fatal("partial allocation survived", err)
	}
	if _, err = f.s.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}
func TestSQLiteRootQualificationRejectsForeignEvidence(t *testing.T) {
	for _, name := range []string{"database", "incarnation", "root", "runtime", "image", "directory", "boot", "partial key", "missing mapping", "foreign task", "foreign plan", "target", "policy", "desired"} {
		t.Run(name, func(t *testing.T) { testSQLiteRootForeignEvidence(t, name) })
	}
}
func testSQLiteRootForeignEvidence(t *testing.T, name string) {
	f := newSQLiteRootStoreFixture(t)
	operation := f.operation.ID
	switch name {
	case "database":
		f.receipt.DatabaseID = data.DatabaseID(strings.Repeat("f", 32))
	case "incarnation":
		f.receipt.IncarnationID = data.AppIncarnationID(strings.Repeat("f", 32))
	case "root":
		f.observation.Root.Root = "/srv/foreign"
	case "runtime":
		f.observation.Mapping.Runtime.UID++
	case "image":
		f.observation.Mapping.Image = "foreign"
	case "directory":
		f.observation.Directory.Inode++
	case "boot":
		f.observation.BootID = "invalid"
	case "partial key":
		f.observation.DirectoryKey = data.SQLiteFileIdentity{}
	case "missing mapping":
		f.observation.Mapping.KeepID = false
	case "foreign task":
		operation = sqliteRootStoreOperation(t, f.s, f.p, "other-task").ID
	case "foreign plan", "target", "policy", "desired":
		testSQLiteRootForeignPlan(t, f, name)
		return
	}
	if _, err := f.s.RecordSQLiteAllocationQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: operation, SourceOperationID: operation}, f.receipt, f.observation); err == nil {
		t.Fatal("foreign evidence accepted")
	}
	receipt, err := f.s.ReadAllocation(t.Context(), f.proposal.Database.DatabaseID)
	if err != nil || receipt != nil {
		t.Fatal("invalid qualification retained first allocation", err)
	}
}
func testSQLiteRootForeignPlan(t *testing.T, f sqliteRootStoreFixture, name string) {
	t.Helper()
	p, d := f.p, f.d
	switch name {
	case "foreign plan":
		p.Hash = "sha256:" + strings.Repeat("f", 64)
	case "target":
		p.Target = target.Identity{}
	case "policy":
		d.PolicyHash = "sha256:" + strings.Repeat("f", 64)
	case "desired":
		d.Runtime = &data.RuntimeIdentity{UID: 10002, GID: 10002}
	}
	if eligible, err := f.s.SQLiteRootQualificationProducer(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, p, d); err == nil || eligible {
		t.Fatal("foreign producer plan accepted", err)
	}
}
func TestSQLiteRootQualificationDuplicateChangedBytes(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	o := f.observation
	o.Root.FreeBytes++
	if _, err := f.s.RecordSQLiteAllocationQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt, o); err == nil {
		t.Fatal("changed duplicate accepted")
	}
}
func TestSQLiteRootQualificationCannotBackfillOldAllocation(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	if err := f.s.RecordAllocation(t.Context(), f.receipt); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RecordSQLiteAllocationQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt, f.observation); err == nil {
		t.Fatal("old generation backfilled")
	}
}
func TestSQLiteRootQualificationColumnAndCanonicalControls(t *testing.T) {
	for _, column := range []string{"plan_id", "allocation_sha256", "sha256", "canonical"} {
		t.Run(column, func(t *testing.T) { testSQLiteRootCorruptColumn(t, column) })
	}
}
func testSQLiteRootCorruptColumn(t *testing.T, column string) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER data_sqlite_root_qualifications_no_update"); err != nil {
		t.Fatal(err)
	}
	value := any(strings.Repeat("f", 64))
	if column == "plan_id" {
		value = f.p.Hash + "foreign"
	}
	if column == "canonical" {
		value = []byte(`{}`)
	}
	if _, err := f.s.db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.ExecContext(t.Context(), sqliteRootCorruptColumnSQL(column), value); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID); err == nil {
		t.Fatal("corrupt column accepted", column)
	}
}
func TestSQLiteRootQualificationMigrationAndImmutability(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	for _, command := range []string{"UPDATE data_sqlite_root_qualifications SET sha256=sha256", "DELETE FROM data_sqlite_root_qualifications"} {
		if _, err := f.s.db.ExecContext(t.Context(), command); err == nil {
			t.Fatal("mutable qualification")
		}
	}
	var version int
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT version FROM schema_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatal(version, err)
	}
}
func TestSQLiteRootQualificationCancellation(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.s.RecordSQLiteAllocationQualification(ctx, data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt, f.observation); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	receipt, err := f.s.ReadAllocation(t.Context(), f.receipt.DatabaseID)
	if err != nil || receipt != nil {
		t.Fatal("cancelled partial allocation", err)
	}
}

func sqliteRootDeploymentFixture(t *testing.T, f sqliteRootStoreFixture) plan.Plan {
	t.Helper()
	b := f.proposal.Database
	p := plan.Plan{SchemaVersion: plan.SchemaVersion, App: f.p.App, Target: f.p.Target, PolicyHash: f.p.PolicyHash, PolicyVersion: f.p.PolicyVersion, DesiredHash: f.p.DesiredHash, Image: f.p.Image, Kind: plan.Create, Hash: "sha256:" + strings.Repeat("b", 64), Runtime: f.d.Runtime, Secrets: []plan.SecretBinding{}, Changes: []plan.Change{}, Conflicts: []plan.Diagnostic{}, HostPort: 20000, DataMounts: []data.Mount{{Database: b, BindingID: b.ReplicaBindingID, HostPath: string(b.Root) + "/" + b.RelativeDirectory, ContainerPath: b.MountPath}}}
	if _, err := f.s.SavePlan(t.Context(), p, f.d); err != nil {
		t.Fatal(err)
	}
	return p
}
func sqliteRootFreshObservation(f sqliteRootStoreFixture) data.SQLiteRootObservation {
	o := f.observation
	o.Root.ObservedAt = time.Now().UTC()
	o.Mapping.ObservedAt = time.Now().UTC()
	o.CapturedAt = time.Now().UTC()
	return o
}
func sqliteRootRelease(p plan.Plan, id string) Release {
	return Release{ID: id, PlanID: p.Hash, Image: p.Image, HostPort: p.HostPort, Secrets: p.Secrets, Units: []target.Unit{{Name: p.App + ".container", Hash: "sha256:" + strings.Repeat("c", 64)}}, CaddyFile: target.CaddyFile{Name: p.App + ".caddy", Hash: "sha256:" + strings.Repeat("d", 64)}}
}
func TestSQLiteRootQualificationExactCommittedRelease(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	original := f.record(t)
	p := sqliteRootDeploymentFixture(t, f)
	op := sqliteRootStoreOperation(t, f.s, p, "release-baseline")
	q, err := f.s.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: op.ID, SourceOperationID: op.ID}, f.receipt.DatabaseID, sqliteRootFreshObservation(f))
	if err != nil || q.Origin != "release_baseline" || q.AllocationSHA256 != original.AllocationSHA256 {
		t.Fatal(q, err)
	}
	if _, err = f.s.ReadSQLiteReleaseRootQualification(t.Context(), p.App, op.ID, f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal("uncommitted baseline accepted", err)
	}
	sqliteRootCommitTaskWithoutRelease(t, f.s, op.ID)
	if _, err = f.s.ReadSQLiteReleaseRootQualification(t.Context(), p.App, op.ID, f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal("success state substituted for release", err)
	}
	if err = f.s.CommitRelease(t.Context(), p.App, sqliteRootRelease(p, op.ID)); err != nil {
		t.Fatal(err)
	}
	selected, err := f.s.ReadSQLiteReleaseRootQualification(t.Context(), p.App, op.ID, f.receipt.DatabaseID)
	if err != nil || !reflect.DeepEqual(q, selected) {
		t.Fatal("committed baseline", err)
	}
	later := sqliteRootStoreOperation(t, f.s, p, "later-baseline")
	if _, err = f.s.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: later.ID, SourceOperationID: later.ID}, f.receipt.DatabaseID, sqliteRootFreshObservation(f)); err != nil {
		t.Fatal(err)
	}
	if err = f.s.CommitRelease(t.Context(), p.App, sqliteRootRelease(p, later.ID)); err != nil {
		t.Fatal(err)
	}
	selected, err = f.s.ReadSQLiteReleaseRootQualification(t.Context(), p.App, op.ID, f.receipt.DatabaseID)
	if err != nil || !reflect.DeepEqual(q, selected) {
		t.Fatal("latest baseline substituted", err)
	}
}
func sqliteRootCommitTaskWithoutRelease(t *testing.T, s *Store, id string) {
	t.Helper()
	for _, state := range []ops.State{ops.Quiescing, ops.Starting, ops.Checking, ops.Committing, ops.Succeeded} {
		if err := s.SetOperationState(t.Context(), id, state); err != nil {
			t.Fatal(err)
		}
	}
}
func TestSQLiteRootQualificationPreviewCannotProduce(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	preview, err := OpenPreviewReadOnly(t.Context(), f.s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = preview.Close() }()
	selected, err := preview.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID)
	if err != nil || selected.OperationID != f.operation.ID {
		t.Fatal(err)
	}
	if _, err = preview.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt.DatabaseID, f.observation); err == nil {
		t.Fatal("preview producer wrote")
	}
}
func TestSQLiteRootQualificationCanonicalRejoin(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	q := f.record(t)
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TRIGGER data_sqlite_root_qualifications_no_update"); err != nil {
		t.Fatal(err)
	}
	q.Requester = "foreign"
	raw, err := q.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.db.ExecContext(t.Context(), "UPDATE data_sqlite_root_qualifications SET canonical=?,sha256=?", raw, sqliteHash(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.ReadSQLiteRootQualification(t.Context(), f.operation.ID, f.receipt.DatabaseID); err == nil {
		t.Fatal("canonical/hash without protected scope accepted")
	}
}

func sqliteRootCorruptColumnSQL(column string) string {
	switch column {
	case "plan_id":
		return "UPDATE data_sqlite_root_qualifications SET plan_id=?"
	case "allocation_sha256":
		return "UPDATE data_sqlite_root_qualifications SET allocation_sha256=?"
	case "sha256":
		return "UPDATE data_sqlite_root_qualifications SET sha256=?"
	default:
		return "UPDATE data_sqlite_root_qualifications SET canonical=?"
	}
}

func TestSQLiteRootQualificationAdditiveUpgradePreservesAllocation(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	if err := f.s.RecordAllocation(t.Context(), f.receipt); err != nil {
		t.Fatal(err)
	}
	var before []byte
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT canonical FROM data_allocations WHERE database_id=?", f.receipt.DatabaseID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.ExecContext(t.Context(), "DROP TABLE data_sqlite_preparation_identities; DROP TABLE data_sqlite_root_qualifications; UPDATE schema_version SET version=38"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT version FROM schema_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatal(version, err)
	}
	var after []byte
	if err := f.s.db.QueryRowContext(t.Context(), "SELECT canonical FROM data_allocations WHERE database_id=?", f.receipt.DatabaseID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("upgrade rewrote immutable allocation")
	}
	if _, err := f.s.ReadSQLiteAllocationQualification(t.Context(), f.receipt.DatabaseID); !errors.Is(err, ErrNotFound) {
		t.Fatal("upgrade backfilled a generation", err)
	}
}

func TestSQLiteRootQualificationRecoveryCannotCreateRow(t *testing.T) {
	f := newSQLiteRootStoreFixture(t)
	if err := f.s.SetOperationState(t.Context(), f.operation.ID, ops.RecoveryRequired); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RecordSQLiteAllocationQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: f.operation.ID, SourceOperationID: f.operation.ID}, f.receipt, f.observation); err == nil {
		t.Fatal("source owner became executing resolver")
	}
	if receipt, err := f.s.ReadAllocation(t.Context(), f.receipt.DatabaseID); err != nil || receipt != nil {
		t.Fatal("failed qualification retained allocation", err)
	}
}

func TestSQLiteRootQualificationOnlyOrdinaryProducerPlans(t *testing.T) {
	for _, lifecycle := range []plan.ChangeKind{"no-op", plan.StartApp, plan.StopApp, plan.RemoveApp} {
		t.Run(string(lifecycle), func(t *testing.T) { testSQLiteRootNonProducerPlan(t, lifecycle) })
	}
}
func testSQLiteRootNonProducerPlan(t *testing.T, lifecycle plan.ChangeKind) {
	f := newSQLiteRootStoreFixture(t)
	f.record(t)
	p := sqliteRootDeploymentFixture(t, f)
	p.Hash = "sha256:" + strings.Repeat("e", 64)
	p.Lifecycle = lifecycle
	if lifecycle == "no-op" {
		p.Kind = plan.NoOp
		p.Lifecycle = ""
	}
	if _, err := f.s.SavePlan(t.Context(), p, f.d); err != nil {
		t.Fatal(err)
	}
	operation := sqliteRootStoreOperation(t, f.s, p, "not-a-producer")
	eligible, err := f.s.SQLiteRootQualificationProducer(t.Context(), data.PersistentExecution{ExecutingOperationID: operation.ID, SourceOperationID: operation.ID}, p, f.d)
	if err != nil || eligible {
		t.Fatal("non-producing plan gained qualification", err)
	}
	if _, err = f.s.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: operation.ID, SourceOperationID: operation.ID}, f.receipt.DatabaseID, sqliteRootFreshObservation(f)); err == nil {
		t.Fatal("non-producing plan wrote a qualification")
	}
}
