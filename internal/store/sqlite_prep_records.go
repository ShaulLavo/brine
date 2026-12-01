package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

const sqlitePrepPlanKind = "sqlite_prep"

func sqlitePrepKey(id string) string { return sqlitePrepPlanKind + ":" + id }

type sqlitePrepJournalRecord struct {
	Intent   sqliteprep.Intent    `json:"intent"`
	Events   []sqliteprep.Event   `json:"events"`
	Consumer *sqliteprep.Consumer `json:"consumer,omitempty"`
}

// sqlitePreparation is one canonical protected preparation. Every read
// revalidates its columns, canonical bytes, real task join and full journal.
type sqlitePreparation struct {
	intent   sqliteprep.Intent
	raw      []byte
	events   []sqliteprep.Event
	point    *sqliteprep.PreparedPoint
	consumer *sqliteprep.Consumer
	consumed bool
	state    ops.State
}

func (p sqlitePreparation) history() sqliteprep.History {
	return sqliteprep.History{Intent: p.intent, Events: p.events}
}

func (p sqlitePreparation) event(stage sqliteprep.Stage) *sqliteprep.Event {
	for i := range p.events {
		if p.events[i].Stage == stage {
			return &p.events[i]
		}
	}
	return nil
}

func readSQLitePrepRecord(ctx context.Context, q dataQuerier, id string) (sqlitePrepJournalRecord, data.AppIncarnationID, data.DatabaseID, error) {
	var app string
	var appID data.AppIncarnationID
	var databaseID data.DatabaseID
	var raw []byte
	var hash string
	err := q.QueryRowContext(ctx, `SELECT app,COALESCE(app_id,''),COALESCE(database_id,''),canonical,content_hash
		FROM plans WHERE id=? AND kind=?`, sqlitePrepKey(id), sqlitePrepPlanKind).Scan(&app, &appID, &databaseID, &raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return sqlitePrepJournalRecord{}, "", "", ErrNotFound
	}
	if err != nil {
		return sqlitePrepJournalRecord{}, "", "", err
	}
	var rec sqlitePrepJournalRecord
	if len(raw) == 0 || len(raw) > MaxPlanBytes || digest(raw) != hash || json.Unmarshal(raw, &rec) != nil {
		return sqlitePrepJournalRecord{}, "", "", &IntegrityError{}
	}
	canonical, err := json.Marshal(rec)
	if err != nil || !bytes.Equal(raw, canonical) {
		return sqlitePrepJournalRecord{}, "", "", &IntegrityError{}
	}
	if rec.Intent.Validate() != nil || rec.Intent.Input.PreparationID != id || rec.Intent.Task.App != app || rec.Intent.Scope.IncarnationID != appID || rec.Intent.Scope.DatabaseID != databaseID {
		return sqlitePrepJournalRecord{}, "", "", &IntegrityError{}
	}
	return rec, appID, databaseID, nil
}

func writeSQLitePrepRecord(ctx context.Context, tx *sql.Tx, rec sqlitePrepJournalRecord, insert bool) error {
	if rec.Intent.Validate() != nil {
		return ErrInvalid
	}
	raw, err := json.Marshal(rec)
	if err != nil || len(raw) > MaxPlanBytes {
		return ErrInvalid
	}
	key := sqlitePrepKey(rec.Intent.Input.PreparationID)
	if insert {
		_, err = tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
			VALUES(?,?,?,?,?,?,?)`, key, rec.Intent.Task.App, rec.Intent.Scope.IncarnationID, rec.Intent.Scope.DatabaseID, sqlitePrepPlanKind, raw, digest(raw))
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE plans SET canonical=?,content_hash=? WHERE id=? AND kind=?`, raw, digest(raw), key, sqlitePrepPlanKind)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func readSQLitePreparation(ctx context.Context, q dataQuerier, id string) (sqlitePreparation, error) {
	p, err := readSQLitePreparationCore(ctx, q, id)
	if err != nil {
		return p, err
	}
	err = p.readConsumer(ctx, q)
	return p, err
}

func readSQLitePreparationCore(ctx context.Context, q dataQuerier, id string) (sqlitePreparation, error) {
	var p sqlitePreparation
	rec, _, _, err := readSQLitePrepRecord(ctx, q, id)
	if err != nil {
		return p, err
	}
	p.intent = rec.Intent
	p.raw, err = sqliteprep.Encode(p.intent)
	if err != nil {
		return p, &IntegrityError{}
	}
	op, stored, err := readSQLiteOperation(ctx, q, p.intent.Task)
	if err != nil || stored != p.intent.Input {
		return p, errors.Join(&IntegrityError{}, err)
	}
	if err = validateRetainedUnreleased(ctx, q, p.intent); err != nil {
		return p, err
	}
	p.state = op.State
	p.events = rec.Events
	p.consumer = rec.Consumer
	if p.history().Validate() != nil {
		return p, &IntegrityError{}
	}
	if err = p.readPoint(ctx, q); err != nil {
		return p, err
	}
	return p, nil
}

// readConsumer validates the single immutable consumer, when present.
func (p *sqlitePreparation) readConsumer(ctx context.Context, q dataQuerier) error {
	if p.consumer == nil {
		return nil
	}
	c := *p.consumer
	if c.Validate() != nil || c.PreparationID != p.intent.Input.PreparationID || c.App != p.intent.Task.App {
		return &IntegrityError{}
	}
	if err := p.validateConsumer(ctx, q, c); err != nil {
		return err
	}
	p.consumed = true
	return nil
}

func (p *sqlitePreparation) readPoint(ctx context.Context, q dataQuerier) error {
	var origin sql.NullString
	var database data.DatabaseID
	var binding data.ReplicaBindingID
	var epoch data.ReplicaEpochID
	var scopeRaw []byte
	var cutoff, producer sql.NullString
	var prepared bool
	err := q.QueryRowContext(ctx, `SELECT database_id,binding_id,epoch_id,origin_id,prepared,prepared_scope,cutoff,producing_operation_id
		FROM backup_points WHERE id=?`, p.intent.Input.PreparationID).Scan(&database, &binding, &epoch, &origin, &prepared, &scopeRaw, &cutoff, &producer)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !prepared {
		return nil
	}
	if err != nil {
		return err
	}
	var rec preparedPointRecord
	if !decodePointRecord(scopeRaw, &rec) || rec.Point.Validate() != nil || rec.Scope.Validate() != nil {
		return &IntegrityError{}
	}
	if database != p.intent.Scope.DatabaseID || binding != p.intent.Scope.BindingID || epoch != p.intent.Scope.EpochID || producer.String != p.intent.Task.OperationID || !sqliteSameJSON(rec.Scope, p.intent.Scope) {
		return &IntegrityError{}
	}
	expectedOrigin := rec.Point.Source.Point.ID
	if expectedOrigin == p.intent.Input.PreparationID {
		if origin.Valid {
			return &IntegrityError{}
		}
	} else if !origin.Valid || origin.String != expectedOrigin {
		return &IntegrityError{}
	}
	if !cutoff.Valid || cutoff.String != rec.Point.Source.Cutoff.UTC().Format("2006-01-02T15:04:05.999999999Z07:00") {
		return &IntegrityError{}
	}
	point := rec.Point
	p.point = &point
	return nil
}

// readSQLiteLineage derives the qualified predecessor projection from the
// actual journal. Inherited baseline and coverage references are flattened to
// their protected origin events; a coverage/baseline relationship is reported
// only when one journal or a validated reverify claim proved it.
func readSQLiteLineage(ctx context.Context, q dataQuerier, id string) (sqliteprep.Lineage, sqlitePreparation, error) {
	prev, err := readSQLitePreparation(ctx, q, id)
	if err != nil {
		return sqliteprep.Lineage{}, prev, err
	}
	l := sqliteprep.Lineage{Previous: prev.intent, Terminal: prev.state.IsTerminal(), Unconsumed: !prev.consumed}
	l.OwnStopped = prev.event(sqliteprep.ReplicaStopped) != nil
	l.OwnUploaded = prev.event(sqliteprep.CoverageUploaded) != nil
	if l.Baseline, err = sqliteBaseline(ctx, q, prev); err != nil {
		return l, prev, err
	}
	if l.Baseline == nil {
		return l, prev, nil
	}
	l.Coverage, err = sqliteCoverage(ctx, q, prev, *l.Baseline)
	return l, prev, err
}

func sqliteBaseline(ctx context.Context, q dataQuerier, prev sqlitePreparation) (*sqliteprep.StoppedRecord, error) {
	origin := prev
	if prev.event(sqliteprep.ReplicaStopped) == nil {
		if prev.intent.BaselineFrom == "" {
			return nil, nil
		}
		var err error
		if origin, err = readSQLitePreparation(ctx, q, prev.intent.BaselineFrom); err != nil {
			return nil, err
		}
	}
	stopped := origin.event(sqliteprep.ReplicaStopped)
	if stopped == nil {
		return nil, &IntegrityError{}
	}
	return &sqliteprep.StoppedRecord{PreparationID: origin.intent.Input.PreparationID, Scope: origin.intent.Scope, Fence: origin.intent.Fence, Bundle: *stopped.Stopped}, nil
}

func sqliteCoverage(ctx context.Context, q dataQuerier, prev sqlitePreparation, baseline sqliteprep.StoppedRecord) (*sqliteprep.CoverageRecord, error) {
	origin := prev
	if prev.event(sqliteprep.CoverageUploaded) == nil {
		if prev.intent.CoverageOrigin == "" {
			return nil, nil
		}
		var err error
		if origin, err = readSQLitePreparation(ctx, q, prev.intent.CoverageOrigin); err != nil {
			return nil, err
		}
	}
	uploaded := origin.event(sqliteprep.CoverageUploaded)
	if uploaded == nil {
		return nil, &IntegrityError{}
	}
	digest, err := sqliteprep.Fingerprint(baseline.Bundle)
	if err != nil {
		return nil, &IntegrityError{}
	}
	return &sqliteprep.CoverageRecord{Source: *uploaded.Source, Scope: origin.intent.Scope, Fence: origin.intent.Fence, BaselinePreparationID: baseline.PreparationID, BaselineSHA256: digest}, nil
}

// uncertainSnapshot is a recorded capture intent whose single upload
// invocation has no known result. It is informational for abandon only.
func (p sqlitePreparation) uncertainSnapshot() *sqliteprep.SnapshotPlan {
	intent := p.event(sqliteprep.CoverageIntent)
	if intent == nil || p.event(sqliteprep.CoverageUploaded) != nil {
		return nil
	}
	return intent.Snapshot
}
