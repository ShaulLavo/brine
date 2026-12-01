package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
)

const (
	archivePlanKind  = "archive_plan"
	archiveStateKind = "archive_state"
)

func archiveStateKey(id data.ArchiveID) string { return archiveStateKind + ":" + string(id) }

type archiveEventRecord struct {
	Sequence  uint64        `json:"sequence"`
	Stage     archive.Stage `json:"stage"`
	CreatedAt string        `json:"created_at"`
	Coverage  []byte        `json:"coverage,omitempty"`
}

type archiveCompletionRecord struct {
	AttemptOperationID    string `json:"attempt_operation_id"`
	CompletingOperationID string `json:"completing_operation_id"`
	Outcome               string `json:"outcome"`
}

type sqliteConsumerCompletionEntry struct {
	OperationID string       `json:"operation_id"`
	FenceID     data.FenceID `json:"fence_id"`
}

type archiveStateRecord struct {
	OperationID         string                                   `json:"operation_id"`
	PlanID              string                                   `json:"plan_id"`
	ArchiveID           data.ArchiveID                           `json:"archive_id"`
	Incarnation         data.AppIncarnationID                    `json:"incarnation"`
	App                 string                                   `json:"app"`
	TaskOperationID     string                                   `json:"task_operation_id,omitempty"`
	Fences              []data.QuiescenceFence                   `json:"fences"`
	Events              []archiveEventRecord                     `json:"events"`
	Manifest            *archive.Manifest                        `json:"manifest,omitempty"`
	Dispositions        []archive.Disposition                    `json:"dispositions,omitempty"`
	Claims              []sqliteArchiveClaim                     `json:"claims,omitempty"`
	Completion          *archiveCompletionRecord                 `json:"completion,omitempty"`
	ConsumerCompletions map[string]sqliteConsumerCompletionEntry `json:"consumer_completions,omitempty"`
	Recovery            *sqliteRemovalRecovery                   `json:"recovery,omitempty"`
}

func readArchiveStateByArchive(ctx context.Context, q dataQuerier, id data.ArchiveID) (archiveStateRecord, error) {
	if !data.ValidID(string(id)) {
		return archiveStateRecord{}, ErrInvalid
	}
	var raw []byte
	var hash, app string
	var incarnation data.AppIncarnationID
	err := q.QueryRowContext(ctx, `SELECT app,COALESCE(app_id,''),canonical,content_hash
		FROM plans WHERE id=? AND kind=?`, archiveStateKey(id), archiveStateKind).Scan(&app, &incarnation, &raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return archiveStateRecord{}, ErrNotFound
	}
	if err != nil {
		return archiveStateRecord{}, err
	}
	return decodeArchiveState(raw, hash, id, app, incarnation)
}

func readArchiveStateByPlan(ctx context.Context, q dataQuerier, planID string) (archiveStateRecord, error) {
	return readArchiveStateByField(ctx, q, "$.plan_id", planID)
}

func readArchiveStateByOperation(ctx context.Context, q dataQuerier, opID string) (archiveStateRecord, error) {
	return readArchiveStateByField(ctx, q, "$.operation_id", opID)
}

func readArchiveStateByField(ctx context.Context, q dataQuerier, path, value string) (archiveStateRecord, error) {
	var raw []byte
	var hash, app string
	var incarnation data.AppIncarnationID
	err := q.QueryRowContext(ctx, `SELECT app,COALESCE(app_id,''),canonical,content_hash
		FROM plans WHERE kind=? AND json_extract(CAST(canonical AS TEXT),?)=?`, archiveStateKind, path, value).Scan(&app, &incarnation, &raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return archiveStateRecord{}, ErrNotFound
	}
	if err != nil {
		return archiveStateRecord{}, err
	}
	var peek struct {
		ArchiveID data.ArchiveID `json:"archive_id"`
	}
	if json.Unmarshal(raw, &peek) != nil || !data.ValidID(string(peek.ArchiveID)) {
		return archiveStateRecord{}, &IntegrityError{}
	}
	return decodeArchiveState(raw, hash, peek.ArchiveID, app, incarnation)
}

func decodeArchiveState(raw []byte, hash string, archiveID data.ArchiveID, app string, incarnation data.AppIncarnationID) (archiveStateRecord, error) {
	var rec archiveStateRecord
	if len(raw) == 0 || len(raw) > MaxPlanBytes || digest(raw) != hash || json.Unmarshal(raw, &rec) != nil {
		return archiveStateRecord{}, &IntegrityError{}
	}
	canonical, err := json.Marshal(rec)
	if err != nil || !bytes.Equal(raw, canonical) {
		return archiveStateRecord{}, &IntegrityError{}
	}
	if !data.ValidID(rec.OperationID) || rec.ArchiveID != archiveID || rec.App != app || rec.Incarnation != incarnation || len(rec.Events) == 0 || len(rec.Fences) == 0 {
		return archiveStateRecord{}, &IntegrityError{}
	}
	return rec, nil
}

func writeArchiveState(ctx context.Context, tx *sql.Tx, rec archiveStateRecord, insert bool) error {
	raw, err := json.Marshal(rec)
	if err != nil || len(raw) > MaxPlanBytes {
		return ErrInvalid
	}
	key := archiveStateKey(rec.ArchiveID)
	if insert {
		var existing int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM plans WHERE kind=? AND json_extract(CAST(canonical AS TEXT),'$.plan_id')=?", archiveStateKind, rec.PlanID).Scan(&existing); err != nil || existing != 0 {
			return errors.Join(ErrConflict, err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,kind,canonical,content_hash)
			VALUES(?,?,?,?,?,?)`, key, rec.App, rec.Incarnation, archiveStateKind, raw, digest(raw))
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE plans SET canonical=?,content_hash=? WHERE id=? AND kind=?`, raw, digest(raw), key, archiveStateKind)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func (s *Store) SaveArchivePlan(ctx context.Context, p archive.Plan) error {
	if !p.Valid() {
		return ErrInvalid
	}
	raw, err := json.Marshal(p)
	if err != nil || len(raw) > archive.MaxManifestBytes {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,kind,canonical,content_hash)
			VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, p.ID, p.Candidate.App, p.Candidate.Incarnation, archivePlanKind, raw, digest(raw)); err != nil {
			return err
		}
		var stored []byte
		if err := tx.QueryRowContext(ctx, "SELECT canonical FROM plans WHERE id=? AND kind=?", p.ID, archivePlanKind).Scan(&stored); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConflict
			}
			return err
		}
		if !bytes.Equal(raw, stored) {
			return ErrConflict
		}
		return nil
	})
}

func loadArchivePlan(ctx context.Context, q dataQuerier, id string) (archive.Plan, error) {
	var p archive.Plan
	var raw []byte
	var hash string
	err := q.QueryRowContext(ctx, "SELECT canonical,content_hash FROM plans WHERE id=? AND kind=?", id, archivePlanKind).Scan(&raw, &hash)
	if err != nil {
		return p, err
	}
	if len(raw) > archive.MaxManifestBytes || digest(raw) != hash || json.Unmarshal(raw, &p) != nil || !p.Valid() || p.ID != id {
		return archive.Plan{}, &IntegrityError{}
	}
	encoded, err := json.Marshal(p)
	if err != nil || !bytes.Equal(raw, encoded) {
		return archive.Plan{}, &IntegrityError{}
	}
	return p, nil
}

func (s *Store) LoadArchivePlan(ctx context.Context, id string) (archive.Plan, error) {
	return loadArchivePlan(ctx, s.db, id)
}

func readArchiveOperation(ctx context.Context, q dataQuerier, id string) (o archive.Operation, exists bool, err error) {
	rec, err := readArchiveStateByPlan(ctx, q, id)
	if errors.Is(err, ErrNotFound) {
		return o, false, nil
	}
	if err != nil {
		return o, false, err
	}
	for i, ev := range rec.Events {
		want := uint64(i + 1)
		expected, ok := archive.StageAt(want)
		if ev.Sequence != want || !ok || ev.Stage != expected {
			return o, false, &IntegrityError{}
		}
	}
	last := rec.Events[len(rec.Events)-1]
	o = archive.Operation{
		ID:        rec.OperationID,
		PlanID:    rec.PlanID,
		ArchiveID: rec.ArchiveID,
		Stage:     last.Stage,
		Sequence:  last.Sequence,
		Fences:    make([]data.QuiescenceFence, 0, len(rec.Fences)),
	}
	disposition, _, err := readArchiveDisposition(ctx, q, o.ArchiveID)
	if err != nil {
		return o, false, err
	}
	abandoned := disposition.Stage == archive.Abandoned
	for _, fence := range rec.Fences {
		dbRec, err := readSQLiteDatabase(ctx, q, fence.DatabaseID)
		if err != nil {
			return o, false, errors.Join(&IntegrityError{}, err)
		}
		if abandoned {
			if dbRec.fence != nil && dbRec.fence.ID == fence.ID {
				return o, false, &IntegrityError{}
			}
			fence.State = data.FenceReleased
			o.Fences = append(o.Fences, fence)
			continue
		}
		if dbRec.fence == nil || dbRec.fence.ID != fence.ID || dbRec.fence.OperationID != fence.OperationID {
			return o, false, &IntegrityError{}
		}
		if fence.OperationID != o.ID && fence.OperationID != rec.TaskOperationID && checkSQLiteArchiveFenceOwner(ctx, q, o.ID, fence) != nil {
			return o, false, &IntegrityError{}
		}
		fence.State = data.FenceHeld
		o.Fences = append(o.Fences, fence)
	}
	return o, true, nil
}

func (s *Store) ReadArchiveOperation(ctx context.Context, id string) (archive.Operation, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return archive.Operation{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	o, exists, err := readArchiveOperation(ctx, tx, id)
	if err != nil {
		return o, exists, err
	}
	return o, exists, tx.Commit()
}

func (s *Store) ClaimArchive(ctx context.Context, p archive.Plan) (archive.Operation, error) {
	o := archive.Operation{PlanID: p.ID, ArchiveID: p.ArchiveID, Stage: archive.Intent, Sequence: 1, Fences: []data.QuiescenceFence{}}
	if !p.Valid() || p.Removal != nil {
		return o, ErrInvalid
	}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		retained, err := loadArchivePlan(ctx, tx, p.ID)
		if err != nil || !reflect.DeepEqual(retained, p) {
			return ErrConflict
		}
		candidate, err := readArchiveCandidate(ctx, tx, p.Candidate.App)
		if err != nil {
			return err
		}
		if !archiveCandidatesMatch(candidate, p.Candidate) {
			return ErrConflict
		}
		o.ID, err = data.NewID()
		if err != nil {
			return err
		}
		now := timestamp()
		if _, err = tx.ExecContext(ctx, `INSERT INTO operations(id,plan_id,requester,idempotency_key,state,created_at,updated_at,kind,app,app_id,secret_ref)
			VALUES(?,NULL,?,?,?,?,?,?,?,?,?)`, o.ID, p.Requester, "archive:"+o.ID, ops.Preflight, now, now, ops.SQLiteRetire, p.Candidate.App, p.Candidate.Incarnation, ""); err != nil {
			return err
		}
		for _, database := range p.Candidate.Databases {
			fence, err := holdDataFenceTx(ctx, tx, database.Reference().DatabaseID, o.ID)
			if err != nil {
				return err
			}
			o.Fences = append(o.Fences, fence)
		}
		rec := archiveStateRecord{
			OperationID: o.ID,
			PlanID:      p.ID,
			ArchiveID:   p.ArchiveID,
			Incarnation: p.Candidate.Incarnation,
			App:         p.Candidate.App,
			Fences:      o.Fences,
			Events:      []archiveEventRecord{{Sequence: o.Sequence, Stage: o.Stage, CreatedAt: now}},
		}
		return writeArchiveState(ctx, tx, rec, true)
	})
	return o, err
}

func appendArchiveEvent(ctx context.Context, tx *sql.Tx, o archive.Operation, next archive.Stage, coverage []byte) (archive.Operation, error) {
	current, exists, err := readArchiveOperation(ctx, tx, o.PlanID)
	if err != nil || !exists || !reflect.DeepEqual(current, o) || !archive.Next(o.Stage, next) {
		return o, ErrConflict
	}
	rec, err := readArchiveStateByArchive(ctx, tx, o.ArchiveID)
	if err != nil {
		return o, err
	}
	o.Sequence++
	o.Stage = next
	rec.Events = append(rec.Events, archiveEventRecord{Sequence: o.Sequence, Stage: o.Stage, CreatedAt: timestamp(), Coverage: coverage})
	if err = writeArchiveState(ctx, tx, rec, false); err != nil {
		return o, err
	}
	return o, nil
}

func (s *Store) AdvanceArchive(ctx context.Context, o archive.Operation, next archive.Stage) (archive.Operation, error) {
	if next == archive.CoverageVerified || next == archive.Prepared {
		return o, ErrInvalid
	}
	var updated archive.Operation
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var err error
		updated, err = appendArchiveEvent(ctx, tx, o, next, nil)
		return err
	})
	if err != nil {
		return o, err
	}
	return updated, nil
}

func (s *Store) SaveArchiveCoverage(ctx context.Context, o archive.Operation, coverage []archive.Coverage) (archive.Operation, error) {
	var updated archive.Operation
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		p, err := loadArchivePlan(ctx, tx, o.PlanID)
		if err != nil || len(coverage) != len(p.Candidate.Databases) {
			return ErrInvalid
		}
		for i, point := range coverage {
			if err = saveArchiveCoveragePoint(ctx, tx, o, p, p.Candidate.Databases[i], point); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(coverage)
		if err != nil || len(raw) > archive.MaxManifestBytes {
			return ErrInvalid
		}
		updated, err = appendArchiveEvent(ctx, tx, o, archive.CoverageVerified, raw)
		return err
	})
	if err != nil {
		return o, err
	}
	return updated, nil
}

func (s *Store) SaveArchiveManifest(ctx context.Context, o archive.Operation, m archive.Manifest) (archive.Operation, error) {
	if !m.Valid() || m.OperationID != o.ID || m.Plan.ID != o.PlanID || m.Plan.ArchiveID != o.ArchiveID || time.Now().UTC().Before(m.PreparedAt) || time.Since(m.PreparedAt) > archive.MaxEvidenceAge {
		return o, ErrInvalid
	}
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > archive.MaxManifestBytes {
		return o, ErrInvalid
	}
	var updated archive.Operation
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		p, err := loadArchivePlan(ctx, tx, o.PlanID)
		if err != nil || !reflect.DeepEqual(p, m.Plan) {
			return ErrConflict
		}
		rec, err := readArchiveStateByArchive(ctx, tx, o.ArchiveID)
		if err != nil || rec.OperationID != o.ID || rec.Manifest != nil {
			return errors.Join(ErrConflict, err)
		}
		var evidence []byte
		for _, ev := range rec.Events {
			if ev.Stage == archive.CoverageVerified {
				evidence = ev.Coverage
			}
		}
		expected, err := json.Marshal(m.Coverage)
		if err != nil || len(evidence) == 0 || !bytes.Equal(expected, evidence) {
			return ErrConflict
		}
		current, exists, err := readArchiveOperation(ctx, tx, o.PlanID)
		if err != nil || !exists || !reflect.DeepEqual(current, o) || !archive.Next(o.Stage, archive.Prepared) {
			return ErrConflict
		}
		manifestCopy := m
		rec.Manifest = &manifestCopy
		updated = o
		updated.Sequence++
		updated.Stage = archive.Prepared
		rec.Events = append(rec.Events, archiveEventRecord{Sequence: updated.Sequence, Stage: updated.Stage, CreatedAt: timestamp()})
		return writeArchiveState(ctx, tx, rec, false)
	})
	if err != nil {
		return o, err
	}
	return updated, nil
}

func (s *Store) ReadArchiveManifest(ctx context.Context, id data.ArchiveID) (archive.Manifest, error) {
	return readArchiveManifest(ctx, s.db, id)
}

func readArchiveManifest(ctx context.Context, q dataQuerier, id data.ArchiveID) (archive.Manifest, error) {
	if !data.ValidID(string(id)) {
		return archive.Manifest{}, ErrInvalid
	}
	rec, err := readArchiveStateByArchive(ctx, q, id)
	if errors.Is(err, ErrNotFound) || err == nil && rec.Manifest == nil {
		return archive.Manifest{}, sql.ErrNoRows
	}
	if err != nil {
		return archive.Manifest{}, err
	}
	m := *rec.Manifest
	if !m.Valid() || m.Plan.ArchiveID != id || m.OperationID != rec.OperationID {
		return archive.Manifest{}, &IntegrityError{}
	}
	return m, nil
}

func saveArchiveCoveragePoint(ctx context.Context, tx *sql.Tx, o archive.Operation, p archive.Plan, database archive.Database, point archive.Coverage) error {
	if !point.Admits(p, database, o.ID, time.Now().UTC()) {
		return ErrInvalid
	}
	sqlitePoint, sqlite := point.SQLite()
	if !sqlite || sqlitePoint.Point == nil {
		return nil
	}
	raw, err := json.Marshal(sqlitePoint.Point)
	if err != nil {
		return err
	}
	if p.Removal != nil {
		return checkSQLiteRemovalCoverage(ctx, tx, o, p, sqlitePoint, raw)
	}
	return insertOriginPoint(ctx, tx, *sqlitePoint.Point)
}
