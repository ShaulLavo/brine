package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type SQLiteChangeFacts struct {
	Facts    sqliteswap.Facts
	Safety   sqliteswap.PreparedRef
	Scope    sqliteprep.Scope
	Replica  data.ReplicaBinding
	Prepared sqliteprep.PreparedPoint
}

func (s *Store) ReadSQLiteChangeFacts(ctx context.Context, app string, database data.DatabaseID) (SQLiteChangeFacts, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SQLiteChangeFacts{}, err
	}
	defer func() { _ = tx.Rollback() }()
	facts, _, err := readSQLiteChangeFacts(ctx, tx, app, database, s.changeNow())
	if err != nil {
		return facts, err
	}
	return facts, tx.Commit()
}
func readSQLiteChangeFacts(ctx context.Context, q *sql.Tx, app string, database data.DatabaseID, now time.Time) (SQLiteChangeFacts, sqliteCurrent, error) {
	c, err := readSQLiteCurrent(ctx, q, sqliteprep.Input{App: app, DatabaseID: database}, now)
	if err != nil {
		return SQLiteChangeFacts{}, c, err
	}
	if c.authorization != nil || c.held == nil || !c.permit.Replica.Committed {
		return SQLiteChangeFacts{}, c, ErrConflict
	}
	var preparation string
	err = q.QueryRowContext(ctx, `SELECT p.id FROM data_sqlite_preparations p JOIN data_sqlite_prepared_points point ON point.preparation_id=p.id WHERE p.database_id=? AND p.fence_id=? AND NOT EXISTS(SELECT 1 FROM data_sqlite_point_consumers consumer WHERE consumer.preparation_id=p.id)`, database, c.held.ID).Scan(&preparation)
	if err != nil {
		return SQLiteChangeFacts{}, c, errors.Join(ErrConflict, err)
	}
	prep, err := readSQLitePreparation(ctx, q, preparation)
	if err != nil || prep.point == nil {
		return SQLiteChangeFacts{}, c, errors.Join(ErrConflict, err)
	}
	return projectSQLiteChangeFacts(ctx, q, c, prep, now)
}
func projectSQLiteChangeFacts(ctx context.Context, q *sql.Tx, c sqliteCurrent, prep sqlitePreparation, now time.Time) (SQLiteChangeFacts, sqliteCurrent, error) {
	out := SQLiteChangeFacts{Scope: c.scope, Replica: c.permit.Replica, Prepared: *prep.point}
	schema, err := c.schema(&prep.intent.Scope, nil, now)
	if err != nil {
		return out, c, err
	}
	scope := c.scope
	scope.Schema = schema
	out.Scope = scope
	f := sqliteswap.Facts{App: scope.App, IncarnationID: scope.IncarnationID, DatabaseID: scope.DatabaseID, BindingID: scope.BindingID, EpochID: scope.EpochID, PolicySHA256: scope.PolicySHA256, GenerationID: string(scope.IncarnationID)}
	var release string
	if err = q.QueryRowContext(ctx, "SELECT current_id FROM release_heads WHERE app=?", scope.App).Scan(&release); err != nil {
		return out, c, err
	}
	r, err := readRelease(ctx, q, scope.App, release)
	if err != nil {
		return out, c, err
	}
	plan, _, err := loadPlan(ctx, q, r.PlanID)
	if err != nil {
		return out, c, err
	}
	target, err := json.Marshal(plan.Target)
	if err != nil {
		return out, c, err
	}
	f.ReleaseID, f.DesiredSHA256, f.TargetSHA256 = release, strings.TrimPrefix(plan.DesiredHash, "sha256:"), sqliteHash(target)
	if err = q.QueryRowContext(ctx, sqliteControlGenerationSQL).Scan(&f.Generation); err != nil {
		return out, c, err
	}
	p := prep.point
	digest, err := sqliteprep.Fingerprint(*p)
	if err != nil {
		return out, c, err
	}
	stopped, err := sqliteprep.Fingerprint(p.Stopped)
	if err != nil {
		return out, c, err
	}
	out.Facts = f
	out.Safety = sqliteswap.PreparedRef{PreparationID: p.PreparationID, PreparedSHA256: digest, Source: p.Source, FenceID: prep.intent.Fence.ID, FenceOwnerOpID: prep.intent.Fence.OperationID, StoppedSHA256: stopped, PreparedAt: p.PreparedAt, VerifiedAt: p.Verification.ObservedAt, ExpiresAt: p.ExpiresAt}
	return out, c, nil
}

const sqliteControlGenerationSQL = "SELECT (SELECT COUNT(*) FROM releases)+(SELECT COUNT(*) FROM app_removals)+(SELECT COUNT(*) FROM data_archive_retirements)+(SELECT COUNT(*) FROM data_engine_preparations)+(SELECT COUNT(*) FROM data_engine_desired_states)+(SELECT COUNT(*) FROM data_engine_route_states)"

func validateSQLiteChangeAuthority(pol policy.Policy, m sqliteswap.Manifest, c sqliteCurrent, now time.Time) error {
	if m.Budget.FreeFloorBytes < pol.MinimumFreeDiskBytes() {
		return &sqliteswap.Refusal{Code: "insufficient_disk"}
	}
	if err := validateSQLiteChangePolicy(pol, m); err != nil {
		return err
	}
	allowed := false
	for _, root := range pol.PersistentRoots() {
		allowed = allowed || root == string(c.permit.Database.Root)
	}
	destination, ok := pol.BackupDestination(c.permit.Replica.Destination.Reference)
	if !allowed || !ok || destination != c.permit.Replica.Destination {
		return ErrConflict
	}
	retention, ok := pol.BackupRetention(destination.Reference)
	raw, err := json.Marshal(retention)
	if err != nil || !ok || !retention.Admits(destination, now) || sqliteHash(raw) != c.scope.Retention.EvidenceSHA256 {
		return ErrConflict
	}
	return nil
}

func (s *Store) changeNow() time.Time {
	if s.changeClock != nil {
		return s.changeClock().UTC()
	}
	return time.Now().UTC()
}

func currentSQLiteChangeAuthority(pol policy.Policy, m sqliteswap.Manifest, c sqliteCurrent, now time.Time) (sqliteprep.Retention, error) {
	if m.Budget.FreeFloorBytes < pol.MinimumFreeDiskBytes() {
		return sqliteprep.Retention{}, ErrConflict
	}
	bounds, ok := pol.SQLiteChangeBounds()
	raw, err := pol.CanonicalBytes()
	if err != nil || !ok || bounds != m.Bounds || "sha256:"+sqliteHash(raw) != pol.Hash() || pol.Hash() != "sha256:"+c.scope.PolicySHA256 {
		return sqliteprep.Retention{}, ErrConflict
	}
	allowed := false
	for _, root := range pol.PersistentRoots() {
		allowed = allowed || root == string(c.permit.Database.Root)
	}
	destination, ok := pol.BackupDestination(c.permit.Replica.Destination.Reference)
	if !allowed || !ok || destination != c.permit.Replica.Destination {
		return sqliteprep.Retention{}, ErrConflict
	}
	evidence, ok := pol.BackupRetention(destination.Reference)
	if !ok || !evidence.Admits(destination, now) {
		return sqliteprep.Retention{}, ErrConflict
	}
	verified, err := time.Parse(time.RFC3339Nano, evidence.VerifiedAt)
	if err != nil {
		return sqliteprep.Retention{}, err
	}
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return sqliteprep.Retention{}, err
	}
	freshness := evidence.FreshnessSeconds
	if freshness > 30*24*3600 {
		return sqliteprep.Retention{}, ErrConflict
	}
	return sqliteprep.Retention{EvidenceSHA256: sqliteHash(encoded), ObservedAt: verified.UTC(), FreshUntil: verified.UTC().Add(time.Duration(freshness) * time.Second), RetainUntil: sqliteRetainIndefinitely}, nil
}
