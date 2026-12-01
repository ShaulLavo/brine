package store

import (
	"context"
	"database/sql"

	"github.com/ShaulLavo/brine/internal/data"
)

type ReadinessBinding struct {
	App    string
	Engine data.EngineKind
	SQLite data.SQLiteDatabaseBinding
}

func (s *Store) ReadReadinessBindings(ctx context.Context, limit int) ([]ReadinessBinding, error) {
	if !s.readOnly || limit < 1 || limit > 16 {
		return nil, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT d.id FROM databases d
		JOIN apps a ON a.id=d.app_id WHERE a.retired_at IS NULL ORDER BY a.name,d.name LIMIT ?`, limit+1)
	if err != nil {
		return nil, err
	}
	ids, err := scanDatabaseIDs(rows)
	if err != nil {
		return nil, err
	}
	if len(ids) > limit {
		return nil, ErrInvalid
	}
	out := make([]ReadinessBinding, 0, len(ids))
	for _, id := range ids {
		record, err := readSQLiteDatabase(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if err := s.validateReplicaPermit(ctx, tx, record.permit()); err != nil {
			return nil, err
		}
		out = append(out, ReadinessBinding{App: record.app, Engine: data.EngineSQLite, SQLite: record.database})
	}
	return out, tx.Commit()
}
