package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

// SQLiteChangeCapacityCheck retains the final real sample. Its stored identity
// is joined to the attempt, exact budget and current event, not a host permit.
type SQLiteChangeCapacityCheck struct {
	Sequence    uint64                        `json:"sequence"`
	Stage       sqliteswap.Stage              `json:"stage"`
	Observation SQLiteChangeBudgetObservation `json:"observation"`
	ObservedAt  time.Time                     `json:"observed_at"`
}

func (g *SQLiteChangeGuard) admitFinalCapacity(ctx context.Context, tx *sql.Tx, stage sqliteswap.Stage, o SQLiteChangeObservation) error {
	if sqliteChangeAbandonStage(stage) || stage == sqliteswap.Claimed && g.operation != g.attempt {
		return nil
	}
	if err := admitSQLiteChangeBudget(sqliteswap.Manifest{Budget: g.budget}, o, sqliteswap.Staged); err != nil {
		return err
	}
	var sequence uint64
	var recorded int
	err := tx.QueryRowContext(ctx, "SELECT max(sequence) FROM data_sqlite_change_events WHERE operation_id=?", g.attempt).Scan(&sequence)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_change_capacity_checks WHERE operation_id=? AND sequence=?", g.attempt, sequence).Scan(&recorded)
	if err != nil || recorded != 0 {
		return err
	}
	if err = admitSQLiteChangeBudget(sqliteswap.Manifest{Budget: g.budget}, o, stage); err != nil {
		return err
	}
	sample := SQLiteChangeCapacityCheck{Sequence: sequence, Stage: stage, Observation: *o.Budget, ObservedAt: o.ObservedAt}
	raw, err := json.Marshal(sample)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_capacity_checks VALUES(?,?,?,?,?)", g.attempt, sequence, stage, sqliteHash(raw), raw)
	return err
}
func readSQLiteChangeCapacityChecks(ctx context.Context, q dataQuerier, state *SQLiteChangeState) (resultErr error) {
	rows, err := q.QueryContext(ctx, "SELECT sequence,stage,sha256,canonical FROM data_sqlite_change_capacity_checks WHERE operation_id=? ORDER BY sequence,sha256", state.Attempt.OperationID)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	for rows.Next() {
		if err = scanSQLiteChangeCapacity(rows, state); err != nil {
			return err
		}
	}
	return rows.Err()
}
func scanSQLiteChangeCapacity(rows *sql.Rows, state *SQLiteChangeState) error {
	var sample SQLiteChangeCapacityCheck
	var sequence uint64
	var stage sqliteswap.Stage
	var sha string
	var raw []byte
	if err := rows.Scan(&sequence, &stage, &sha, &raw); err != nil {
		return err
	}
	if len(raw) > 8192 || json.Unmarshal(raw, &sample) != nil || sample.Sequence != sequence || sample.Stage != stage || sequence < 1 || sequence > uint64(len(state.Events)) || sqliteHash(raw) != sha || sample.Observation.Budget != state.Manifest.Budget || sample.Observation.Device != state.Source.Directory.Device || sample.Observation.MountID != state.Source.Directory.MountID || sample.ObservedAt.IsZero() || sample.ObservedAt.Location() != time.UTC || stage != state.Events[sequence-1].Stage() {
		return &IntegrityError{}
	}
	canonical, err := json.Marshal(sample)
	if err != nil || string(canonical) != string(raw) {
		return &IntegrityError{}
	}
	o := SQLiteChangeObservation{Source: state.Source, Budget: &sample.Observation}
	if err = admitSQLiteChangeBudget(state.Manifest, o, stage); err != nil {
		return err
	}
	state.CapacityChecks = append(state.CapacityChecks, sample)
	return nil
}
