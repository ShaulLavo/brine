package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
)

func (s *Store) CredentialReceipt(ctx context.Context, binding data.ReplicaBindingID, version uint64) (CredentialRecord, error) {
	return readCredentialReceipt(ctx, s.db, binding, version)
}

func readCredentialReceipt(ctx context.Context, q catalogQuery, binding data.ReplicaBindingID, version uint64) (CredentialRecord, error) {
	if !data.ValidID(string(binding)) {
		return CredentialRecord{}, ErrInvalid
	}
	row := q.QueryRowContext(ctx, `SELECT s.id,s.name,s.version,s.artifact FROM secrets s
		JOIN databases d ON d.id=s.database_id AND d.app_id=s.app_id
		WHERE s.kind='active_credential' AND d.binding_id=? AND (?=0 OR s.version=?) ORDER BY s.version DESC LIMIT 1`, binding, version, version)
	record, err := scanCredentialReceipt(row)
	if err == nil && record.BindingID != binding {
		return CredentialRecord{}, &IntegrityError{}
	}
	return record, err
}

func (s *Store) CredentialReceiptForReference(ctx context.Context, ref string, version uint64) (CredentialRecord, error) {
	if ref == "" || version == 0 {
		return CredentialRecord{}, ErrInvalid
	}
	row := s.db.QueryRowContext(ctx, `SELECT id,name,version,artifact FROM secrets
		WHERE kind='active_credential' AND name=? AND version=? AND
		  (SELECT count(*) FROM secrets WHERE kind='active_credential' AND name=? AND version=?)=1`,
		ref, version, ref, version)
	return scanCredentialReceipt(row)
}

func scanCredentialReceipt(row *sql.Row) (CredentialRecord, error) {
	var id, ref string
	var version uint64
	var body []byte
	var record CredentialRecord
	err := row.Scan(&id, &ref, &version, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return record, ErrNotFound
	}
	if err != nil {
		return record, err
	}
	if len(body) > 8192 || !decodePointRecord(body, &record) || record.Kind != "receipt" || !data.ValidID(id) || record.ID != id || record.CredentialRef != ref || record.Version != version || version == 0 || record.ReceivedAt.IsZero() {
		return record, &IntegrityError{}
	}
	return record, nil
}
