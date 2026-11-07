package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type sqliteEpochActivation struct {
	AttemptOperationID string                 `json:"attempt_operation_id"`
	EpochID            data.ReplicaEpochID    `json:"epoch_id"`
	BindingID          data.ReplicaBindingID  `json:"binding_id"`
	Version            uint64                 `json:"version"`
	AccessID           string                 `json:"access_id"`
	Allocation         data.AllocationReceipt `json:"allocation"`
	Replica            data.ReplicaBinding    `json:"replica"`
}

func (j *SQLiteChangeJournal) admitEpoch(ctx context.Context, q dataQuerier, state SQLiteChangeState, next data.ReplicaBinding, accessID string, now time.Time) error {
	p, err := readReplicaPermit(ctx, q, state.Manifest.Facts.DatabaseID)
	if err != nil || p.Replica.EpochID != state.Attempt.SourceEpochID || !next.Committed {
		return errors.Join(ErrConflict, err)
	}
	expected := p.Replica
	expected.EpochID, expected.RemotePrefix = state.Attempt.NewEpochID, state.Manifest.NewPrefix
	expected.ConfigContent, expected.ConfigFile, expected.ConfigSHA256 = next.ConfigContent, next.ConfigFile, next.ConfigSHA256
	expected.UnitSHA256, expected.CredentialVersion, expected.CredentialFile = next.UnitSHA256, next.CredentialVersion, next.CredentialFile
	if next != expected {
		return ErrConflict
	}
	p.Replica = next
	if err = j.store.validateReplicaPermit(ctx, q, p); err != nil {
		return err
	}
	a, r, err := readSQLiteEpochAccess(ctx, q, accessID)
	if err != nil || !epochAccessFresh(a, r, now) || a.PlanID != state.Attempt.PlanID || a.EpochID != next.EpochID || a.BindingID != next.BindingID || a.Prefix != next.RemotePrefix || a.Destination != next.Destination || a.Version != next.CredentialVersion {
		return errors.Join(ErrConflict, err)
	}
	var epoch, predecessor, operation string
	if err = q.QueryRowContext(ctx, "SELECT epoch_id,predecessor,operation_id FROM data_sqlite_epochs WHERE epoch_id=? AND binding_id=?", next.EpochID, next.BindingID).Scan(&epoch, &predecessor, &operation); err != nil || predecessor != string(state.Attempt.SourceEpochID) || operation != state.Attempt.OperationID {
		return errors.Join(ErrConflict, err)
	}
	var count int
	if err = q.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_epoch_activations WHERE epoch_id=?", next.EpochID).Scan(&count); err != nil || count != 0 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}
func (j *SQLiteChangeJournal) activateEpoch(ctx context.Context, tx *sql.Tx, state SQLiteChangeState, o SQLiteChangeObservation, next data.ReplicaBinding, accessID string) error {
	original, err := readPreparationEvidence(ctx, tx, state.Manifest.Facts.DatabaseID)
	if err != nil || original == nil || o.Candidate == nil {
		return errors.Join(ErrConflict, err)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	var version uint64
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(max(version),0)+1 FROM data_replica_commits WHERE binding_id=?", next.BindingID).Scan(&version); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_replica_commits VALUES(?,?,?)", next.BindingID, version, raw); err != nil {
		return err
	}
	allocation := *original
	allocation.DirectoryDevice, allocation.DirectoryInode = o.Candidate.Directory.Device, o.Candidate.Directory.Inode
	a := sqliteEpochActivation{AttemptOperationID: state.Attempt.OperationID, EpochID: next.EpochID, BindingID: next.BindingID, Version: version, AccessID: accessID, Allocation: allocation, Replica: next}
	canonical, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_epoch_activations VALUES(?,?,?,?,?)", a.EpochID, a.BindingID, a.Version, a.AccessID, canonical)
	return err
}
func checkSQLiteChangeActivation(ctx context.Context, q dataQuerier, state SQLiteChangeState) error {
	a, err := readSQLiteEpochActivationRecord(ctx, q, state.Attempt.NewEpochID)
	if err != nil {
		return err
	}
	return qualifySQLiteActivationAllocation(a, state)
}
func readSQLiteEpochActivation(ctx context.Context, q dataQuerier, epoch data.ReplicaEpochID) (sqliteEpochActivation, error) {
	a, err := readSQLiteEpochActivationRecord(ctx, q, epoch)
	if err != nil {
		return a, err
	}
	state, err := readSQLiteChangeAttemptHistory(ctx, q, a.AttemptOperationID)
	if err != nil {
		return a, err
	}
	if err = readSQLiteChangeCompletionEvidence(ctx, q, &state); err != nil {
		return a, err
	}
	return a, qualifySQLiteActivationAllocation(a, state)
}
func qualifySQLiteActivationAllocation(a sqliteEpochActivation, state SQLiteChangeState) error {
	if state.Completion == nil || state.Completion.Outcome != sqliteswap.Completed || state.Candidate == nil || a.AttemptOperationID != state.Attempt.OperationID || a.EpochID != state.Attempt.NewEpochID || a.BindingID != state.Attempt.BindingID || a.Allocation.DatabaseID != state.Manifest.Facts.DatabaseID || a.Allocation.IncarnationID != state.Manifest.Facts.IncarnationID || a.Allocation.DirectoryDevice != state.Candidate.Directory.Device || a.Allocation.DirectoryInode != state.Candidate.Directory.Inode {
		return &IntegrityError{}
	}
	return nil
}
func readSQLiteEpochActivationRecord(ctx context.Context, q dataQuerier, epoch data.ReplicaEpochID) (sqliteEpochActivation, error) {
	var a sqliteEpochActivation
	var binding data.ReplicaBindingID
	var version uint64
	var access string
	var raw, replica []byte
	err := q.QueryRowContext(ctx, "SELECT binding_id,version,access_id,canonical FROM data_sqlite_epoch_activations WHERE epoch_id=?", epoch).Scan(&binding, &version, &access, &raw)
	if err != nil {
		return a, err
	}
	if len(raw) > 65536 || json.Unmarshal(raw, &a) != nil || a.EpochID != epoch || a.BindingID != binding || a.Version != version || a.AccessID != access || !a.Allocation.Valid() {
		return a, &IntegrityError{}
	}
	canonical, err := json.Marshal(a)
	if err != nil || string(canonical) != string(raw) {
		return a, &IntegrityError{}
	}
	var predecessor, attempt string
	err = q.QueryRowContext(ctx, "SELECT predecessor,operation_id FROM data_sqlite_epochs WHERE epoch_id=? AND binding_id=?", epoch, binding).Scan(&predecessor, &attempt)
	if err != nil || attempt != a.AttemptOperationID {
		return a, errors.Join(&IntegrityError{}, err)
	}
	var before data.ReplicaEpochID
	if err = q.QueryRowContext(ctx, "SELECT json_extract(canonical,'$.epoch_id') FROM data_replica_commits WHERE binding_id=? AND version=?", binding, version-1).Scan(&before); err != nil || string(before) != predecessor {
		return a, errors.Join(&IntegrityError{}, err)
	}
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM data_replica_commits WHERE binding_id=? AND version=?", binding, version).Scan(&replica); err != nil {
		return a, err
	}
	encoded, err := json.Marshal(a.Replica)
	if err != nil || string(replica) != string(encoded) || a.Replica.EpochID != epoch || a.Replica.BindingID != binding {
		return a, &IntegrityError{}
	}
	qualified, r, err := readSQLiteEpochAccess(ctx, q, access)
	if err != nil || qualified.EpochID != epoch || qualified.BindingID != binding || r.Version != a.Replica.CredentialVersion {
		return a, errors.Join(&IntegrityError{}, err)
	}
	return a, nil
}
func readCurrentSQLiteAllocation(ctx context.Context, q dataQuerier, database data.DatabaseID) (*data.AllocationReceipt, error) {
	original, err := readAllocationRecord(ctx, q, "SELECT canonical FROM data_allocations WHERE database_id=?", database)
	if err != nil || original == nil {
		return original, err
	}
	var epoch data.ReplicaEpochID
	err = q.QueryRowContext(ctx, `SELECT a.epoch_id FROM data_sqlite_epoch_activations a JOIN data_replica_bindings b ON b.id=a.binding_id WHERE b.database_id=? ORDER BY a.version DESC LIMIT 1`, database).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return original, nil
	}
	if err != nil {
		return nil, err
	}
	activated, err := readSQLiteEpochActivation(ctx, q, epoch)
	if err != nil {
		return nil, err
	}
	expected := *original
	expected.DirectoryDevice, expected.DirectoryInode = activated.Allocation.DirectoryDevice, activated.Allocation.DirectoryInode
	if !sqliteSameJSON(expected, activated.Allocation) {
		return nil, &IntegrityError{}
	}
	receipt := activated.Allocation
	return &receipt, nil
}
func (s *Store) ReadCurrentSQLiteAllocation(ctx context.Context, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readCurrentSQLiteAllocation(ctx, s.db, database)
}

func checkSQLiteEpochDestinationOwner(ctx context.Context, q dataQuerier, endpoint, bucket, prefix string, owner data.ReplicaBindingID) (resultErr error) {
	rows, err := q.QueryContext(ctx, "SELECT binding_id,prefix FROM data_sqlite_epochs WHERE endpoint=? AND bucket=?", endpoint, bucket)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	for rows.Next() {
		var binding data.ReplicaBindingID
		var existing string
		if err = rows.Scan(&binding, &existing); err != nil {
			return err
		}
		if binding != owner && (strings.HasPrefix(prefix, existing) || strings.HasPrefix(existing, prefix)) {
			return ErrConflict
		}
	}
	return rows.Err()
}
