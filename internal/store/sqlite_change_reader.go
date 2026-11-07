package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type SQLiteChangeState struct {
	CapacityChecks []SQLiteChangeCapacityCheck
	Database       data.SQLiteDatabaseBinding
	Attempt        sqliteswap.Attempt
	Manifest       sqliteswap.Manifest
	Source         sqliteswap.BundleSeal
	Candidate      *sqliteswap.CandidateSeal
	Events         []sqliteswap.Event
	Completion     *sqliteswap.Receipt
}

func (s *Store) ReadSQLiteChangeAttempt(ctx context.Context, operation string) (SQLiteChangeState, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SQLiteChangeState{}, err
	}
	defer func() { _ = tx.Rollback() }()
	state, err := readSQLiteChangeAttempt(ctx, tx, operation)
	if err != nil {
		return state, err
	}
	return state, tx.Commit()
}
func readSQLiteChangeAttempt(ctx context.Context, q dataQuerier, operation string) (SQLiteChangeState, error) {
	state, err := readSQLiteChangeAttemptHistory(ctx, q, operation)
	if err != nil {
		return state, err
	}
	err = readSQLiteChangeCompletion(ctx, q, &state)
	return state, err
}
func readSQLiteChangeAttemptHistory(ctx context.Context, q dataQuerier, operation string) (SQLiteChangeState, error) {
	var state SQLiteChangeState
	var columns sqliteswap.Attempt
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT operation_id,plan_id,preparation_id,binding_id,source_epoch_id,new_epoch_id,canonical FROM data_sqlite_change_attempts WHERE operation_id=?", operation).Scan(&columns.OperationID, &columns.PlanID, &columns.PreparationID, &columns.BindingID, &columns.SourceEpochID, &columns.NewEpochID, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return state, ErrNotFound
	}
	if err != nil {
		return state, err
	}
	a, err := sqliteswap.DecodeAttempt(raw)
	if err != nil || a.OperationID != columns.OperationID || a.PlanID != columns.PlanID || a.PreparationID != columns.PreparationID || a.BindingID != columns.BindingID || a.SourceEpochID != columns.SourceEpochID || a.NewEpochID != columns.NewEpochID {
		return state, &IntegrityError{}
	}
	state.Attempt = a
	state.Manifest, err = readSQLiteChangePlan(ctx, q, a.PlanID)
	if err != nil {
		return state, err
	}
	var database []byte
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM data_databases WHERE id=?", state.Manifest.Facts.DatabaseID).Scan(&database); err != nil {
		return state, err
	}
	if json.Unmarshal(database, &state.Database) != nil || state.Database.DatabaseID != state.Manifest.Facts.DatabaseID || state.Database.IncarnationID != state.Manifest.Facts.IncarnationID || state.Database.ReplicaBindingID != a.BindingID || state.Database.Name != state.Manifest.Source.Database {
		return state, &IntegrityError{}
	}
	op, input, err := readSQLiteChangeOperation(ctx, q, operation)
	if err != nil || op.Kind != ops.SQLiteMigrate || input.PlanID != a.PlanID || op.State != ops.Preflight && op.State != ops.RecoveryRequired && op.State != ops.Succeeded {
		return state, errors.Join(&IntegrityError{}, err)
	}
	var source []byte
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM data_sqlite_change_proofs WHERE operation_id=? AND sha256=?", operation, a.SourceSealSHA256).Scan(&source); err != nil {
		return state, err
	}
	if json.Unmarshal(source, &state.Source) != nil || state.Source.Validate() != nil || sqliteHash(source) != a.SourceSealSHA256 {
		return state, &IntegrityError{}
	}
	if err = readSQLiteChangeEvents(ctx, q, &state); err != nil {
		return state, err
	}
	if err = checkSQLiteChangeConsumer(ctx, q, state, op); err != nil {
		return state, err
	}
	if err = readSQLiteChangeCapacityChecks(ctx, q, &state); err != nil {
		return state, err
	}
	return state, nil
}
func readSQLiteChangeEvents(ctx context.Context, q dataQuerier, state *SQLiteChangeState) (resultErr error) {
	rows, err := q.QueryContext(ctx, "SELECT sequence,stage,sha256,canonical FROM data_sqlite_change_events WHERE operation_id=? ORDER BY sequence", state.Attempt.OperationID)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	var previous *sqliteswap.Event
	for rows.Next() {
		var seq uint64
		var stage sqliteswap.Stage
		var hash string
		var raw []byte
		if err = rows.Scan(&seq, &stage, &hash, &raw); err != nil {
			return err
		}
		e, err := sqliteswap.DecodeEvent(state.Attempt, previous, raw)
		if err != nil || seq != e.Sequence() || stage != e.Stage() || hash != e.SHA256() {
			return &IntegrityError{}
		}
		state.Events = append(state.Events, e)
		previous = &state.Events[len(state.Events)-1]
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(state.Events) == 0 {
		return &IntegrityError{}
	}
	return readSQLiteChangeProofs(ctx, q, state)
}
func checkSQLiteChangeConsumer(ctx context.Context, q dataQuerier, state SQLiteChangeState, op ops.Operation) error {
	a, m := state.Attempt, state.Manifest
	prep, err := readSQLitePreparationCore(ctx, q, a.PreparationID)
	if err != nil || prep.point == nil || prep.state != ops.Succeeded || prep.intent.Fence.ID != a.FenceID || prep.intent.Fence.OperationID != a.FenceOwnerOpID || prep.intent.Scope.BindingID != a.BindingID || prep.intent.Scope.EpochID != a.SourceEpochID {
		return errors.Join(&IntegrityError{}, err)
	}
	var raw []byte
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM data_sqlite_point_consumers WHERE preparation_id=? AND operation_id=? AND kind='reviewed_mutation'", a.PreparationID, a.OperationID).Scan(&raw); err != nil {
		return err
	}
	c, err := sqliteprep.DecodeConsumer(raw)
	if err != nil || sqliteHash(raw) != a.ConsumerSHA256 || c.OperationID != op.ID || c.InputSHA256 != op.SecretRef || c.Requester != op.Requester || c.App != op.App || c.PreparedSHA256 != a.PreparedSHA256 || c.ReviewedPlanSHA256 != a.PlanID[7:] || c.PolicySHA256 != m.Facts.PolicySHA256 || c.RetentionSHA256 != m.RetentionSHA256 || c.Bounds == nil || *c.Bounds != m.Bounds || !c.ClaimedAt.Equal(a.ClaimedAt) {
		return &IntegrityError{}
	}
	if !c.Admits(prep.intent, *prep.point, prep.intent.Scope, c.ClaimedAt) {
		return &IntegrityError{}
	}
	return nil
}
