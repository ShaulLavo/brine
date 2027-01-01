package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

func (s *Store) SaveRestorePoint(ctx context.Context, p data.SQLiteRestorePoint) error {
	return s.saveRestorePoint(ctx, p, nil)
}

type emptyPointAdmission struct {
	operation string
	fence     data.FenceID
}

// SaveEmptyRestorePoint admits only a fenced, active, never-started empty snapshot.
func (s *Store) SaveEmptyRestorePoint(ctx context.Context, p data.SQLiteRestorePoint, operationID string, fenceID data.FenceID) error {
	if operationID == "" || len(operationID) > 128 || !data.ValidID(string(fenceID)) || p.Kind != data.RestorePointSnapshot || p.Schema.State != data.VerifiedEmpty {
		return ErrInvalid
	}
	return s.saveRestorePoint(ctx, p, &emptyPointAdmission{operation: operationID, fence: fenceID})
}
func (s *Store) saveRestorePoint(ctx context.Context, point data.SQLiteRestorePoint, empty *emptyPointAdmission) error {
	if point.Validate() != nil {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return saveRestorePointTx(ctx, tx, point, empty)
	})
}

func saveRestorePointTx(ctx context.Context, tx *sql.Tx, point data.SQLiteRestorePoint, empty *emptyPointAdmission) error {
	record, err := readSQLiteDatabase(ctx, tx, point.Schema.DatabaseID)
	if err != nil {
		return err
	}
	if record.retired || record.replica.BindingID != point.BindingID || record.replica.EpochID != point.EpochID ||
		empty == nil && !record.replica.Committed || empty != nil && record.replica.Committed {
		return ErrConflict
	}
	if empty != nil {
		if err := checkEmptyRestorePointAdmission(ctx, tx, record, *empty); err != nil {
			return err
		}
	}
	if !restorePointPrefixMatches(point, record.replica.RemotePrefix) {
		return ErrInvalid
	}
	return insertOriginPoint(ctx, tx, point)
}

func checkEmptyRestorePointAdmission(ctx context.Context, tx *sql.Tx, record sqliteDatabaseRecord, expected emptyPointAdmission) error {
	if record.fence == nil || record.fence.ID != expected.fence || record.fence.OperationID != expected.operation {
		return ErrConflict
	}
	var used bool
	err := tx.QueryRowContext(ctx, "SELECT writer_attempted OR initialized_by IS NOT NULL FROM databases WHERE id=?",
		record.database.DatabaseID).Scan(&used)
	if err != nil {
		return err
	}
	if used {
		return ErrConflict
	}
	return nil
}

func insertOriginPoint(ctx context.Context, tx *sql.Tx, point data.SQLiteRestorePoint) error {
	body, err := json.Marshal(point)
	if err != nil || len(body) > 16<<10 || point.Validate() != nil {
		return ErrInvalid
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO backup_points (id,database_id,binding_id,epoch_id,source)
        VALUES(?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, point.ID, point.Schema.DatabaseID, point.BindingID, point.EpochID, body)
	if err != nil {
		return err
	}
	row, err := readSQLitePointRow(ctx, tx, point.ID)
	if err != nil {
		return err
	}
	if row.origin != "" || row.database != point.Schema.DatabaseID || row.binding != point.BindingID || row.epoch != point.EpochID || !bytes.Equal(row.body, body) {
		return ErrConflict
	}
	return nil
}

func (s *Store) ReadRestorePoint(ctx context.Context, id string, binding data.ReplicaBindingID, epoch data.ReplicaEpochID) (data.SQLiteRestorePoint, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data.SQLiteRestorePoint{}, err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := readSQLitePointRow(ctx, tx, id)
	if err != nil {
		return data.SQLiteRestorePoint{}, err
	}
	if row.binding != binding || row.epoch != epoch || row.origin != "" {
		return data.SQLiteRestorePoint{}, ErrNotFound
	}
	record, err := readSQLiteDatabase(ctx, tx, row.database)
	if err != nil {
		return data.SQLiteRestorePoint{}, err
	}
	point, err := decodeSQLiteOrigin(row, record.replica.RemotePrefix)
	if err != nil {
		return data.SQLiteRestorePoint{}, err
	}
	return point, tx.Commit()
}

type sqlitePointScope struct {
	app      string
	database data.DatabaseName
	archive  data.ArchiveID
	permit   *ReplicaPermit
}

type sqlitePointSelection struct {
	selector   string
	app        string
	point      data.SQLiteRestorePoint
	database   data.SQLiteDatabaseBinding
	replica    data.ReplicaBinding
	policyHash string
	fenceHeld  bool
	prepared   *sqliteprep.Scope
	cutoff     time.Time
}

type sqlitePointRow struct {
	id       string
	origin   string
	database data.DatabaseID
	binding  data.ReplicaBindingID
	epoch    data.ReplicaEpochID
	body     []byte
	prepared bool
	scope    []byte
	cutoff   string
	producer string
}

func resolveSQLitePoint(ctx context.Context, tx *sql.Tx, selector string, scope sqlitePointScope) (sqlitePointSelection, error) {
	if !data.ValidID(selector) || scope.app == "" {
		return sqlitePointSelection{}, ErrInvalid
	}
	row, err := readSQLitePointRow(ctx, tx, selector)
	if err != nil {
		return sqlitePointSelection{}, err
	}
	selected, err := readSQLitePointDatabase(ctx, tx, row, scope)
	if err != nil {
		return sqlitePointSelection{}, err
	}
	if row.prepared {
		return resolvePreparedSQLitePoint(ctx, tx, row, selected)
	}
	if row.origin != "" || len(row.scope) != 0 || row.cutoff != "" || row.producer != "" {
		return sqlitePointSelection{}, &IntegrityError{}
	}
	if err := checkFinishedPreparation(ctx, tx, selector); err != nil {
		return sqlitePointSelection{}, err
	}
	if scope.permit == nil && scope.archive == "" {
		if err := checkDirectPointScope(ctx, tx, scope, selected.database); err != nil {
			return sqlitePointSelection{}, err
		}
	}
	selected.point, err = decodeSQLiteOrigin(row, selected.replica.RemotePrefix)
	return selected, err
}

// checkFinishedPreparation hides the source a successor kept from an
// interrupted preparation. Only the successor's own ID is a restore point.
func checkFinishedPreparation(ctx context.Context, tx *sql.Tx, id string) error {
	_, _, _, err := readSQLitePrepRecord(ctx, tx, id)
	if err == nil {
		return ErrNotFound
	}
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func checkDirectPointScope(ctx context.Context, tx *sql.Tx, scope sqlitePointScope, database data.SQLiteDatabaseBinding) error {
	available, err := readCredentialScopes(ctx, tx, scope.app)
	if err != nil {
		return err
	}
	if scope.database == "" && len(available) > 1 {
		return errors.Join(ErrConflict, ErrDatabaseAmbiguous)
	}
	for _, candidate := range available {
		if candidate.Database == database {
			return nil
		}
	}
	return errors.Join(ErrConflict, ErrPointOutOfScope)
}

func readSQLitePointRow(ctx context.Context, q catalogQuery, id string) (sqlitePointRow, error) {
	row := sqlitePointRow{id: id}
	err := q.QueryRowContext(ctx, `SELECT database_id,binding_id,epoch_id,COALESCE(origin_id,''),source,
		prepared,prepared_scope,COALESCE(cutoff,''),COALESCE(producing_operation_id,'')
		FROM backup_points WHERE id=?`, id).Scan(&row.database, &row.binding, &row.epoch, &row.origin,
		&row.body, &row.prepared, &row.scope, &row.cutoff, &row.producer)
	if errors.Is(err, sql.ErrNoRows) {
		return row, ErrNotFound
	}
	return row, err
}

func readSQLitePointDatabase(ctx context.Context, tx *sql.Tx, row sqlitePointRow, scope sqlitePointScope) (sqlitePointSelection, error) {
	selected := sqlitePointSelection{selector: row.id}
	record, err := readSQLiteDatabase(ctx, tx, row.database)
	if errors.Is(err, ErrNotFound) {
		return selected, &IntegrityError{}
	}
	if err != nil {
		return selected, err
	}
	db, replica := record.database, record.replica
	if scope.app != record.app || scope.database != "" && scope.database != db.Name || record.retired != (scope.archive != "") || scope.archive != record.archive {
		return selected, errors.Join(ErrConflict, ErrPointOutOfScope)
	}
	if replica.BindingID != row.binding || replica.EpochID != row.epoch || replica.Destination.Validate() != nil {
		return selected, &IntegrityError{}
	}
	if p := scope.permit; p != nil && (p.Database != db || p.Replica.BindingID != replica.BindingID || p.Replica.EpochID != replica.EpochID || p.Replica.RemotePrefix != replica.RemotePrefix || p.Replica.Destination != replica.Destination) {
		return selected, errors.Join(ErrConflict, ErrPointOutOfScope)
	}
	selected.app = record.app
	selected.database = db
	selected.replica = replica
	selected.policyHash = record.policyHash
	selected.fenceHeld = record.fence != nil
	return selected, nil
}

func decodePointRecord(raw []byte, into any) bool {
	if len(raw) == 0 || len(raw) > 65536 || json.Unmarshal(raw, into) != nil {
		return false
	}
	canonical, err := json.Marshal(into)
	return err == nil && bytes.Equal(raw, canonical)
}

func decodeSQLiteOrigin(row sqlitePointRow, prefix string) (data.SQLiteRestorePoint, error) {
	var point data.SQLiteRestorePoint
	if row.origin != "" || len(row.body) > 16<<10 || !decodePointRecord(row.body, &point) || point.Validate() != nil {
		return point, &IntegrityError{}
	}
	if point.ID != row.id || point.BindingID != row.binding || point.EpochID != row.epoch || point.Schema.DatabaseID != row.database {
		return point, &IntegrityError{}
	}
	if !restorePointPrefixMatches(point, prefix) {
		return point, &IntegrityError{}
	}
	return point, nil
}

func restorePointPrefixMatches(point data.SQLiteRestorePoint, prefix string) bool {
	return point.Snapshot == nil || point.Snapshot.ObjectKey == strings.TrimSuffix(prefix, "/")+"/restore-points/"+point.ID+"/snapshot.sqlite"
}

type preparedPointRecord struct {
	Scope sqliteprep.Scope         `json:"scope"`
	Point sqliteprep.PreparedPoint `json:"point"`
}

func resolvePreparedSQLitePoint(ctx context.Context, tx *sql.Tx, row sqlitePointRow, selected sqlitePointSelection) (sqlitePointSelection, error) {
	var record preparedPointRecord
	if row.producer == "" || !decodePointRecord(row.scope, &record) || record.Scope.Validate() != nil || record.Point.Validate() != nil || record.Point.PreparationID != row.id {
		return selected, &IntegrityError{}
	}
	cutoff, err := time.Parse(time.RFC3339Nano, row.cutoff)
	if err != nil || cutoff.IsZero() || cutoff.UTC().Format(time.RFC3339Nano) != row.cutoff || !cutoff.Equal(record.Point.Source.Cutoff) {
		return selected, &IntegrityError{}
	}
	scope := record.Scope
	destination, err := json.Marshal(selected.replica.Destination)
	db := selected.database
	if err != nil || scope.App != selected.app || scope.DatabaseID != row.database || scope.IncarnationID != db.IncarnationID || scope.DatabaseName != db.Name || scope.BindingID != row.binding || scope.EpochID != row.epoch || sqliteHash(destination) != scope.TargetSHA256 || scope.RemotePrefix != strings.TrimSuffix(selected.replica.RemotePrefix, "/")+"/" {
		return selected, &IntegrityError{}
	}
	origin := row
	if row.origin != "" {
		origin, err = readSQLitePointRow(ctx, tx, row.origin)
		if err != nil || origin.origin != "" || origin.database != row.database || origin.binding != row.binding || origin.epoch != row.epoch {
			return selected, &IntegrityError{}
		}
	}
	if record.Point.Source.Point.ID != origin.id {
		return selected, &IntegrityError{}
	}
	preparedHash, err := sqliteprep.Fingerprint(record.Point)
	if err != nil {
		return selected, &IntegrityError{}
	}
	if err := verifyPreparedPointProducer(ctx, tx, row, origin.id, scope, cutoff, preparedHash); err != nil {
		return selected, err
	}
	selected.point, err = decodeSQLiteOrigin(origin, selected.replica.RemotePrefix)
	if err != nil || !sqliteSameJSON(record.Point.Source.Point, selected.point) || !preparedPointSchemaMatches(scope.Schema, selected.point.Schema) {
		return selected, &IntegrityError{}
	}
	selected.prepared = &scope
	selected.cutoff = cutoff
	return selected, nil
}

func preparedPointSchemaMatches(scope, origin data.SQLiteSchemaObservation) bool {
	state := scope.State
	if state == data.AllocatedEmpty {
		state = data.VerifiedEmpty
	}
	return state == origin.State && scope.Marker == origin.Marker && scope.CatalogSHA256 == origin.CatalogSHA256
}

func verifyPreparedPointProducer(ctx context.Context, tx *sql.Tx, row sqlitePointRow, origin string, scope sqliteprep.Scope, cutoff time.Time, preparedHash string) error {
	task := sqliteprep.Task{OperationID: row.producer}
	var state ops.State
	var appID string
	var hash string
	var input, outcome []byte
	err := tx.QueryRowContext(ctx, `SELECT kind,state,requester,app,app_id,secret_ref,input,input_hash,outcome FROM operations WHERE id=?`, row.producer).
		Scan(&task.Kind, &state, &task.Requester, &task.App, &appID, &task.InputSHA256, &input, &hash, &outcome)
	if err != nil || task.Kind != sqliteprep.PrepareTask || state != ops.Succeeded || task.App != scope.App || appID != string(scope.IncarnationID) || digest(input) != hash {
		return &IntegrityError{}
	}
	accepted, err := sqliteprep.DecodeInput(input)
	if err != nil || !accepted.Matches(task) || accepted.PreparationID != row.id || accepted.DatabaseID != row.database || (row.origin != "" && accepted.Supersedes == "") {
		return &IntegrityError{}
	}
	if len(outcome) > ops.MaxTaskOutcomeBytes {
		return &IntegrityError{}
	}
	envelope, err := strictjson.Object(outcome, "receipt")
	if err != nil {
		return &IntegrityError{}
	}
	receipt, err := sqliteprep.DecodeReceipt(envelope["receipt"])
	if err != nil || receipt.Task != task || receipt.Outcome != sqliteprep.PreparedOutcome || receipt.PreparationID != row.id || receipt.SourcePointID != origin || receipt.Fence.DatabaseID != row.database || receipt.Fence.IncarnationID != scope.IncarnationID || cutoff.After(receipt.CompletedAt) || receipt.PreparedSHA256 != preparedHash {
		return &IntegrityError{}
	}
	return nil
}

type SQLiteRestoreSelection interface {
	isSQLiteRestoreSelection()
}

type SQLiteRestoreSource struct {
	Scope  CredentialScope
	Writer WriterSchema
	Point  data.SQLiteRestorePoint
}

func (SQLiteRestoreSource) isSQLiteRestoreSelection()  {}
func (SQLitePreparedSource) isSQLiteRestoreSelection() {}

func (s *Store) ReadSQLiteRestoreSelection(ctx context.Context, app, database, selector string) (SQLiteRestoreSelection, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	selected, err := resolveSQLitePoint(ctx, tx, selector, sqlitePointScope{app: app, database: data.DatabaseName(database)})
	if err != nil {
		return nil, err
	}
	if selected.prepared != nil {
		prepared, err := readSQLitePreparedExecution(ctx, tx, selected)
		if err != nil {
			return nil, err
		}
		return prepared, tx.Commit()
	}
	if !selected.replica.Committed || selected.fenceHeld {
		return nil, errors.Join(ErrConflict, ErrPointNotReady)
	}
	writer, err := s.readWriterSchemaTx(ctx, tx, selected.database.IncarnationID, "")
	if err != nil {
		return nil, err
	}
	scope := CredentialScope{App: app, Database: selected.database, Replica: selected.replica, PolicyHash: selected.policyHash}
	return SQLiteRestoreSource{Scope: scope, Writer: writer, Point: selected.point}, tx.Commit()
}
