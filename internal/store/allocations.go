package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
)

// RecordAllocation persists affirmative host evidence before any writer starts.
// The store does not inspect/create files. Callers hold the host mutation lock.
func (s *Store) RecordAllocation(ctx context.Context, receipt data.AllocationReceipt) (resultErr error) {
	if !receipt.Valid() {
		return ErrInvalid
	}
	raw, err := json.Marshal(receipt)
	if err != nil || len(raw) > 4096 {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackOnExit(tx, &resultErr)
	if err = recordAllocationTx(ctx, tx, receipt, raw); err != nil {
		return err
	}

	return tx.Commit()
}
func recordAllocationTx(ctx context.Context, tx *sql.Tx, receipt data.AllocationReceipt, raw []byte) error {
	var incarnation string
	var err error
	if err = tx.QueryRowContext(ctx, "SELECT incarnation_id FROM data_databases WHERE id=?", receipt.DatabaseID).Scan(&incarnation); err != nil {
		return err
	}
	if incarnation != string(receipt.IncarnationID) {
		return ErrConflict
	}
	var history int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM data_writer_history WHERE database_id=?", receipt.DatabaseID).Scan(&history); err != nil {
		return err
	}
	if history != 0 {
		return ErrConflict
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_allocations VALUES(?,?) ON CONFLICT(database_id) DO NOTHING", receipt.DatabaseID, raw); err != nil {
		return err
	}
	var existing []byte
	if err = tx.QueryRowContext(ctx, "SELECT canonical FROM data_allocations WHERE database_id=?", receipt.DatabaseID).Scan(&existing); err != nil {
		return err
	}
	if !bytes.Equal(existing, raw) {
		return ErrConflict
	}
	return nil
}

func readAllocation(ctx context.Context, q dataQuerier, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readAllocationRecord(ctx, q, "SELECT canonical FROM data_allocations a WHERE database_id=? AND NOT EXISTS(SELECT 1 FROM data_writer_history h WHERE h.database_id=a.database_id) AND NOT EXISTS(SELECT 1 FROM data_sqlite_epoch_activations e JOIN data_replica_bindings b ON b.id=e.binding_id WHERE b.database_id=a.database_id)", database)
}

// readAllocationRecord decodes one canonical allocation receipt row.
func readAllocationRecord(ctx context.Context, q dataQuerier, query string, database data.DatabaseID) (*data.AllocationReceipt, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, query, database).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var receipt data.AllocationReceipt
	if len(raw) > 4096 || json.Unmarshal(raw, &receipt) != nil || !receipt.Valid() || receipt.DatabaseID != database {
		return nil, &IntegrityError{}
	}
	encoded, err := json.Marshal(receipt)
	if err != nil || !bytes.Equal(encoded, raw) {
		return nil, &IntegrityError{}
	}
	return &receipt, nil
}
func (s *Store) ReadAllocation(ctx context.Context, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readAllocation(ctx, s.db, database)
}

// RecordWriterAttempt consumes untouched absence evidence, including unknown
// start outcomes. It does not imply that the writer or its health check succeeded.
func (s *Store) RecordWriterAttempt(ctx context.Context, incarnation data.AppIncarnationID, operationID string) error {
	if !data.ValidID(string(incarnation)) || operationID == "" || len(operationID) > 256 {
		return ErrInvalid
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO data_writer_history SELECT id,? FROM data_databases WHERE incarnation_id=? ON CONFLICT(database_id,operation_id) DO NOTHING", operationID, incarnation)
	return err
}

// AllocationHistory distinguishes a never-allocated reservation from retained
// allocation/writer evidence. Callers must not recreate an old missing directory.
func (s *Store) AllocationHistory(ctx context.Context, database data.DatabaseID) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM data_allocations WHERE database_id=? UNION ALL SELECT 1 FROM data_writer_history WHERE database_id=?)", database, database).Scan(&exists)
	return exists != 0, err
}
func (s *Store) ActiveDataIncarnation(ctx context.Context, app string) (data.AppIncarnationID, error) {
	var id data.AppIncarnationID
	err := s.db.QueryRowContext(ctx, "SELECT incarnation_id FROM data_active_incarnations WHERE app=?", app).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err == nil && !data.ValidID(string(id)) {
		return "", &IntegrityError{}
	}
	return id, err
}

// ReadPreparationEvidence retains measured root/mapping evidence after the
// untouched-empty receipt has been consumed. It grants no empty-schema proof.
func (s *Store) ReadPreparationEvidence(ctx context.Context, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readPreparationEvidence(ctx, s.db, database)
}

func readPreparationEvidence(ctx context.Context, q dataQuerier, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readCurrentSQLiteAllocation(ctx, q, database)
}
