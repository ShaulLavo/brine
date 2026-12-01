package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqlitestatus"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

// SQLiteStatusFacts reads protected current scope without startup admission,
// mutation locks, schema observations or migrations. Uncommitted data is visible.
type SQLiteStatusFacts struct {
	Facts      sqlitestatus.Facts
	Replica    data.ReplicaBinding
	Credential *CredentialRecord
}

func (s *Store) ReadSQLiteStatus(ctx context.Context, app, database string) (SQLiteStatusFacts, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SQLiteStatusFacts{}, err
	}
	defer func() { _ = tx.Rollback() }()
	permit, err := s.sqliteStatusPermit(ctx, tx, app, database)
	if err != nil {
		return SQLiteStatusFacts{}, err
	}
	b := permit.Replica
	out := SQLiteStatusFacts{Replica: b, Facts: sqlitestatus.Facts{App: app, Database: string(permit.Database.Name), DatabaseID: string(permit.Database.DatabaseID), BindingID: string(b.BindingID), EpochID: string(b.EpochID), Committed: b.Committed, Credential: sqlitestatus.Credential{State: "missing"}, Lifecycle: sqlitestatus.Lifecycle{State: "unknown"}, Fences: []sqlitestatus.Fence{}}}
	for _, f := range permit.Fences {
		if f.State == data.FenceHeld {
			out.Facts.Fences = append(out.Facts.Fences, sqlitestatus.Fence{ID: string(f.ID), OwnerOperation: f.OperationID})
		}
	}
	out.Facts.LastVerified, err = sqliteStatusVerification(ctx, tx, app, permit)
	if err != nil {
		return SQLiteStatusFacts{}, err
	}
	out.Facts.LastVerified, err = sqliteStatusInitialization(ctx, tx, out)
	if err != nil {
		return SQLiteStatusFacts{}, err
	}
	record, err := sqliteStatusCredential(ctx, tx, app, b)
	if err == nil {
		out.Credential = &record
		out.Facts.Credential = sqlitestatus.Credential{State: "available", Version: record.Version, ReceivedAt: &record.ReceivedAt, ExpiresAt: record.ExpiresAt}
	} else if !errors.Is(err, ErrNotFound) {
		return SQLiteStatusFacts{}, err
	}
	if err := tx.Commit(); err != nil {
		return SQLiteStatusFacts{}, err
	}
	return out, nil
}
func (s *Store) sqliteStatusPermit(ctx context.Context, tx *sql.Tx, app, database string) (ReplicaPermit, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.id FROM databases d JOIN apps a ON a.id=d.app_id WHERE a.name=? AND a.retired_at IS NULL AND (?='' OR d.name=?) ORDER BY d.name LIMIT 2`, app, database, database)
	if err != nil {
		return ReplicaPermit{}, err
	}
	ids := []data.DatabaseID{}
	for rows.Next() {
		var id data.DatabaseID
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return ReplicaPermit{}, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return ReplicaPermit{}, err
	}
	if len(ids) != 1 {
		return ReplicaPermit{}, ErrNotFound
	}
	p, err := readReplicaPermit(ctx, tx, ids[0])
	if err != nil {
		return p, err
	}
	return p, s.validateReplicaPermit(ctx, tx, p)
}
func sqliteStatusCredential(ctx context.Context, q catalogQuery, app string, b data.ReplicaBinding) (CredentialRecord, error) {
	r, err := readCredentialReceipt(ctx, q, b.BindingID, b.CredentialVersion)
	if err != nil {
		return CredentialRecord{}, err
	}
	if r.App != app || r.EpochID != b.EpochID || r.Destination != b.Destination.Reference || r.CredentialRef != b.Destination.CredentialRef {
		return CredentialRecord{}, &IntegrityError{}
	}
	return r, nil
}

// Restore-point rows alone record uploads, not independent verification. Only
// succeeded restore tasks with their exact input and canonical outcome qualify.
func sqliteStatusVerification(ctx context.Context, tx *sql.Tx, app string, permit ReplicaPermit) (*sqlitestatus.Verified, error) {
	b := permit.Replica
	row := tx.QueryRowContext(ctx, `SELECT o.id,COALESCE(o.plan_id,''),o.requester,o.idempotency_key,o.state,
        o.created_at,o.updated_at,o.kind,o.app,o.secret_ref,o.recovery_of
        FROM operations o WHERE o.kind='restore_test' AND o.state='succeeded' AND o.app_id=? AND o.app=?
        AND (json_extract(CAST(o.outcome AS TEXT),'$.receipt.source.litestream_ltx.binding_id')=? OR json_extract(CAST(o.outcome AS TEXT),'$.receipt.source.sqlite_snapshot.binding_id')=?)
        AND (json_extract(CAST(o.outcome AS TEXT),'$.receipt.source.litestream_ltx.epoch')=? OR json_extract(CAST(o.outcome AS TEXT),'$.receipt.source.sqlite_snapshot.epoch')=?)
        ORDER BY julianday(json_extract(CAST(o.outcome AS TEXT),'$.receipt.observed_at')) DESC,o.id DESC LIMIT 1`,
		permit.Database.IncarnationID, app, b.BindingID, b.BindingID, b.EpochID, b.EpochID)
	op, err := scanOperation(row)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var raw, input []byte
	var hash string
	err = tx.QueryRowContext(ctx, "SELECT outcome,input,input_hash FROM operations WHERE id=?", op.ID).Scan(&raw, &input, &hash)
	if err != nil || digest(input) != hash || len(raw) > ops.MaxTaskOutcomeBytes {
		return nil, &IntegrityError{}
	}
	outcome, err := strictjson.Object(raw, "receipt")
	if err != nil {
		return nil, &IntegrityError{}
	}
	receipt, err := restore.DecodeReceipt(outcome["receipt"])
	if err != nil || receipt.OperationID != op.ID || !sqliteStatusSource(receipt.Source, b) {
		return nil, &IntegrityError{}
	}
	selected, err := decodeSQLiteStatusInput(input, op, app, string(permit.Database.Name), receipt)
	if err != nil {
		return nil, err
	}
	if selected.Point != "" {
		scope := sqlitePointScope{app: app, database: permit.Database.Name, permit: &permit}
		point, err := resolveSQLitePoint(ctx, tx, selected.Point, scope)
		if err != nil || !sqliteStatusMatchesPoint(receipt, point) {
			return nil, &IntegrityError{}
		}
	}
	return &sqlitestatus.Verified{OperationID: op.ID, Source: receipt.Source, VerifiedAt: receipt.ObservedAt, InvariantCheck: receipt.InvariantCheck}, nil
}

func decodeSQLiteStatusInput(raw []byte, op ops.Operation, app, database string, receipt restore.SQLiteReceipt) (ops.RestoreTaskInput, error) {
	input, err := decodeRestoreTaskInput(raw, op.Requester, op.SecretRef)
	if err != nil || input.App != app || input.Database != "" && input.Database != database {
		return input, &IntegrityError{}
	}
	if input.Point == "" && receipt.Source.LTX == nil {
		return input, &IntegrityError{}
	}
	if input.TXID != "" && (receipt.Source.LTX == nil || strings.TrimLeft(strings.ToLower(input.TXID), "0") != strconv.FormatUint(receipt.Source.LTX.TXID, 16)) {
		return input, &IntegrityError{}
	}
	return input, nil
}

func sqliteStatusSource(s restore.SQLiteSource, b data.ReplicaBinding) bool {
	if l := s.LTX; l != nil {
		return s.Kind == restore.LitestreamLTX && l.BindingID == string(b.BindingID) && l.Epoch == string(b.EpochID)
	}
	p := s.Snapshot
	return p != nil && s.Kind == restore.SQLiteSnapshot && p.BindingID == string(b.BindingID) && p.Epoch == string(b.EpochID) && p.ObjectKey == strings.TrimSuffix(b.RemotePrefix, "/")+"/restore-points/"+p.PointID+"/snapshot.sqlite"
}

func sqliteStatusMatchesPoint(receipt restore.SQLiteReceipt, selection sqlitePointSelection) bool {
	point := selection.point
	if receipt.Schema.State != restore.SchemaState(point.Schema.State) || receipt.Schema.Marker != point.Schema.Marker || receipt.Schema.CatalogSHA256 != point.Schema.CatalogSHA256 {
		return false
	}
	if selection.prepared != nil && (receipt.Coverage == nil || !receipt.Coverage.CoveredThrough.Equal(selection.cutoff)) {
		return false
	}
	if ltx := receipt.Source.LTX; ltx != nil {
		return point.Kind == data.RestorePointLTX && point.LTX != nil && point.LTX.TXID == ltx.TXID
	}
	snapshot := receipt.Source.Snapshot
	return snapshot != nil && point.Kind == data.RestorePointSnapshot && point.Snapshot != nil && snapshot.PointID == point.ID && snapshot.ObjectKey == point.Snapshot.ObjectKey && snapshot.SHA256 == point.Snapshot.SHA256 && snapshot.Size == point.Snapshot.Size
}

func sqliteStatusInitialization(ctx context.Context, tx *sql.Tx, status SQLiteStatusFacts) (*sqlitestatus.Verified, error) {
	newest := status.Facts.LastVerified
	var id string
	err := tx.QueryRowContext(ctx, `SELECT initialization_operation_id FROM backup_points
        WHERE database_id=? AND binding_id=? AND epoch_id=? AND initialization_operation_id IS NOT NULL
        ORDER BY rowid DESC LIMIT 1`, status.Replica.DatabaseID, status.Replica.BindingID, status.Replica.EpochID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return newest, nil
	}
	if err != nil {
		return nil, err
	}
	record, err := readInitializationVerification(ctx, tx, id, status.Replica)
	if err != nil {
		return nil, err
	}
	if newest != nil && (record.VerifiedAt.Before(newest.VerifiedAt) || record.VerifiedAt.Equal(newest.VerifiedAt) && record.OperationID <= newest.OperationID) {
		return newest, nil
	}
	return record, nil
}

func readInitializationVerification(ctx context.Context, tx *sql.Tx, id string, replica data.ReplicaBinding) (*sqlitestatus.Verified, error) {
	op := datainit.Operation{ID: id}
	err := tx.QueryRowContext(ctx, `SELECT secret_ref,effect_fence_id,effect_state FROM operations
        WHERE id=? AND kind=?`, id, ops.DataInitApply).
		Scan(&op.PlanID, &op.Fence, &op.State)
	if err != nil || op.State == "" || op.State == "claimed" || op.State == "quiesced" || op.State == "restore_point_intent" {
		return nil, &IntegrityError{}
	}
	point, err := readInitRestorePoint(ctx, tx, op)
	if err != nil || point.DatabaseID != replica.DatabaseID || !sqliteStatusSource(point.Receipt.Source, replica) {
		return nil, &IntegrityError{}
	}
	return &sqlitestatus.Verified{OperationID: id, Source: point.Receipt.Source, VerifiedAt: point.Receipt.ObservedAt, InvariantCheck: point.Receipt.InvariantCheck}, nil
}
