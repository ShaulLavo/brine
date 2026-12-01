package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

// claimWindow bounds the age of an intent's claim time at its transaction.
const claimWindow = time.Minute

// SQLiteLocationObserver reads the pre-stop database directory identity. Its
// value is only a claim: the journal admits it against protected allocation
// evidence and runner ownership, and the held source must later match it.
type SQLiteLocationObserver func(context.Context, data.SQLiteDatabaseBinding) (sqliteprep.Location, error)

// SQLiteSchemaObserver reads the actual source schema with the registered
// definitions of that database. Its result is only a claim: the journal admits
// it against the current declaration and registry, and every later held-source
// and host observation must equal it.
type SQLiteSchemaObserver func(context.Context, data.SQLiteDatabaseBinding, []data.SQLiteSchemaDefinition) data.SQLiteSchemaObservation

// SQLitePreparationJournal is the protected sqliteprep.Journal of one task.
// Writes need the store-minted mutation guard presented at Claim, or for
// abandon the source hold beneath it; reads rejoin every protected record.
type SQLitePreparationJournal struct {
	store    *Store
	location SQLiteLocationObserver
	schema   SQLiteSchemaObserver
	guard    *SQLiteMutationGuard
}

func (s *Store) SQLitePreparationJournal(location SQLiteLocationObserver) *SQLitePreparationJournal {
	return &SQLitePreparationJournal{store: s, location: location}
}

// SQLiteObservedPreparationJournal additionally selects a fresh preparation's
// schema from an actual source observation, so a declaration accepting
// several markers is resolved by evidence rather than refused or guessed.
func (s *Store) SQLiteObservedPreparationJournal(location SQLiteLocationObserver, schema SQLiteSchemaObserver) *SQLitePreparationJournal {
	return &SQLitePreparationJournal{store: s, location: location, schema: schema}
}

func sqliteNow() time.Time { return time.Now().UTC() }

func (j *SQLitePreparationJournal) readTx(ctx context.Context) (*sql.Tx, error) {
	return j.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

// ReadTask reports the joined task state. Success is returned only after the
// complete historical completion validates; a point-shaped row is not success.
func (j *SQLitePreparationJournal) ReadTask(ctx context.Context, task sqliteprep.Task) (sqliteprep.TaskStatus, error) {
	tx, err := j.readTx(ctx)
	if err != nil {
		return sqliteprep.TaskStatus{}, err
	}
	defer func() { _ = tx.Rollback() }()
	op, _, err := readSQLiteOperation(ctx, tx, task)
	if err != nil {
		return sqliteprep.TaskStatus{}, err
	}
	status := sqliteprep.TaskStatus{Task: task}
	if status.Claimed, err = sqliteClaimed(ctx, tx, op); err != nil {
		return status, err
	}
	switch op.State {
	case ops.Preflight:
		status.State = sqliteprep.Preflight
	case ops.Failed:
		status.State = sqliteprep.Failed
	case ops.RecoveryRequired:
		status.State = sqliteprep.RecoveryRequired
	case ops.Succeeded:
		receipt, err := readSQLiteSuccess(ctx, tx, op, task)
		if err != nil {
			return status, err
		}
		status.State, status.Receipt = sqliteprep.Succeeded, &receipt
	default:
		return status, ErrConflict
	}
	return status, tx.Commit()
}

// sqliteClaimed reports a protected claim: a preparation journal for a prepare
// task, or a joined stop intent or point consumer for an abandon task.
func sqliteClaimed(ctx context.Context, q dataQuerier, op ops.Operation) (bool, error) {
	if op.Kind == ops.SQLitePrepareAbandon {
		stopped, err := sqliteAbandonStopped(ctx, q, op)
		if err != nil || stopped {
			return stopped, err
		}
	}
	var effect sql.NullString
	if err := q.QueryRowContext(ctx, "SELECT effect_state FROM operations WHERE id=?", op.ID).Scan(&effect); err != nil {
		return false, err
	}
	return effect.Valid && !strings.HasPrefix(effect.String, "settled:"), nil
}

// Inspect derives the current scope, fence, lineage and point only from
// protected records. The observed location is admitted against allocation
// evidence; it is read before the transaction, never inside it.
func (j *SQLitePreparationJournal) Inspect(ctx context.Context, task sqliteprep.Task, in sqliteprep.Input) (sqliteprep.Facts, error) {
	location, err := j.observeLocation(ctx, in.DatabaseID)
	if err != nil {
		return sqliteprep.Facts{}, err
	}
	var observed *data.SQLiteSchemaObservation
	if task.Kind == sqliteprep.PrepareTask && in.Supersedes == "" {
		if observed, err = j.observeSchema(ctx, in.DatabaseID); err != nil {
			return sqliteprep.Facts{}, err
		}
	}
	tx, err := j.readTx(ctx)
	if err != nil {
		return sqliteprep.Facts{}, err
	}
	defer func() { _ = tx.Rollback() }()
	op, stored, err := readSQLiteOperation(ctx, tx, task)
	if err != nil || op.State != ops.Preflight || stored != in {
		return sqliteprep.Facts{}, errors.Join(sqliteRefuse(sqliteprep.InvalidEvidence), err)
	}
	now := sqliteNow()
	c, err := readSQLiteCurrent(ctx, tx, in, now)
	if err != nil {
		return sqliteprep.Facts{}, err
	}
	if err = c.location(location, uint32(os.Geteuid()), uint32(os.Getegid())); err != nil { //nolint:gosec // Runner IDs are nonnegative.
		return sqliteprep.Facts{}, err
	}
	facts := sqliteprep.Facts{Location: location, CredentialExpiresAt: c.expires}
	if task.Kind == sqliteprep.PrepareTask && in.Supersedes == "" {
		return j.freshFacts(c, task, facts, observed, now)
	}
	return facts, j.lineageFacts(ctx, tx, c, task, in, &facts, now)
}

// observeSchema reads the actual source with every registered definition of
// the database before the read transaction. Without an observer it reports
// nothing and the single-marker rule applies.
func (j *SQLitePreparationJournal) observeSchema(ctx context.Context, database data.DatabaseID) (*data.SQLiteSchemaObservation, error) {
	if j.schema == nil {
		return nil, nil
	}
	permit, err := readReplicaPermit(ctx, j.store.db, database)
	if err != nil {
		return nil, err
	}
	definitions, err := readRegisteredSQLiteSchemas(ctx, j.store.db, permit.Database)
	if err != nil {
		return nil, err
	}
	observed := j.schema(ctx, permit.Database, definitions)
	return &observed, nil
}

func readRegisteredSQLiteSchemas(ctx context.Context, q dataQuerier, database data.SQLiteDatabaseBinding) ([]data.SQLiteSchemaDefinition, error) {
	var raw []byte
	if err := q.QueryRowContext(ctx, "SELECT definitions FROM databases WHERE id=?", database.DatabaseID).Scan(&raw); err != nil {
		return nil, err
	}
	registry, err := decodeSchemaRegistry(raw)
	if err != nil {
		return nil, err
	}
	if len(registry) > 64 {
		return nil, &IntegrityError{}
	}
	definitions := make([]data.SQLiteSchemaDefinition, 0, len(registry))
	for _, marker := range slices.Sorted(maps.Keys(registry)) {
		definitions = append(definitions, data.SQLiteSchemaDefinition{Database: database.Name, Marker: marker, CatalogSHA256: registry[marker]})
	}
	return definitions, nil
}

func (j *SQLitePreparationJournal) observeLocation(ctx context.Context, database data.DatabaseID) (sqliteprep.Location, error) {
	if j.location == nil {
		return sqliteprep.Location{}, ErrInvalid
	}
	permit, err := readReplicaPermit(ctx, j.store.db, database)
	if err != nil {
		return sqliteprep.Location{}, err
	}
	return j.location(ctx, permit.Database)
}

func (j *SQLitePreparationJournal) freshFacts(c sqliteCurrent, task sqliteprep.Task, facts sqliteprep.Facts, observed *data.SQLiteSchemaObservation, now time.Time) (sqliteprep.Facts, error) {
	scope, err := sqliteTaskScope(c, task.Kind, nil, observed, now)
	if err != nil {
		return facts, err
	}
	// An existing held fence belongs to another owner; fresh never adopts it.
	if c.held != nil {
		return facts, sqliteRefuse(sqliteprep.LocalUncertain)
	}
	id, err := data.NewID()
	if err != nil {
		return facts, err
	}
	facts.Scope = scope
	facts.Fence = data.QuiescenceFence{ID: data.FenceID(id), DatabaseID: scope.DatabaseID, IncarnationID: scope.IncarnationID, OperationID: task.OperationID, State: data.FenceHeld}
	return facts, nil
}

func (j *SQLitePreparationJournal) lineageFacts(ctx context.Context, tx *sql.Tx, c sqliteCurrent, task sqliteprep.Task, in sqliteprep.Input, facts *sqliteprep.Facts, now time.Time) error {
	previous := in.Supersedes
	if task.Kind == sqliteprep.AbandonTask {
		previous = in.PreparationID
	}
	lineage, prev, err := readSQLiteLineage(ctx, tx, previous)
	if err != nil {
		return errors.Join(sqliteRefuse(sqliteprep.InvalidEvidence), err)
	}
	if prev.intent.Scope.DatabaseID != in.DatabaseID || c.held == nil || *c.held != prev.intent.Fence {
		return sqliteRefuse(sqliteprep.InvalidEvidence)
	}
	facts.Scope, err = sqliteTaskScope(c, task.Kind, &prev.intent.Scope, nil, now)
	if err != nil {
		return err
	}
	facts.Fence, facts.Lineage, facts.Point = prev.intent.Fence, &lineage, prev.point
	facts.UncertainSnapshot = prev.uncertainSnapshot()
	return nil
}

// sqliteTaskScope re-derives the scope a task may use now. Preparation needs
// current retention and exact credentials; abandon keeps the original record.
func sqliteTaskScope(c sqliteCurrent, kind sqliteprep.TaskKind, previous *sqliteprep.Scope, observed *data.SQLiteSchemaObservation, now time.Time) (sqliteprep.Scope, error) {
	schema, err := c.schema(previous, observed, now)
	if err != nil {
		return sqliteprep.Scope{}, err
	}
	scope := c.scope
	scope.Schema = schema
	if kind != sqliteprep.AbandonTask {
		return scope, c.authorization
	}
	if previous == nil {
		return sqliteprep.Scope{}, sqliteRefuse(sqliteprep.InvalidEvidence)
	}
	scope.Retention = previous.Retention
	return scope, nil
}

// Claim atomically binds the real preflight task, current scope, fence and
// fixed mode. Fresh records its own fence; supersede consumes its predecessor
// under the identical original fence. Only store-minted guards are accepted.
func (j *SQLitePreparationJournal) Claim(ctx context.Context, i sqliteprep.Intent, observation sqliteprep.HostObservation, held sqliteprep.StoppedSource) error {
	guard, hold, err := j.claimAuthority(ctx, i, observation, held)
	if err != nil {
		return err
	}
	observed, err := claimObservation(ctx, observation, held)
	if err != nil {
		return err
	}
	location, err := j.observeLocation(ctx, i.Scope.DatabaseID)
	if err != nil || location != i.Location {
		return errors.Join(sqliteRefuse(sqliteprep.LocalUncertain), err)
	}
	err = j.store.withWrite(ctx, func(tx *sql.Tx) error {
		if err := j.claimTx(ctx, tx, i, observed, guard); err != nil {
			return err
		}
		if !guard.live(j.store, i.Scope.DatabaseID) || hold != nil && !hold.live(j.store, i.Scope.DatabaseID) {
			return ErrConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	j.guard = guard
	return nil
}

// claimAuthority accepts only this store's live guard and, for a stopped mode,
// its live source hold. Running modes prove the replica lifetime lock is held
// by its supervisor; the store never starts a replica.
func (j *SQLitePreparationJournal) claimAuthority(ctx context.Context, i sqliteprep.Intent, observation sqliteprep.HostObservation, held sqliteprep.StoppedSource) (*SQLiteMutationGuard, *SQLiteSourceHold, error) {
	guard := sqliteGuardOf(observation)
	if i.Validate() != nil || !guard.live(j.store, i.Scope.DatabaseID) {
		return nil, nil, ErrConflict
	}
	stopped := i.Arm != sqliteprep.LTX || i.Mode == sqliteprep.SupersedeReverify
	if !stopped {
		if held != nil {
			return nil, nil, ErrConflict
		}
		return guard, nil, guard.requireRunningReplica(ctx)
	}
	hold := sqliteHoldOf(held)
	if !hold.live(j.store, i.Scope.DatabaseID) || hold.guard != guard {
		return nil, nil, ErrConflict
	}
	return guard, hold, nil
}

// sqliteObserved is the live host observation and held-source recheck made
// immediately before the claim transaction, outside it.
type sqliteObserved struct {
	host   sqliteprep.Observation
	bundle *sqliteprep.StoppedBundle
}

func claimObservation(ctx context.Context, observation sqliteprep.HostObservation, held sqliteprep.StoppedSource) (sqliteObserved, error) {
	o, err := observation.Observe(ctx)
	if err != nil {
		return sqliteObserved{}, err
	}
	out := sqliteObserved{host: o}
	if held == nil {
		return out, nil
	}
	bundle, err := held.Recheck(ctx)
	if err != nil {
		return sqliteObserved{}, err
	}
	out.bundle = &bundle
	return out, nil
}

// sqliteSelectionAdmits requires the intent's fixed mode, arm, stop requirement
// and inherited references to equal Select over protected lineage and the
// live observation. A request never supplies them.
func sqliteSelectionAdmits(i sqliteprep.Intent, scope sqliteprep.Scope, lineage *sqliteprep.Lineage, observed sqliteObserved) bool {
	sel, err := sqliteprep.Select(scope, lineage, observed.host, observed.bundle, sqliteNow())
	return err == nil && sel.Mode == i.Mode && sel.Arm == i.Arm && sel.StopWritersRequired == i.StopWritersRequired && sel.CoverageOrigin == i.CoverageOrigin && sel.BaselineFrom == i.BaselineFrom
}

func (j *SQLitePreparationJournal) claimTx(ctx context.Context, tx *sql.Tx, i sqliteprep.Intent, observed sqliteObserved, guard *SQLiteMutationGuard) error {
	now := sqliteNow()
	if i.ClaimedAt.After(now) || now.Sub(i.ClaimedAt) > claimWindow {
		return ErrConflict
	}
	op, in, err := readSQLiteOperation(ctx, tx, i.Task)
	if err != nil || op.State != ops.Preflight || in != i.Input {
		return errors.Join(ErrConflict, err)
	}
	if claimed, err := sqliteClaimed(ctx, tx, op); err != nil || claimed {
		return errors.Join(ErrConflict, err)
	}
	c, err := readSQLiteCurrent(ctx, tx, i.Input, now)
	if err != nil {
		return err
	}
	if err = guard.admitUnreleased(c, i.Task.Kind); err != nil {
		return err
	}
	if err = c.location(i.Location, uint32(os.Geteuid()), uint32(os.Getegid())); err != nil { //nolint:gosec // Runner IDs are nonnegative.
		return err
	}
	if i.Mode == sqliteprep.Fresh {
		return j.claimFresh(ctx, tx, c, i, observed, now)
	}
	return j.claimSuccessor(ctx, tx, c, i, observed, now)
}

func (j *SQLitePreparationJournal) claimFresh(ctx context.Context, tx *sql.Tx, c sqliteCurrent, i sqliteprep.Intent, observed sqliteObserved, now time.Time) error {
	// The fresh schema is re-derived from the live guarded host observation,
	// never from the intent; it must name the identical admitted schema.
	scope, err := sqliteTaskScope(c, i.Task.Kind, nil, &observed.host.Schema, now)
	if err != nil || !sameSQLiteCurrent(i.Scope, scope) || c.held != nil || i.Fence.OperationID != i.Task.OperationID || !sqliteSelectionAdmits(i, scope, nil, observed) {
		return errors.Join(ErrConflict, err)
	}
	f := i.Fence
	res, err := tx.ExecContext(ctx, `UPDATE databases SET fence_id=?,fence_owner=?
		WHERE id=? AND app_id=? AND fence_id IS NULL AND pending_replica_change IS NULL`,
		f.ID, f.OperationID, f.DatabaseID, f.IncarnationID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrConflict, err)
	}
	return insertSQLitePreparation(ctx, tx, i)
}

func (j *SQLitePreparationJournal) claimSuccessor(ctx context.Context, tx *sql.Tx, c sqliteCurrent, i sqliteprep.Intent, observed sqliteObserved, now time.Time) error {
	lineage, prev, err := readSQLiteLineage(ctx, tx, i.Input.Supersedes)
	if err != nil {
		return errors.Join(ErrConflict, err)
	}
	scope, err := sqliteTaskScope(c, i.Task.Kind, &prev.intent.Scope, nil, now)
	if err != nil || !sameSQLiteCurrent(i.Scope, scope) || !sqliteprep.SameLineageScope(prev.intent.Scope, scope) {
		return errors.Join(ErrConflict, err)
	}
	if !lineage.Terminal || !lineage.Unconsumed || prev.intent.Task.Requester != i.Task.Requester || prev.intent.Fence != i.Fence || prev.intent.Location != i.Location || c.held == nil || *c.held != i.Fence {
		return ErrConflict
	}
	if !sqliteSelectionAdmits(i, scope, &lineage, observed) {
		return ErrConflict
	}
	consumer := sqliteprep.Consumer{PreparationID: prev.intent.Input.PreparationID, OperationID: i.Task.OperationID, Requester: i.Task.Requester, App: i.Task.App, InputSHA256: i.Task.InputSHA256, Kind: sqliteprep.SupersedeConsumer, SuccessorID: i.Input.PreparationID, PolicySHA256: i.Scope.PolicySHA256, ClaimedAt: i.ClaimedAt}
	if err := consumeSQLitePreparationTx(ctx, tx, prev.intent.Input.PreparationID, consumer); err != nil {
		return err
	}
	return insertSQLitePreparation(ctx, tx, i)
}

func consumeSQLitePreparationTx(ctx context.Context, tx *sql.Tx, prepID string, consumer sqliteprep.Consumer) error {
	if consumer.Validate() != nil || consumer.PreparationID != prepID {
		return ErrInvalid
	}
	rec, _, _, err := readSQLitePrepRecord(ctx, tx, prepID)
	if err != nil || rec.Consumer != nil {
		return errors.Join(ErrConflict, err)
	}
	c := consumer
	rec.Consumer = &c
	if err := writeSQLitePrepRecord(ctx, tx, rec, false); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM backup_points WHERE id=? AND prepared=1)", prepID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	res, err := tx.ExecContext(ctx, "UPDATE backup_points SET consumed_by_operation_id=? WHERE id=? AND prepared=1 AND consumed_by_operation_id IS NULL", consumer.OperationID, prepID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func insertSQLitePreparation(ctx context.Context, tx *sql.Tx, i sqliteprep.Intent) error {
	claimed := sqliteprep.Event{PreparationID: i.Input.PreparationID, Sequence: 1, Stage: sqliteprep.Claimed, At: i.ClaimedAt}
	rec := sqlitePrepJournalRecord{Intent: i, Events: []sqliteprep.Event{claimed}}
	if err := writeSQLitePrepRecord(ctx, tx, rec, true); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE operations SET effect_state=?,effect_fence_id=? WHERE id=? AND effect_state IS NULL",
		"claimed:"+i.Input.PreparationID, i.Fence.ID, i.Task.OperationID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func insertSQLiteEvent(ctx context.Context, tx *sql.Tx, e sqliteprep.Event) error {
	if e.Validate() != nil {
		return ErrInvalid
	}
	rec, _, _, err := readSQLitePrepRecord(ctx, tx, e.PreparationID)
	if err != nil {
		return err
	}
	rec.Events = append(rec.Events, e)
	return writeSQLitePrepRecord(ctx, tx, rec, false)
}

// Append records one checked mode-specific edge. Retained coverage must be the
// exact protected origin source and a recorded stopped baseline must match
// the inherited one; prepared is reserved for atomic completion.
func (j *SQLitePreparationJournal) Append(ctx context.Context, i sqliteprep.Intent, e sqliteprep.Event) error {
	needsHold := i.Arm != sqliteprep.LTX || i.Mode == sqliteprep.SupersedeReverify || e.Stage == sqliteprep.ReplicaStopped
	if !j.guard.live(j.store, i.Scope.DatabaseID) || e.Stage == sqliteprep.Prepared || needsHold && !j.guard.source.Load().live(j.store, i.Scope.DatabaseID) {
		return ErrConflict
	}
	return j.store.withWrite(ctx, func(tx *sql.Tx) error {
		prev, err := readSQLiteAppendable(ctx, tx, i)
		if err != nil {
			return err
		}
		holdRequired := needsHold || prev.event(sqliteprep.ReplicaStopped) != nil
		if holdRequired && !j.guard.source.Load().live(j.store, i.Scope.DatabaseID) {
			return ErrConflict
		}
		candidate := prev.history()
		candidate.Events = append(candidate.Events, e)
		if candidate.Validate() != nil {
			return ErrConflict
		}
		if err = checkSQLiteInheritance(ctx, tx, i, e); err != nil {
			return err
		}
		if err = insertSQLiteEvent(ctx, tx, e); err != nil {
			return err
		}
		if !j.guard.live(j.store, i.Scope.DatabaseID) || holdRequired && !j.guard.source.Load().live(j.store, i.Scope.DatabaseID) {
			return ErrConflict
		}
		return nil
	})
}

// readSQLiteAppendable requires the exact canonical intent of an unconsumed,
// incomplete preflight preparation that still holds its original fence.
func readSQLiteAppendable(ctx context.Context, tx *sql.Tx, i sqliteprep.Intent) (sqlitePreparation, error) {
	prev, err := readSQLitePreparation(ctx, tx, i.Input.PreparationID)
	if err != nil {
		return prev, err
	}
	raw, err := sqliteprep.Encode(i)
	if err != nil || !bytes.Equal(raw, prev.raw) || prev.state != ops.Preflight || prev.consumed || prev.point != nil {
		return prev, errors.Join(ErrConflict, err)
	}
	var held bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM databases
		WHERE id=? AND app_id=? AND fence_id=? AND fence_owner=?)`,
		i.Fence.DatabaseID, i.Fence.IncarnationID, i.Fence.ID, i.Fence.OperationID).Scan(&held)
	if err != nil || !held {
		return prev, errors.Join(ErrConflict, err)
	}
	return prev, nil
}

func checkSQLiteInheritance(ctx context.Context, tx *sql.Tx, i sqliteprep.Intent, e sqliteprep.Event) error {
	if e.Stage == sqliteprep.ReplicaStopped && i.BaselineFrom != "" {
		origin, err := readSQLitePreparation(ctx, tx, i.BaselineFrom)
		if err != nil {
			return err
		}
		baseline := origin.event(sqliteprep.ReplicaStopped)
		if baseline == nil || !baseline.Stopped.Matches(*e.Stopped) {
			return sqliteRefuse(sqliteprep.StoppedSourceChanged)
		}
	}
	if e.Stage != sqliteprep.CoverageRetained {
		return nil
	}
	origin, err := readSQLitePreparation(ctx, tx, i.CoverageOrigin)
	if err != nil {
		return err
	}
	uploaded := origin.event(sqliteprep.CoverageUploaded)
	if uploaded == nil || !sqliteSameJSON(*uploaded.Source, *e.Source) {
		return ErrConflict
	}
	return nil
}

func sqliteSameJSON(a, b any) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}
