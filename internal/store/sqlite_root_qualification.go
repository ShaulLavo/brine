package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
)

// SQLiteRootQualificationProducer admits only a fresh owned Preparing intent.
// Comparison history does not grant filesystem or startup authority.
func (s *Store) SQLiteRootQualificationProducer(ctx context.Context, execution data.PersistentExecution, p plan.Plan, d policy.Desired) (bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	op, err := sqliteRootOperation(ctx, tx, execution.ExecutingOperationID)
	if err != nil {
		return false, err
	}
	if !sqliteRootProducingPlan(p) || op.State.IsTerminal() {
		return false, nil
	}

	b, err := persistentPreparationBasis(ctx, tx, execution, p, d, true)
	if err != nil {
		return false, err
	}
	if err = sqliteRootFreshProducer(ctx, tx, execution, b); err != nil {
		return false, err
	}
	if p.Lifecycle == plan.PrepareData && execution.ExecutingOperationID != execution.SourceOperationID {
		return false, ErrConflict
	}
	for _, mount := range p.DataMounts {
		if err = sqliteRootPreProbeScope(ctx, tx, p, d, mount); err != nil {
			return false, err
		}
		if err = sqliteRootNoActivation(ctx, tx, mount.Database.DatabaseID); errors.Is(err, ErrConflict) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

func sqliteRootFreshProducer(ctx context.Context, q dataQuerier, e data.PersistentExecution, b PersistentPreparationBasis) error {
	op, err := sqliteRootOperation(ctx, q, e.ExecutingOperationID)
	if err != nil {
		return err
	}
	if op.State != ops.Preparing || b.producer != op.ID || b.attempts != 1 || b.latest.Step != "prepare_data" || b.latest.Outcome != "intent" {
		return ErrConflict
	}
	return nil
}

// RecordSQLiteAllocationQualification commits the pending first allocation and
// its captured generation together. A failure inserts neither immutable row.
func (s *Store) RecordSQLiteAllocationQualification(ctx context.Context, execution data.PersistentExecution, receipt data.AllocationReceipt, observed data.SQLiteRootObservation) (result data.SQLiteRootQualification, resultErr error) {
	if s.readOnly {
		return result, ErrInvalid
	}
	raw, err := json.Marshal(receipt)
	if err != nil || len(raw) > 4096 || !receipt.Valid() {
		return result, ErrInvalid
	}
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return result, err
	}
	defer rollbackOnExit(tx, &resultErr)
	if err = sqliteRootFirstAllocation(ctx, tx, execution.ExecutingOperationID, receipt.DatabaseID); err != nil {
		return result, err
	}
	if err = recordAllocationTx(ctx, tx, receipt, raw); err != nil {
		return result, err
	}
	result, err = writeSQLiteRootQualification(ctx, tx, execution, receipt.DatabaseID, observed, "allocation")
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

// RecordSQLiteDeploymentQualification creates comparison history for one fresh
// approved deployment. It is not selectable as a release baseline until that
// exact producing operation's genuine release has committed.
func (s *Store) RecordSQLiteDeploymentQualification(ctx context.Context, execution data.PersistentExecution, database data.DatabaseID, observed data.SQLiteRootObservation) (result data.SQLiteRootQualification, resultErr error) {
	if s.readOnly {
		return result, ErrInvalid
	}
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return result, err
	}
	defer rollbackOnExit(tx, &resultErr)
	result, err = writeSQLiteRootQualification(ctx, tx, execution, database, observed, "release_baseline")
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func sqliteRootOperation(ctx context.Context, q dataQuerier, id string) (Operation, error) {
	return scanOperation(q.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
}
func sqliteRootBinding(ctx context.Context, q dataQuerier, id data.DatabaseID, app string) (data.SQLiteDatabaseBinding, error) {
	var raw []byte
	var inc, name, root, relative string
	err := q.QueryRowContext(ctx, `SELECT d.canonical,d.incarnation_id,d.name,d.root,d.relative_directory FROM data_databases d JOIN data_incarnations i ON i.id=d.incarnation_id WHERE d.id=? AND i.app=?`, id, app).Scan(&raw, &inc, &name, &root, &relative)
	if err != nil {
		return data.SQLiteDatabaseBinding{}, err
	}
	var binding data.SQLiteDatabaseBinding
	if len(raw) > MaxPlanBytes || json.Unmarshal(raw, &binding) != nil || binding.DatabaseID != id || string(binding.IncarnationID) != inc || string(binding.Name) != name || string(binding.Root) != root || binding.RelativeDirectory != relative {
		return binding, &IntegrityError{}
	}
	canonical, err := json.Marshal(binding)
	if err != nil || !bytes.Equal(canonical, raw) {
		return binding, &IntegrityError{}
	}
	return binding, nil
}
func sqliteRootOriginalAllocation(ctx context.Context, q dataQuerier, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readAllocationRecord(ctx, q, "SELECT canonical FROM data_allocations WHERE database_id=?", database)
}

func deriveSQLiteRootQualification(ctx context.Context, q dataQuerier, execution data.PersistentExecution, database data.DatabaseID, observed data.SQLiteRootObservation, origin string) (data.SQLiteRootQualification, error) {
	var result data.SQLiteRootQualification
	op, err := sqliteRootOperation(ctx, q, execution.ExecutingOperationID)
	if err != nil {
		return result, err
	}
	if origin == "allocation" && execution.ExecutingOperationID != execution.SourceOperationID {
		return result, ErrConflict
	}
	p, d, err := loadPlan(ctx, q, op.PlanID)
	if err != nil {
		return result, err
	}
	basis, err := persistentPreparationBasis(ctx, q, execution, p, d, false)
	if err != nil || basis.producer != op.ID {
		return result, errors.Join(ErrConflict, err)
	}

	if op.App != p.App || len(p.Conflicts) != 0 || !sqliteRootProducingPlan(p) || d.Runtime == nil || p.Runtime == nil || *p.Runtime != *d.Runtime || !observed.Valid() || observed.Mapping.Runtime != *d.Runtime || !observed.Root.Admits(observed.Root.Root, d.MinimumFreeDiskBytes) {
		return result, ErrConflict
	}
	binding, err := sqliteRootBinding(ctx, q, database, op.App)
	if err != nil {
		return result, err
	}
	allocation, err := sqliteRootOriginalAllocation(ctx, q, database)
	if err != nil {
		return result, err
	}
	if allocation == nil || allocation.RootProof == nil || allocation.MappingProof == nil || allocation.RootProof.Root != binding.Root || binding.IncarnationID != allocation.IncarnationID || observed.Root.Root != binding.Root || observed.Root.Device != allocation.RootDevice || observed.Root.Inode != allocation.RootInode || observed.Directory.Device != allocation.DirectoryDevice || observed.Directory.Inode != allocation.DirectoryInode {
		return result, ErrConflict
	}
	if err = sqliteRootPlanScope(p, d, binding, *allocation, observed, origin); err != nil {
		return result, err
	}
	intentSequence, intentHash, err := sqliteRootIntentBasis(op, basis, observed)
	if err != nil {
		return result, err
	}
	if err = sqliteRootProtectedDeclaration(ctx, q, p, d, binding); err != nil {
		return result, err
	}
	target, err := json.Marshal(p.Target)
	if err != nil {
		return result, err
	}
	raw, err := json.Marshal(allocation)
	if err != nil {
		return result, err
	}
	result = data.SQLiteRootQualification{OperationID: execution.ExecutingOperationID, ProbeIntentSequence: intentSequence, ProbeIntentSHA256: intentHash, PlanID: op.PlanID, Requester: op.Requester, App: op.App, TargetSHA256: sqliteHash(target), PolicyHash: p.PolicyHash, DesiredHash: p.DesiredHash, DatabaseID: database, IncarnationID: binding.IncarnationID, AllocationSHA256: sqliteHash(raw), Origin: origin, Observation: observed}
	if execution.ExecutingOperationID != execution.SourceOperationID {
		result.SourceOperationID = execution.SourceOperationID
	}

	_, err = result.CanonicalBytes()
	return result, err
}

func sqliteRootPlanScope(p plan.Plan, d policy.Desired, b data.SQLiteDatabaseBinding, a data.AllocationReceipt, o data.SQLiteRootObservation, origin string) error {
	if origin == "allocation" {
		if a.AllocatedAt.Before(o.Root.ObservedAt) || a.AllocatedAt.After(o.CapturedAt) || p.Lifecycle != plan.PrepareData || p.MappingImage != data.MappingProbeImage || !reflect.DeepEqual(a.RootProof, &o.Root) || !reflect.DeepEqual(a.MappingProof, &o.Mapping) {
			return ErrConflict
		}
		return sqliteRootAllocationScope(p, d, b, o)
	}
	if origin != "release_baseline" || p.Lifecycle == plan.PrepareData || p.Managed != nil {
		return ErrConflict
	}
	for _, mount := range p.DataMounts {
		if mount.Database == b && mount.BindingID == b.ReplicaBindingID && mount.HostPath == string(b.Root)+"/"+b.RelativeDirectory && mount.ContainerPath == b.MountPath {
			return nil
		}
	}
	return ErrConflict
}
func sqliteRootAllocationScope(p plan.Plan, d policy.Desired, b data.SQLiteDatabaseBinding, o data.SQLiteRootObservation) error {
	found := false
	for _, root := range p.PreparationRoots {
		if root.Root == b.Root && root.Device == o.Root.Device && root.Inode == o.Root.Inode && root.Filesystem == o.Root.Filesystem {
			found = true
		}
	}
	if !found {
		return ErrConflict
	}
	for _, proposal := range p.DataAllocations {
		if proposal.Database != b {
			continue
		}
		if sqliteRootProposalDeclared(proposal, d) {
			return nil
		}
	}
	return ErrConflict
}
func sqliteRootProposalDestination(p data.AllocationProposal, d data.SQLiteDatabase, destinations []data.Destination) error {
	for _, destination := range destinations {
		if destination.Reference == d.BackupDestination && p.Valid(d, destination) {
			return nil
		}
	}
	return ErrConflict
}

func writeSQLiteRootQualification(ctx context.Context, tx *sql.Tx, execution data.PersistentExecution, database data.DatabaseID, observed data.SQLiteRootObservation, origin string) (data.SQLiteRootQualification, error) {
	if observed.CapturedAt.After(time.Now().UTC()) {
		return data.SQLiteRootQualification{}, ErrInvalid
	}
	result, err := deriveSQLiteRootQualification(ctx, tx, execution, database, observed, origin)
	if err != nil {
		return result, err
	}
	raw, err := result.CanonicalBytes()
	if err != nil {
		return result, err
	}
	var previous []byte
	err = tx.QueryRowContext(ctx, "SELECT canonical FROM data_sqlite_root_qualifications WHERE operation_id=? AND database_id=?", execution.ExecutingOperationID, database).Scan(&previous)
	if err == nil {
		if !bytes.Equal(previous, raw) {
			return result, ErrConflict
		}
		return readSQLiteRootQualification(ctx, tx, execution.ExecutingOperationID, database)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	op, err := sqliteRootOperation(ctx, tx, execution.ExecutingOperationID)
	if err != nil || op.State != ops.Preparing {
		return result, errors.Join(ErrConflict, err)
	}
	var active int
	err = tx.QueryRowContext(ctx, "SELECT count(*) FROM data_active_incarnations WHERE app=? AND incarnation_id=?", result.App, result.IncarnationID).Scan(&active)
	if err != nil || active != 1 {
		return result, errors.Join(ErrConflict, err)
	}
	p, d, err := loadPlan(ctx, tx, op.PlanID)
	if err != nil {
		return result, err
	}
	basis, err := persistentPreparationBasis(ctx, tx, execution, p, d, true)
	if err != nil {
		return result, err
	}
	if err = sqliteRootFreshProducer(ctx, tx, execution, basis); err != nil {
		return result, err
	}

	if origin == "release_baseline" {
		if err = sqliteRootNoActivation(ctx, tx, database); err != nil {
			return result, err
		}
	}
	var source any
	if result.SourceOperationID != "" {
		source = result.SourceOperationID
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_root_qualifications(operation_id,database_id,plan_id,allocation_sha256,sha256,canonical,source_operation_id) VALUES(?,?,?,?,?,?,?)", result.OperationID, database, result.PlanID, result.AllocationSHA256, sqliteHash(raw), raw, source)
	return result, err
}
func sqliteRootNoActivation(ctx context.Context, q dataQuerier, database data.DatabaseID) error {
	var count int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM data_sqlite_epoch_activations a JOIN data_replica_bindings b ON b.id=a.binding_id WHERE b.database_id=?`, database).Scan(&count)
	if err != nil {
		return err
	}
	if count != 0 {
		return ErrConflict
	}
	return nil
}

func sqliteRootFirstAllocation(ctx context.Context, tx *sql.Tx, operation string, database data.DatabaseID) error {
	var count int
	err := tx.QueryRowContext(ctx, "SELECT count(*) FROM data_allocations WHERE database_id=?", database).Scan(&count)
	if err != nil || count == 0 {
		return err
	}
	_, err = readSQLiteRootQualification(ctx, tx, operation, database)
	return err
}

func sqliteRootIntentBasis(op Operation, basis PersistentPreparationBasis, o data.SQLiteRootObservation) (uint64, string, error) {
	at := basis.intent.CreatedAt
	if basis.producer != op.ID || at.Before(op.CreatedAt) || o.Root.ObservedAt.Before(at) || o.Mapping.ObservedAt.Before(at) {
		return 0, "", ErrConflict
	}
	return basis.IntentSequence(), basis.IntentSHA256(), nil
}

func sqliteRootProtectedDeclaration(ctx context.Context, q dataQuerier, p plan.Plan, d policy.Desired, b data.SQLiteDatabaseBinding) error {
	var count int
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM data_admissions WHERE database_id=? AND policy_hash=?", b.DatabaseID, p.PolicyHash).Scan(&count)
	if err != nil || count == 0 {
		return errors.Join(ErrConflict, err)
	}
	replica, err := sqliteRootOriginalReplica(ctx, q, b)
	if err != nil {
		return err
	}
	if p.Lifecycle == plan.PrepareData && !sqliteRootExactPlannedReplica(p, b, replica) {
		return ErrConflict
	}
	proposal := data.AllocationProposal{Database: b, Replica: replica}
	for _, declaration := range d.Databases {
		if err = sqliteRootProposalDestination(proposal, declaration, d.BackupDestinations); err == nil {
			return nil
		}
	}
	return ErrConflict
}
func sqliteRootOriginalReplica(ctx context.Context, q dataQuerier, b data.SQLiteDatabaseBinding) (data.ReplicaBinding, error) {
	var raw []byte
	var epoch, endpoint, bucket, prefix string
	err := q.QueryRowContext(ctx, "SELECT canonical,epoch_id,endpoint,bucket,prefix FROM data_replica_bindings WHERE id=? AND database_id=?", b.ReplicaBindingID, b.DatabaseID).Scan(&raw, &epoch, &endpoint, &bucket, &prefix)
	if err != nil {
		return data.ReplicaBinding{}, err
	}
	var replica data.ReplicaBinding
	if len(raw) > MaxPlanBytes || json.Unmarshal(raw, &replica) != nil || replica.BindingID != b.ReplicaBindingID || replica.DatabaseID != b.DatabaseID || string(replica.EpochID) != epoch || replica.Destination.Endpoint != endpoint || replica.Destination.Bucket != bucket || replica.RemotePrefix != prefix {
		return replica, &IntegrityError{}
	}
	canonical, err := json.Marshal(replica)
	if err != nil || !bytes.Equal(canonical, raw) {
		return replica, &IntegrityError{}
	}
	return replica, nil
}

func sqliteRootProposalDeclared(proposal data.AllocationProposal, d policy.Desired) bool {
	for _, declaration := range d.Databases {
		if sqliteRootProposalDestination(proposal, declaration, d.BackupDestinations) == nil {
			return true
		}
	}
	return false
}

func sqliteRootExactPlannedReplica(p plan.Plan, b data.SQLiteDatabaseBinding, r data.ReplicaBinding) bool {
	for _, proposal := range p.DataAllocations {
		if proposal.Database == b && proposal.Replica == r {
			return true
		}
	}
	return false
}

func sqliteRootProducingPlan(p plan.Plan) bool {
	if p.Lifecycle == plan.PrepareData {
		return p.Kind == plan.Create
	}
	return (p.Kind == plan.Create || p.Kind == plan.Update) && (p.Lifecycle == "" || p.Lifecycle == plan.ReviseReplica)
}

func sqliteRootPreProbeScope(ctx context.Context, q dataQuerier, p plan.Plan, d policy.Desired, mount data.Mount) error {
	binding, err := sqliteRootBinding(ctx, q, mount.Database.DatabaseID, p.App)
	if err != nil {
		return err
	}
	allocation, err := sqliteRootOriginalAllocation(ctx, q, binding.DatabaseID)
	if err != nil {
		return err
	}
	if binding != mount.Database || allocation == nil || allocation.RootProof == nil || allocation.MappingProof == nil || binding.IncarnationID != allocation.IncarnationID || binding.Root != allocation.RootProof.Root {
		return ErrConflict
	}
	var active int
	err = q.QueryRowContext(ctx, "SELECT count(*) FROM data_active_incarnations WHERE app=? AND incarnation_id=?", p.App, binding.IncarnationID).Scan(&active)
	if err != nil || active != 1 {
		return errors.Join(ErrConflict, err)
	}
	if err = sqliteRootPlanScope(p, d, binding, *allocation, data.SQLiteRootObservation{}, "release_baseline"); err != nil {
		return err
	}
	return sqliteRootProtectedDeclaration(ctx, q, p, d, binding)
}
