package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
)

// SQLiteProspectiveAccessSelector always names a delivered version. ReceiptID
// may further disambiguate it. No zero/latest or predecessor selector exists.
type SQLiteProspectiveAccessSelector struct {
	PlanID       string
	EpochID      data.ReplicaEpochID
	Version      uint64
	ReceiptID    string
	TargetSHA256 string
}

type SQLiteProspectiveAccess struct {
	ID         string
	Access     SQLiteEpochAccess
	Credential CredentialRecord
}

// ReadSQLiteProspectiveEpochAccess returns reference-only, exact delivered
// access for a proposed epoch. It does not activate the epoch, read a private
// packet or authorize mutation. Callers probe storage after this read returns.
func (s *Store) ReadSQLiteProspectiveEpochAccess(ctx context.Context, requester string, selection SQLiteProspectiveAccessSelector) (SQLiteProspectiveAccess, error) {
	if !changePlanID(selection.PlanID) || !data.ValidID(string(selection.EpochID)) || selection.Version == 0 || !data.ValidCatalogHash(selection.TargetSHA256) || selection.ReceiptID != "" && !data.ValidID(selection.ReceiptID) {
		return SQLiteProspectiveAccess{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SQLiteProspectiveAccess{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m, err := readSQLiteChangePlan(ctx, tx, selection.PlanID)
	if err != nil || m.Requester.String() != requester || m.NewEpoch != selection.EpochID || m.Facts.TargetSHA256 != selection.TargetSHA256 {
		return SQLiteProspectiveAccess{}, errors.Join(ErrConflict, err)
	}
	id, err := selectSQLiteProspectiveAccess(ctx, tx, selection)
	if err != nil {
		return SQLiteProspectiveAccess{}, err
	}
	access, record, err := readSQLiteEpochAccess(ctx, tx, id)
	if err != nil || access.Version != selection.Version || access.EpochID != selection.EpochID || access.PlanID != selection.PlanID || !epochAccessFresh(access, record, s.changeNow()) {
		return SQLiteProspectiveAccess{}, errors.Join(ErrConflict, err)
	}
	result := SQLiteProspectiveAccess{ID: id, Access: access, Credential: record}
	return result, tx.Commit()
}
func selectSQLiteProspectiveAccess(ctx context.Context, q dataQuerier, s SQLiteProspectiveAccessSelector) (id string, resultErr error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM data_sqlite_epoch_access WHERE plan_id=? AND epoch_id=? AND json_extract(canonical,'$.version')=? AND (?='' OR receipt_id=?) ORDER BY id LIMIT 2`, s.PlanID, s.EpochID, s.Version, s.ReceiptID, s.ReceiptID)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	count := 0
	for rows.Next() {
		if err = rows.Scan(&id); err != nil {
			return "", err
		}
		count++
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	if count == 0 {
		return "", ErrNotFound
	}
	if count != 1 {
		return "", ErrConflict
	}
	return id, nil
}
