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
	archivePlanKind         = "archive_plan"
	archiveStageEvent       = "archive_stage"
	archiveDispositionEvent = "archive_disposition"
	archiveCompletionEvent  = "archive_completion"
)

type archiveClaimRecord struct {
	Fences []data.QuiescenceFence `json:"fences"`
	Claims []sqliteArchiveClaim   `json:"claims,omitempty"`
}

type archiveStagePayload struct {
	Sequence uint64        `json:"sequence"`
	Stage    archive.Stage `json:"stage"`
}

type archiveStageEntry struct {
	Sequence  uint64
	Stage     archive.Stage
	CreatedAt string
}

type archiveCompletionRecord struct {
	AttemptOperationID    string                                   `json:"attempt_operation_id"`
	CompletingOperationID string                                   `json:"completing_operation_id"`
	Outcome               string                                   `json:"outcome"`
	ConsumerCompletions   map[string]sqliteConsumerCompletionEntry `json:"consumer_completions,omitempty"`
}

type sqliteConsumerCompletionEntry struct {
	OperationID string       `json:"operation_id"`
	FenceID     data.FenceID `json:"fence_id"`
}

type archiveAttempt struct {
	TaskOperationID string
	OperationID     string
	PlanID          string
	ArchiveID       data.ArchiveID
	Incarnation     data.AppIncarnationID
	App             string
	Fences          []data.QuiescenceFence
	Claims          []sqliteArchiveClaim
	Coverage        []byte
	Manifest        []byte
}

func readArchiveAttemptByArchive(ctx context.Context, q dataQuerier, id data.ArchiveID) (archiveAttempt, error) {
	if !data.ValidID(string(id)) {
		return archiveAttempt{}, ErrInvalid
	}
	return scanArchiveAttempt(q.QueryRowContext(ctx, `SELECT id,archive_op_id,archive_plan_id,archive_id,app,COALESCE(app_id,''),archive_claim,archive_coverage,archive_manifest
		FROM operations WHERE archive_id=?`, id))
}

func readArchiveAttemptByPlan(ctx context.Context, q dataQuerier, planID string) (archiveAttempt, error) {
	return scanArchiveAttempt(q.QueryRowContext(ctx, `SELECT id,archive_op_id,archive_plan_id,archive_id,app,COALESCE(app_id,''),archive_claim,archive_coverage,archive_manifest
		FROM operations WHERE archive_plan_id=?`, planID))
}

func readArchiveAttemptByOperation(ctx context.Context, q dataQuerier, opID string) (archiveAttempt, error) {
	if !data.ValidID(opID) {
		return archiveAttempt{}, ErrInvalid
	}
	return scanArchiveAttempt(q.QueryRowContext(ctx, `SELECT id,archive_op_id,archive_plan_id,archive_id,app,COALESCE(app_id,''),archive_claim,archive_coverage,archive_manifest
		FROM operations WHERE archive_op_id=?`, opID))
}

func scanArchiveAttempt(row interface{ Scan(...any) error }) (archiveAttempt, error) {
	var a archiveAttempt
	var claimRaw []byte
	err := row.Scan(&a.TaskOperationID, &a.OperationID, &a.PlanID, &a.ArchiveID, &a.App, &a.Incarnation, &claimRaw, &a.Coverage, &a.Manifest)
	if errors.Is(err, sql.ErrNoRows) {
		return archiveAttempt{}, ErrNotFound
	}
	if err != nil {
		return archiveAttempt{}, err
	}
	claim, err := decodeArchiveClaim(claimRaw)
	if err != nil {
		return archiveAttempt{}, err
	}
	if !data.ValidID(a.OperationID) || !data.ValidID(string(a.ArchiveID)) || !data.ValidID(string(a.Incarnation)) || a.App == "" || a.PlanID == "" {
		return archiveAttempt{}, &IntegrityError{}
	}
	a.Fences = claim.Fences
	a.Claims = claim.Claims
	return a, nil
}

func decodeArchiveClaim(raw []byte) (archiveClaimRecord, error) {
	var rec archiveClaimRecord
	if len(raw) == 0 || len(raw) > 65536 || json.Unmarshal(raw, &rec) != nil {
		return archiveClaimRecord{}, &IntegrityError{}
	}
	canonical, err := json.Marshal(rec)
	if err != nil || !bytes.Equal(raw, canonical) || len(rec.Fences) == 0 {
		return archiveClaimRecord{}, &IntegrityError{}
	}
	return rec, nil
}

func appendArchiveJournalEvent(ctx context.Context, tx *sql.Tx, opID, kind string, payload []byte, createdAt string) error {
	if len(payload) == 0 || len(payload) > MaxEventBytes {
		return ErrInvalid
	}
	var seq uint64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0)+1 FROM events WHERE operation_id=?", opID).Scan(&seq); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO events(operation_id,seq,kind,state,payload,created_at) VALUES(?,?,?,'',?,?)", opID, seq, kind, payload, createdAt)
	return err
}

func readArchiveStages(ctx context.Context, q dataQuerier, opID string) ([]archiveStageEntry, error) {
	rows, err := q.QueryContext(ctx, "SELECT payload,created_at FROM events WHERE operation_id=? AND kind=? ORDER BY seq", opID, archiveStageEvent)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	entries := []archiveStageEntry{}
	for rows.Next() {
		var raw []byte
		var createdAt string
		if err = rows.Scan(&raw, &createdAt); err != nil {
			return nil, err
		}
		var payload archiveStagePayload
		if json.Unmarshal(raw, &payload) != nil {
			return nil, &IntegrityError{}
		}
		want := uint64(len(entries) + 1)
		expected, ok := archive.StageAt(want)
		if payload.Sequence != want || !ok || payload.Stage != expected {
			return nil, &IntegrityError{}
		}
		entries = append(entries, archiveStageEntry{Sequence: payload.Sequence, Stage: payload.Stage, CreatedAt: createdAt})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, &IntegrityError{}
	}
	return entries, nil
}

func readArchiveCompletion(ctx context.Context, q dataQuerier, opID string) (*archiveCompletionRecord, error) {
	rows, err := q.QueryContext(ctx, "SELECT payload FROM events WHERE operation_id=? AND kind=? ORDER BY seq LIMIT 2", opID, archiveCompletionEvent)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var found *archiveCompletionRecord
	for rows.Next() {
		if found != nil {
			return nil, &IntegrityError{}
		}
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var rec archiveCompletionRecord
		if len(raw) == 0 || json.Unmarshal(raw, &rec) != nil {
			return nil, &IntegrityError{}
		}
		canonical, mErr := json.Marshal(rec)
		if mErr != nil || !bytes.Equal(raw, canonical) {
			return nil, &IntegrityError{}
		}
		found = &rec
	}
	return found, rows.Err()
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
		if _, err := tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,archive_id,kind,canonical,content_hash)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, p.ID, p.Candidate.App, p.Candidate.Incarnation, p.ArchiveID, archivePlanKind, raw, digest(raw)); err != nil {
			return err
		}
		var stored []byte
		var storedArchive sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT canonical,archive_id FROM plans WHERE id=? AND kind=?", p.ID, archivePlanKind).Scan(&stored, &storedArchive); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConflict
			}
			return err
		}
		if !bytes.Equal(raw, stored) || !storedArchive.Valid || storedArchive.String != string(p.ArchiveID) {
			return ErrConflict
		}
		return nil
	})
}

func loadArchivePlan(ctx context.Context, q dataQuerier, id string) (archive.Plan, error) {
	var p archive.Plan
	var raw []byte
	var hash string
	var archiveID sql.NullString
	err := q.QueryRowContext(ctx, "SELECT canonical,content_hash,archive_id FROM plans WHERE id=? AND kind=?", id, archivePlanKind).Scan(&raw, &hash, &archiveID)
	if err != nil {
		return p, err
	}
	if len(raw) > archive.MaxManifestBytes || digest(raw) != hash || json.Unmarshal(raw, &p) != nil || !p.Valid() || p.ID != id || !archiveID.Valid || archiveID.String != string(p.ArchiveID) {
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
	attempt, err := readArchiveAttemptByPlan(ctx, q, id)
	if errors.Is(err, ErrNotFound) {
		return o, false, nil
	}
	if err != nil {
		return o, false, err
	}
	stages, err := readArchiveStages(ctx, q, attempt.TaskOperationID)
	if err != nil {
		return o, false, err
	}
	last := stages[len(stages)-1]
	o = archive.Operation{
		ID:        attempt.OperationID,
		PlanID:    attempt.PlanID,
		ArchiveID: attempt.ArchiveID,
		Stage:     last.Stage,
		Sequence:  last.Sequence,
		Fences:    make([]data.QuiescenceFence, 0, len(attempt.Fences)),
	}
	disposition, _, err := readArchiveDisposition(ctx, q, o.ArchiveID)
	if err != nil {
		return o, false, err
	}
	abandoned := disposition.Stage == archive.Abandoned
	for _, fence := range attempt.Fences {
		checked, checkErr := verifyArchiveOperationFence(ctx, q, attempt, fence, abandoned)
		if checkErr != nil {
			return o, false, checkErr
		}
		o.Fences = append(o.Fences, checked)
	}
	return o, true, nil
}

func verifyArchiveOperationFence(ctx context.Context, q dataQuerier, attempt archiveAttempt, fence data.QuiescenceFence, abandoned bool) (data.QuiescenceFence, error) {
	dbRec, err := readSQLiteDatabase(ctx, q, fence.DatabaseID)
	if err != nil {
		return fence, errors.Join(&IntegrityError{}, err)
	}
	if abandoned {
		if dbRec.fence != nil && dbRec.fence.ID == fence.ID {
			return fence, &IntegrityError{}
		}
		fence.State = data.FenceReleased
		return fence, nil
	}
	if dbRec.fence == nil || dbRec.fence.ID != fence.ID || dbRec.fence.OperationID != fence.OperationID {
		return fence, &IntegrityError{}
	}
	if fence.OperationID != attempt.OperationID && fence.OperationID != attempt.TaskOperationID && checkSQLiteArchiveFenceOwner(ctx, q, attempt.OperationID, fence) != nil {
		return fence, &IntegrityError{}
	}
	fence.State = data.FenceHeld
	return fence, nil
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
		inputRaw, err := json.Marshal(SQLiteRetireInput{Kind: ops.SQLiteRetire, App: p.Candidate.App, PlanID: p.ID})
		if err != nil {
			return err
		}
		secretRef := sqliteHash(inputRaw)
		inputHash := digest(inputRaw)
		now := timestamp()
		if _, err = tx.ExecContext(ctx, `INSERT INTO operations
			(id,plan_id,requester,idempotency_key,state,created_at,updated_at,kind,app,app_id,secret_ref,input,input_hash)
			VALUES(?,NULL,?,?,?,?,?,?,?,?,?,?,?)`,
			o.ID, p.Requester, "archive:"+o.ID, ops.Preflight, now, now, ops.SQLiteRetire, p.Candidate.App, p.Candidate.Incarnation, secretRef, inputRaw, inputHash); err != nil {
			return err
		}
		for _, database := range p.Candidate.Databases {
			fence, err := holdDataFenceTx(ctx, tx, database.Reference().DatabaseID, o.ID)
			if err != nil {
				return err
			}
			o.Fences = append(o.Fences, fence)
		}
		claimRaw, err := json.Marshal(archiveClaimRecord{Fences: o.Fences})
		if err != nil || len(claimRaw) > 65536 {
			return ErrInvalid
		}
		if _, err = tx.ExecContext(ctx, `UPDATE operations
			SET archive_id=?,archive_plan_id=?,archive_op_id=?,archive_claim=?
			WHERE id=?`, p.ArchiveID, p.ID, o.ID, claimRaw, o.ID); err != nil {
			return err
		}
		stageRaw, err := json.Marshal(archiveStagePayload{Sequence: o.Sequence, Stage: o.Stage})
		if err != nil {
			return err
		}
		return appendArchiveJournalEvent(ctx, tx, o.ID, archiveStageEvent, stageRaw, now)
	})
	return o, err
}

func appendArchiveStage(ctx context.Context, tx *sql.Tx, o archive.Operation, next archive.Stage) (archive.Operation, archiveAttempt, error) {
	current, exists, err := readArchiveOperation(ctx, tx, o.PlanID)
	if err != nil || !exists || !reflect.DeepEqual(current, o) || !archive.Next(o.Stage, next) {
		return o, archiveAttempt{}, ErrConflict
	}
	attempt, err := readArchiveAttemptByArchive(ctx, tx, o.ArchiveID)
	if err != nil || attempt.OperationID != o.ID {
		return o, archiveAttempt{}, errors.Join(ErrConflict, err)
	}
	o.Sequence++
	o.Stage = next
	payload, err := json.Marshal(archiveStagePayload{Sequence: o.Sequence, Stage: o.Stage})
	if err != nil {
		return o, archiveAttempt{}, err
	}
	if err = appendArchiveJournalEvent(ctx, tx, attempt.TaskOperationID, archiveStageEvent, payload, timestamp()); err != nil {
		return o, archiveAttempt{}, err
	}
	return o, attempt, nil
}

func (s *Store) AdvanceArchive(ctx context.Context, o archive.Operation, next archive.Stage) (archive.Operation, error) {
	if next == archive.CoverageVerified || next == archive.Prepared {
		return o, ErrInvalid
	}
	var updated archive.Operation
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var err error
		updated, _, err = appendArchiveStage(ctx, tx, o, next)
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
		next, attempt, err := appendArchiveStage(ctx, tx, o, archive.CoverageVerified)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "UPDATE operations SET archive_coverage=? WHERE id=? AND archive_coverage IS NULL", raw, attempt.TaskOperationID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrConflict, err)
		}
		updated = next
		return nil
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
		attempt, err := readArchiveAttemptByArchive(ctx, tx, o.ArchiveID)
		if err != nil || attempt.OperationID != o.ID || len(attempt.Manifest) != 0 {
			return errors.Join(ErrConflict, err)
		}
		expected, err := json.Marshal(m.Coverage)
		if err != nil || len(attempt.Coverage) == 0 || !bytes.Equal(expected, attempt.Coverage) {
			return ErrConflict
		}
		next, _, err := appendArchiveStage(ctx, tx, o, archive.Prepared)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "UPDATE operations SET archive_manifest=? WHERE id=? AND archive_manifest IS NULL", raw, attempt.TaskOperationID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrConflict, err)
		}
		updated = next
		return nil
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
	attempt, err := readArchiveAttemptByArchive(ctx, q, id)
	if errors.Is(err, ErrNotFound) || err == nil && len(attempt.Manifest) == 0 {
		return archive.Manifest{}, sql.ErrNoRows
	}
	if err != nil {
		return archive.Manifest{}, err
	}
	var m archive.Manifest
	if len(attempt.Manifest) > archive.MaxManifestBytes || json.Unmarshal(attempt.Manifest, &m) != nil || !m.Valid() || m.Plan.ArchiveID != id || m.OperationID != attempt.OperationID {
		return archive.Manifest{}, &IntegrityError{}
	}
	canonical, err := json.Marshal(m)
	if err != nil || !bytes.Equal(attempt.Manifest, canonical) {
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
