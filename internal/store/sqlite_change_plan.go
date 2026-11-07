package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func (s *Store) SaveSQLiteChangePlan(ctx context.Context, manifest sqliteswap.Manifest, review sqliteswap.Review) (string, error) {
	raw, err := sqliteswap.EncodeManifest(manifest)
	if s.readOnly || err != nil {
		return "", ErrInvalid
	}
	reviewed, err := sqliteswap.EncodeReview(review)
	if err != nil || sqliteHash(reviewed) != manifest.Review.SHA256 || len(reviewed) != manifest.Review.Size || review.Migration.Source != manifest.Source || review.Migration.Destination != manifest.Destination || review.BudgetSHA256 != changeBudgetHash(manifest.Budget) {
		return "", ErrInvalid
	}
	id := "sha256:" + sqliteHash(raw)
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if err = checkSQLiteTaskDatabase(ctx, tx, manifest.Facts.App, manifest.Facts.DatabaseID); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_reviews VALUES(?,?) ON CONFLICT(id) DO NOTHING", manifest.Review.SHA256, reviewed); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_plans VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING", id, manifest.Purpose, manifest.Requester.String(), manifest.Facts.App, manifest.Facts.DatabaseID, manifest.Review.SHA256, raw); err != nil {
		return "", err
	}
	_, err = readSQLiteChangePlan(ctx, tx, id)
	if err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func readSQLiteChangePlan(ctx context.Context, q dataQuerier, id string) (sqliteswap.Manifest, error) {
	var kind, requester, app, review string
	var database data.DatabaseID
	var raw, reviewed []byte
	err := q.QueryRowContext(ctx, "SELECT kind,requester,app,database_id,review_id,canonical FROM data_sqlite_change_plans WHERE id=?", id).Scan(&kind, &requester, &app, &database, &review, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sqliteswap.Manifest{}, ErrNotFound
	}
	if err != nil {
		return sqliteswap.Manifest{}, err
	}
	m, err := sqliteswap.DecodeManifest(raw)
	if err != nil || "sha256:"+sqliteHash(raw) != id || string(m.Purpose) != kind || m.Requester.String() != requester || m.Facts.App != app || m.Facts.DatabaseID != database || m.Review.SHA256 != review {
		return m, &IntegrityError{}
	}
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM data_sqlite_change_reviews WHERE id=?", review).Scan(&reviewed); err != nil {
		return m, err
	}
	r, err := sqliteswap.DecodeReview(reviewed)
	if err != nil || sqliteHash(reviewed) != review || len(reviewed) != m.Review.Size || r.Migration.Source != m.Source || r.Migration.Destination != m.Destination || r.BudgetSHA256 != changeBudgetHash(m.Budget) {
		return m, &IntegrityError{}
	}
	return m, nil
}
func (s *Store) ReadSQLiteChangePlan(ctx context.Context, id string) (sqliteswap.Manifest, error) {
	return readSQLiteChangePlan(ctx, s.db, id)
}
func (s *Store) ReadSQLiteChangeReview(ctx context.Context, planID, requester string, offset, limit int) ([]byte, error) {
	if offset < 0 || limit < 1 || limit > sqliteswap.ReviewChunkLimit {
		return nil, ErrInvalid
	}
	m, err := readSQLiteChangePlan(ctx, s.db, planID)
	if err != nil || m.Requester.String() != requester {
		return nil, errors.Join(ErrConflict, err)
	}
	var raw []byte
	if err = s.db.QueryRowContext(ctx, "SELECT canonical FROM data_sqlite_change_reviews WHERE id=?", m.Review.SHA256).Scan(&raw); err != nil {
		return nil, err
	}
	if offset > len(raw) {
		return nil, ErrInvalid
	}
	return bytes.Clone(raw[offset:min(len(raw), offset+limit)]), nil
}
func (s *Store) SaveSQLiteChangeInput(ctx context.Context, in sqliteswap.Input) (string, error) {
	raw, err := sqliteswap.EncodeInput(in)
	if s.readOnly || err != nil {
		return "", ErrInvalid
	}
	m, err := readSQLiteChangePlan(ctx, s.db, in.PlanID)
	if err != nil || m.Facts.App != in.App {
		return "", errors.Join(ErrConflict, err)
	}
	id := sqliteHash(raw)
	_, err = s.db.ExecContext(ctx, "INSERT INTO data_sqlite_change_inputs VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING", id, in.App, in.PlanID, in.OriginalOperationID, in.Disposition, raw)
	return id, err
}
func readSQLiteChangeOperation(ctx context.Context, q dataQuerier, id string) (ops.Operation, sqliteswap.Input, error) {
	op, err := scanOperation(q.QueryRowContext(ctx, "SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?", id))
	if err != nil {
		return op, sqliteswap.Input{}, err
	}
	var in, columns sqliteswap.Input
	var raw []byte
	err = q.QueryRowContext(ctx, "SELECT app,plan_id,original_operation_id,disposition,canonical FROM data_sqlite_change_inputs WHERE id=?", op.SecretRef).Scan(&columns.App, &columns.PlanID, &columns.OriginalOperationID, &columns.Disposition, &raw)
	if err != nil {
		return op, in, err
	}
	in, err = sqliteswap.DecodeInput(raw)
	if err != nil || in != columns || sqliteHash(raw) != op.SecretRef || in.App != op.App || in.OriginalOperationID != op.RecoveryOf || (op.Kind == ops.SQLiteMigrate) != (in.OriginalOperationID == "") || op.Kind != ops.SQLiteMigrate && op.Kind != ops.SQLiteChangeResolve {
		return op, in, &IntegrityError{}
	}
	m, err := readSQLiteChangePlan(ctx, q, in.PlanID)
	if err != nil || m.Requester.String() != op.Requester {
		return op, in, errors.Join(ErrConflict, err)
	}
	return op, in, nil
}

func changePlanID(id string) bool {
	return len(id) == 71 && strings.HasPrefix(id, "sha256:") && data.ValidCatalogHash(id[7:])
}

func changeBudgetHash(b sqliteswap.ResourceBudget) string {
	sha, err := b.SHA256()
	if err != nil {
		return ""
	}
	return sha
}
