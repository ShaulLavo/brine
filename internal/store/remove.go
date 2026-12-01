package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
)

// RetireApp records a settled stateless removal and releases the active name.
func (s *Store) RetireApp(ctx context.Context, operationID, app, releaseID string) error {
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return retireAppTx(ctx, tx, operationID, app, releaseID)
	})
}

func retireAppTx(ctx context.Context, tx *sql.Tx, operationID, app, releaseID string) error {
	done, err := readAppRetirement(ctx, tx, operationID, app, releaseID)
	if err != nil || done {
		return err
	}
	var planID, actualApp string
	var kind ops.Kind
	var state ops.State
	var incarnation sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT plan_id,app,app_id,kind,state FROM operations WHERE id=?", operationID).
		Scan(&planID, &actualApp, &incarnation, &kind, &state)
	if err != nil {
		return err
	}
	p, desired, err := loadPlan(ctx, tx, planID)
	if err != nil {
		return err
	}
	if err := plan.ValidateUDPExecution(p, desired); err != nil {
		return err
	}
	if (kind != ops.Deploy && kind != ops.Resolve) || state != ops.Committing || actualApp != app || !incarnation.Valid || p.App != app || p.Lifecycle != plan.RemoveApp || p.Removal == nil || p.Removal.ReleaseID != releaseID || !desired.Stateless() {
		return ErrConflict
	}
	if err := verifyUDPCommit(ctx, tx, operationID, p, false); err != nil {
		return err
	}
	if p.UDP != nil {
		if err := settleUDP(ctx, tx, operationID, p); err != nil {
			return err
		}
	}
	updated, err := tx.ExecContext(ctx, `UPDATE apps SET retired_at=?,retiring_operation_id=?,writer_start_operation_id=NULL
		WHERE id=? AND name=? AND current_release_id=? AND retired_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM databases WHERE app_id=apps.id)`,
		timestamp(), operationID, incarnation.String, app, releaseID)
	if err != nil {
		return err
	}
	n, err := updated.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	_, err = tx.ExecContext(ctx, "UPDATE target SET generation=generation+1 WHERE singleton=1")
	return err
}

func (s *Store) AppRetired(ctx context.Context, operationID, app, releaseID string) (bool, error) {
	return readAppRetirement(ctx, s.db, operationID, app, releaseID)
}

func readAppRetirement(ctx context.Context, q catalogQuery, operationID, app, releaseID string) (bool, error) {
	var name, release string
	err := q.QueryRowContext(ctx, `SELECT name,COALESCE(current_release_id,'') FROM apps
		WHERE retiring_operation_id=? AND retired_at IS NOT NULL AND archive_id IS NULL`, operationID).Scan(&name, &release)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if name != app || release != releaseID {
		return false, ErrConflict
	}
	return true, nil
}
