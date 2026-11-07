package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type SQLiteChangeJournal struct {
	store *Store
	held  *SQLiteChangeGuard
}

func (s *Store) SQLiteChangeJournal(held *SQLiteChangeGuard) *SQLiteChangeJournal {
	return &SQLiteChangeJournal{store: s, held: held}
}

func (j *SQLiteChangeJournal) Claim(ctx context.Context) (sqliteswap.Attempt, error) {
	g := j.held
	if !g.live(j.store) || g.operation != g.attempt {
		return sqliteswap.Attempt{}, ErrConflict
	}
	observation, err := g.check(ctx, sqliteswap.Claimed)
	if err != nil {
		return sqliteswap.Attempt{}, err
	}
	tx, cancel, err := j.store.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return sqliteswap.Attempt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	a, err := j.claimTx(ctx, tx, observation)
	if err != nil {
		return a, err
	}
	return a, g.commit(ctx, tx, sqliteswap.Claimed, observation)
}
func (j *SQLiteChangeJournal) claimTx(ctx context.Context, tx *sql.Tx, o SQLiteChangeObservation) (sqliteswap.Attempt, error) {
	g := j.held
	op, in, err := readSQLiteChangeOperation(ctx, tx, g.operation)
	if err != nil || op.Kind != ops.SQLiteMigrate || op.State != ops.Preflight || in.PlanID != g.planID {
		return sqliteswap.Attempt{}, errors.Join(ErrConflict, err)
	}
	var existing string
	err = tx.QueryRowContext(ctx, "SELECT operation_id FROM data_sqlite_change_attempts WHERE plan_id=?", g.planID).Scan(&existing)
	if err == nil {
		return sqliteswap.Attempt{}, ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return sqliteswap.Attempt{}, err
	}
	m, err := readSQLiteChangePlan(ctx, tx, g.planID)
	if err != nil {
		return sqliteswap.Attempt{}, err
	}
	now := j.store.changeNow()
	if !now.Before(m.ExpiresAt) || now.Before(m.IssuedAt) {
		return sqliteswap.Attempt{}, &sqliteswap.Refusal{Code: "plan_stale"}
	}
	facts, c, err := readSQLiteChangeFacts(ctx, tx, m.Facts.App, m.Facts.DatabaseID, now)
	if err != nil || facts.Facts != m.Facts || !sqliteSameJSON(facts.Safety, m.Safety) || !facts.Prepared.Stopped.Matches(o.Stopped) {
		return sqliteswap.Attempt{}, errors.Join(ErrConflict, err)
	}
	if err = admitSQLiteChangeBudget(m, o, sqliteswap.Claimed); err != nil {
		return sqliteswap.Attempt{}, err
	}
	if err = validateSQLiteChangeAuthority(g.policy, m, c, now); err != nil {
		return sqliteswap.Attempt{}, err
	}
	if err = admitSQLiteChangeSchemas(ctx, tx, m, c, o.Host.Schema); err != nil {
		return sqliteswap.Attempt{}, err
	}
	if sqliteswap.Classify(o.Layout, o.Locations) != sqliteswap.OriginalLive || o.Candidate != nil || o.Source.DB.Kind != sqliteswap.Regular {
		return sqliteswap.Attempt{}, &sqliteswap.Refusal{Code: "local_uncertainty"}
	}
	prefix, err := data.RemotePrefix(c.permit.Replica.Destination.BasePrefix, c.scope.IncarnationID, c.scope.DatabaseID, m.NewEpoch)
	if err != nil || prefix != m.NewPrefix || g.target != m.Facts.TargetSHA256 {
		return sqliteswap.Attempt{}, &sqliteswap.Refusal{Code: "plan_stale"}
	}
	if err = checkSQLiteChangePrefix(ctx, tx, m, o.NewPrefix, now); err != nil {
		return sqliteswap.Attempt{}, err
	}
	if err = checkDestinationOwner(ctx, tx, c.permit.Replica.Destination.Endpoint, c.permit.Replica.Destination.Bucket, prefix, c.scope.BindingID); err != nil {
		return sqliteswap.Attempt{}, err
	}
	prep, err := readSQLitePreparation(ctx, tx, m.Safety.PreparationID)
	if err != nil || prep.point == nil || prep.consumed || prep.state != ops.Succeeded || prep.intent.Fence.ID != m.Safety.FenceID {
		return sqliteswap.Attempt{}, errors.Join(ErrConflict, err)
	}
	consumer := sqliteprep.Consumer{PreparationID: m.Safety.PreparationID, OperationID: op.ID, Requester: op.Requester, App: op.App, InputSHA256: op.SecretRef, Kind: sqliteprep.ReviewedConsumer, PreparedSHA256: m.Safety.PreparedSHA256, ReviewedPlanSHA256: g.planID[7:], PolicySHA256: m.Facts.PolicySHA256, RetentionSHA256: m.RetentionSHA256, Bounds: &m.Bounds, ClaimedAt: now, RecoverUntil: now.Add(time.Duration(m.Bounds.RecoveryWindowSeconds) * time.Second)}
	if !consumer.Admits(prep.intent, *prep.point, facts.Scope, now) {
		return sqliteswap.Attempt{}, &sqliteswap.Refusal{Code: "prepared_point_expired"}
	}
	return insertSQLiteChangeClaim(ctx, tx, m, op, consumer, o.Source, c.permit.Replica.Destination)
}
func admitSQLiteChangeSchemas(ctx context.Context, q dataQuerier, m sqliteswap.Manifest, c sqliteCurrent, observed data.SQLiteSchemaObservation) error {
	if observed.State != data.VerifiedSchema || observed.DatabaseID != m.Facts.DatabaseID || observed.Marker != m.Source.Marker || observed.CatalogSHA256 != m.Source.CatalogSHA256 || c.accepted[m.Source.Marker] != m.Source.CatalogSHA256 || c.accepted[m.Destination.Marker] != m.Destination.CatalogSHA256 {
		return ErrConflict
	}
	for _, ref := range m.Compatible {
		release, err := readRelease(ctx, q, m.Facts.App, ref.ReleaseID)
		if err != nil {
			return err
		}
		_, desired, err := loadPlan(ctx, q, release.PlanID)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(desired.SchemaCompatibility)
		if err != nil || sqliteHash(raw) != ref.DeclarationSHA256 || !acceptsSQLiteMarker(desired.SchemaCompatibility, m.Destination.Database, m.Destination.Marker) {
			return ErrConflict
		}
	}
	return nil
}
func acceptsSQLiteMarker(sets []data.SQLiteSchemaCompatibility, database data.DatabaseName, marker string) bool {
	for _, set := range sets {
		if set.Database == database && slices.Contains(set.Accepts, marker) {
			return true
		}
	}
	return false
}
func insertSQLiteChangeClaim(ctx context.Context, tx *sql.Tx, m sqliteswap.Manifest, op ops.Operation, c sqliteprep.Consumer, source sqliteswap.BundleSeal, destination data.Destination) (sqliteswap.Attempt, error) {
	consumer, err := sqliteprep.Encode(c)
	if err != nil {
		return sqliteswap.Attempt{}, err
	}
	sealed, err := json.Marshal(source)
	if err != nil {
		return sqliteswap.Attempt{}, err
	}
	a := sqliteswap.Attempt{Purpose: m.Purpose, PlanID: "", OperationID: op.ID, PreparationID: c.PreparationID, PreparedSHA256: c.PreparedSHA256, ConsumerSHA256: sqliteHash(consumer), FenceID: m.Safety.FenceID, FenceOwnerOpID: m.Safety.FenceOwnerOpID, BindingID: m.Facts.BindingID, SourceEpochID: m.Facts.EpochID, NewEpochID: m.NewEpoch, SourceSealSHA256: sqliteHash(sealed), ClaimedAt: c.ClaimedAt}
	manifest, err := sqliteswap.EncodeManifest(m)
	if err != nil {
		return a, err
	}
	a.PlanID = "sha256:" + sqliteHash(manifest)
	raw, err := sqliteswap.EncodeAttempt(a)
	if err != nil {
		return a, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_attempts VALUES(?,?,?,?,?,?,?)", a.OperationID, a.PlanID, a.PreparationID, a.BindingID, a.SourceEpochID, a.NewEpochID, raw); err != nil {
		return a, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_point_consumers VALUES(?,?,?,NULL,?)", a.PreparationID, a.OperationID, c.Kind, consumer); err != nil {
		return a, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_epochs VALUES(?,?,?,?,?,?,?)", a.NewEpochID, a.BindingID, a.SourceEpochID, a.OperationID, destination.Endpoint, destination.Bucket, m.NewPrefix); err != nil {
		return a, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_proofs VALUES(?,?,?)", a.OperationID, a.SourceSealSHA256, sealed); err != nil {
		return a, err
	}
	e, err := sqliteswap.Begin(a)
	if err != nil {
		return a, err
	}
	return a, insertSQLiteChangeEvent(ctx, tx, a, e)
}
func insertSQLiteChangeEvent(ctx context.Context, tx *sql.Tx, a sqliteswap.Attempt, e sqliteswap.Event) error {
	var payload struct {
		Previous string `json:"previous_sha256"`
	}
	if json.Unmarshal(e.Bytes(), &payload) != nil {
		return ErrInvalid
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_events VALUES(?,?,?,?,?,?)", a.OperationID, e.Sequence(), e.Stage(), e.SHA256(), payload.Previous, e.Bytes())
	return err
}
