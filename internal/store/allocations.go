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
func (s *Store) RecordAllocation(ctx context.Context, receipt data.AllocationReceipt) error {
	if !receipt.Valid() {
		return ErrInvalid
	}
	body, err := json.Marshal(receipt)
	if err != nil || len(body) > 4096 {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return recordAllocationTx(ctx, tx, receipt, body)
	})
}

func recordAllocationTx(ctx context.Context, tx *sql.Tx, receipt data.AllocationReceipt, body []byte) error {
	var app data.AppIncarnationID
	var used bool
	var existing []byte
	err := tx.QueryRowContext(ctx, `SELECT app_id,writer_attempted OR initialized_by IS NOT NULL,allocation
		FROM databases WHERE id=?`, receipt.DatabaseID).Scan(&app, &used, &existing)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if used || app != receipt.IncarnationID {
		return ErrConflict
	}
	if existing != nil {
		if !bytes.Equal(existing, body) {
			return ErrConflict
		}
		return nil
	}
	_, err = tx.ExecContext(ctx, "UPDATE databases SET allocation=? WHERE id=?", body, receipt.DatabaseID)
	return err
}

func readAllocation(ctx context.Context, q dataQuerier, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readAllocationRecord(ctx, q, `SELECT allocation FROM databases
		WHERE id=? AND writer_attempted=0 AND initialized_by IS NULL`, database)
}

func readAllocationRecord(ctx context.Context, q dataQuerier, query string, database data.DatabaseID) (*data.AllocationReceipt, error) {
	var body []byte
	err := q.QueryRowContext(ctx, query, database).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) || err == nil && body == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var receipt data.AllocationReceipt
	if len(body) > 4096 || !decodePointRecord(body, &receipt) || !receipt.Valid() || receipt.DatabaseID != database {
		return nil, &IntegrityError{}
	}
	return &receipt, nil
}

func (s *Store) ReadAllocation(ctx context.Context, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readAllocation(ctx, s.db, database)
}

// RecordWriterAttempt consumes untouched allocation evidence before execution.
func (s *Store) RecordWriterAttempt(ctx context.Context, incarnation data.AppIncarnationID, operationID string) error {
	if !data.ValidID(string(incarnation)) || operationID == "" || len(operationID) > 256 {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE databases SET writer_attempted=1
			WHERE app_id=? AND writer_attempted=0 AND EXISTS (SELECT 1 FROM apps WHERE id=? AND retired_at IS NULL)`,
			incarnation, incarnation)
		return err
	})
}

func (s *Store) AllocationHistory(ctx context.Context, database data.DatabaseID) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM databases
		WHERE id=? AND (allocation IS NOT NULL OR writer_attempted OR initialized_by IS NOT NULL))`, database).Scan(&exists)
	return exists, err
}

func (s *Store) ActiveDataIncarnation(ctx context.Context, app string) (data.AppIncarnationID, error) {
	var id data.AppIncarnationID
	err := s.db.QueryRowContext(ctx, "SELECT id FROM apps WHERE name=? AND retired_at IS NULL", app).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err == nil && !data.ValidID(string(id)) {
		return "", &IntegrityError{}
	}
	return id, err
}

func (s *Store) ReadPreparationEvidence(ctx context.Context, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readPreparationEvidence(ctx, s.db, database)
}

func readPreparationEvidence(ctx context.Context, q dataQuerier, database data.DatabaseID) (*data.AllocationReceipt, error) {
	return readAllocationRecord(ctx, q, "SELECT allocation FROM databases WHERE id=?", database)
}
