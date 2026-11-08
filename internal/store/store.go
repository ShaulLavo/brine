// Package store owns the target runner's control database, separate from app data.
// SavePlan and LoadPlan verify the exact normalized desired hash and a digest of
// canonical plan bytes. A plan's fingerprint also binds inventory and prior
// releases. Apply must acquire the host lock, collect live inventory and policy,
// load BrineState, and replan-and-compare before any host mutation. Persistence
// alone is neither freshness nor authorization. No transaction does host I/O.
package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"time"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	_ "modernc.org/sqlite"
)

type PlanID = string
type OpID = string
type Operation = ops.Operation
type Event = ops.Event
type State = ops.State
type Release = ops.Release

const MaxEventBytes = ops.MaxEventBytes
const MaxPlanBytes = 16 << 20
const SchemaVersion = 41

var ErrNotFound = errors.New("control record not found")
var ErrConflict = errors.New("conflicting control record")
var ErrInvalid = errors.New("invalid control record")

type IntegrityError struct{}

func (*IntegrityError) Error() string { return "control record integrity check failed" }

type SchemaError struct{ Version int }

func (e *SchemaError) Error() string {
	return fmt.Sprintf("unsupported control schema version %d", e.Version)
}

type TransitionError struct{ From, To State }

func (*TransitionError) Error() string { return "illegal operation state transition" }

type StateConflictError = ops.StateConflictError

var ErrStateConflict = ops.ErrStateConflict

type Store struct {
	changeClock                func() time.Time
	removalClock               func() time.Time
	db                         *sql.DB
	dir                        string
	readOnly                   bool
	previewHost, previewLaunch ops.Lock
	cleanup                    func() error
}

// OpenContext requires an existing private runner state directory and applies
// the caller deadline to initialization. One connection per pool avoids lock
// upgrades; WAL permits other processes to read while a writer commits.
func OpenContext(ctx context.Context, stateDir string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, err
	}
	if err = secureStateDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "control.db")
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		f, err := openPrivateFile(file)
		if err != nil {
			return nil, err
		}
		if err = f.Close(); err != nil {
			return nil, err
		}
	}
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	for _, p := range []string{"journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(ON)", "busy_timeout(5000)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, dir: dir}
	if err = s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *Store) Close() error {
	err := s.db.Close()
	if s.cleanup != nil {
		err = errors.Join(err, s.cleanup())
	}
	return err
}

func (s *Store) migrate(ctx context.Context) (err error) {
	// SQLite requires foreign keys off outside the transaction while rebuilding
	// a referenced table. They are restored before Open returns on every path.
	if _, err = s.db.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	defer func() {
		_, e := s.db.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys=ON")
		err = errors.Join(err, e)
	}()
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return err
	}
	var version int
	err = tx.QueryRowContext(ctx, "SELECT version FROM schema_version").Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err = tx.ExecContext(ctx, "INSERT INTO schema_version VALUES(0)"); err != nil {
			return err
		}
		version = 0
	} else if err != nil {
		return err
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_version").Scan(&count); err != nil {
		return err
	}
	if count != 1 || version < 0 || version > SchemaVersion {
		return &SchemaError{version}
	}
	if version == 0 {
		if _, err = tx.ExecContext(ctx, schema); err != nil {
			return err
		}
		if err = migrateLegacyTransitions(ctx, tx); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE schema_version SET version=1"); err != nil {
			return err
		}
	}
	if version < 2 {
		if err = migrateOperations(ctx, tx); err != nil {
			return err
		}
	}
	if version < 3 {
		if err = migrateResolution(ctx, tx); err != nil {
			return err
		}
	}
	if version < 4 {
		if err = migrateData(ctx, tx); err != nil {
			return err
		}
	}
	if version < 5 {
		if err = migrateDataEvidence(ctx, tx); err != nil {
			return err
		}
	}
	if version < 6 {
		if err = migrateRestorePoints(ctx, tx); err != nil {
			return err
		}
	}
	if version < 7 {
		if err = migrateTasks(ctx, tx); err != nil {
			return err
		}
	}
	if version < 8 {
		if err = migrateDataInitialization(ctx, tx); err != nil {
			return err
		}
	}
	if version < 9 {
		if err = migrateReplicaRevisions(ctx, tx); err != nil {
			return err
		}
	}
	if version < 10 {
		if err = migratePlanInputs(ctx, tx); err != nil {
			return err
		}
	}
	if version < 11 {
		if err = migrateInitializationArtifacts(ctx, tx); err != nil {
			return err
		}
	}
	if version < 12 {
		if err = migrateArchives(ctx, tx); err != nil {
			return err
		}
	}
	if version < 13 {
		if err = migrateArchiveDispositions(ctx, tx); err != nil {
			return err
		}
	}
	if version < 14 {
		if err = migrateArchiveMaintenance(ctx, tx); err != nil {
			return err
		}
	}
	if version < 15 {
		if err = migrateEngineOwnership(ctx, tx); err != nil {
			return err
		}
	}
	if version < 16 {
		if err = migrateNativeEngineTransitions(ctx, tx); err != nil {
			return err
		}
	}
	if version < 17 {
		if err = migrateNativeCapture(ctx, tx); err != nil {
			return err
		}
	}
	if version < 18 {
		if err = migrateModulePublicationRecords(ctx, tx); err != nil {
			return err
		}
	}
	if version < 19 {
		if err = migrateManagedLifecycle(ctx, tx); err != nil {
			return err
		}
	}
	if version < 20 {
		if err = migrateNativeLiveRestore(ctx, tx); err != nil {
			return err
		}
	}
	if version < 21 {
		if err = migrateNativeArchive(ctx, tx); err != nil {
			return err
		}
	}
	if version < 22 {
		if err = migrateNativeBackupOperations(ctx, tx); err != nil {
			return err
		}
	}
	if version < 23 {
		if err = migrateNativeMaterial(ctx, tx); err != nil {
			return err
		}
	}
	if version < 24 {
		if err := migratePublicationReviewAcknowledgements(ctx, tx); err != nil {
			return err
		}
	}
	if version < 25 {
		if err = migrateArchiveMaintenanceTasks(ctx, tx); err != nil {
			return err
		}
	}
	if version < 26 {
		if err = migrateNativeInitialStages(ctx, tx); err != nil {
			return err
		}
	}
	if version < 27 {
		if err = migratePublicationSourcePreservationProof(ctx, tx); err != nil {
			return err
		}
	}
	if version < 28 {
		if err = migratePublicationTransitionProofs(ctx, tx); err != nil {
			return err
		}
	}
	if version < 29 {
		if err = migrateNativePreparationAbandon(ctx, tx); err != nil {
			return err
		}
	}
	if version < 30 {
		if err = migrateNativeMaterialActivation(ctx, tx); err != nil {
			return err
		}
	}

	if version < 31 {
		if err = migrateNativeArchiveIncomingTrees(ctx, tx); err != nil {
			return err
		}
	}

	if version < 32 {
		if err = migrateManagedPreparationPortRetirement(ctx, tx); err != nil {
			return err
		}
	}

	if version < 33 {
		if err = migrateCDNAttachments(ctx, tx); err != nil {
			return err
		}
	}

	if version < 34 {
		if err = migrateUDPReservations(ctx, tx); err != nil {
			return err
		}
	}

	if version < 35 {
		if err = migrateSQLitePreparation(ctx, tx); err != nil {
			return err
		}
	}

	if version < 36 {
		if err = migrateDrops(ctx, tx); err != nil {
			return err
		}
	}

	if version < 37 {
		if err = migrateSQLiteRemoval(ctx, tx); err != nil {
			return err
		}
	}

	if version < 38 {
		if err = migrateSQLiteChanges(ctx, tx); err != nil {
			return err
		}
	}

	if version < 39 {
		if err = migrateSQLiteRootQualifications(ctx, tx); err != nil {
			return err
		}
	}

	if version < 40 {
		if err = migrateSQLitePreparationIdentity(ctx, tx); err != nil {
			return err
		}
	}
	if version < 41 {
		if err = migratePersistentExecution(ctx, tx); err != nil {
			return err
		}
	}

	// Transitions are the current per-kind journal contract. Add new supported
	// edges transactionally without changing durable operation identities.
	if err = migrateOperationTransitions(ctx, tx); err != nil {
		return err
	}

	rows, e := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if e != nil {
		return e
	}
	broken := rows.Next()
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if broken {
		return &IntegrityError{}
	}
	return tx.Commit()
}

const schema = `
CREATE TABLE plans (id TEXT PRIMARY KEY, canonical BLOB NOT NULL, content_hash TEXT NOT NULL, desired BLOB NOT NULL, desired_hash TEXT NOT NULL);
CREATE TABLE transitions (from_state TEXT NOT NULL, to_state TEXT NOT NULL, PRIMARY KEY(from_state,to_state));
CREATE TABLE operations (id TEXT PRIMARY KEY, plan_id TEXT NOT NULL REFERENCES plans(id), requester TEXT NOT NULL, idempotency_key TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('queued','launch_unknown','preflight','preparing','quiescing','starting','checking','committing','rolling_back','succeeded','failed','rolled_back','recovery_required')), created_at TEXT NOT NULL, updated_at TEXT NOT NULL, UNIQUE(requester,idempotency_key));
CREATE TRIGGER legal_transition BEFORE UPDATE OF state ON operations WHEN OLD.state<>NEW.state AND NOT EXISTS (SELECT 1 FROM transitions WHERE from_state=OLD.state AND to_state=NEW.state) BEGIN SELECT RAISE(ABORT,'illegal state transition'); END;
CREATE TABLE events (operation_id TEXT NOT NULL REFERENCES operations(id), seq INTEGER NOT NULL CHECK(seq>0), kind TEXT NOT NULL, state TEXT NOT NULL, payload BLOB NOT NULL CHECK(length(payload)<=4096), created_at TEXT NOT NULL, PRIMARY KEY(operation_id,seq));
CREATE TRIGGER events_no_update BEFORE UPDATE ON events BEGIN SELECT RAISE(ABORT,'append-only events'); END;
CREATE TRIGGER events_no_delete BEFORE DELETE ON events BEGIN SELECT RAISE(ABORT,'append-only events'); END;
CREATE TRIGGER events_order BEFORE INSERT ON events WHEN NEW.seq<>COALESCE((SELECT MAX(seq)+1 FROM events WHERE operation_id=NEW.operation_id),1) BEGIN SELECT RAISE(ABORT,'event sequence'); END;
CREATE TABLE releases (app TEXT NOT NULL, id TEXT NOT NULL, plan_id TEXT NOT NULL REFERENCES plans(id), content BLOB NOT NULL, content_hash TEXT NOT NULL, committed_at TEXT NOT NULL, PRIMARY KEY(app,id));
CREATE TABLE release_heads (app TEXT PRIMARY KEY, current_id TEXT NOT NULL, previous_id TEXT, FOREIGN KEY(app,current_id) REFERENCES releases(app,id), FOREIGN KEY(app,previous_id) REFERENCES releases(app,id));
CREATE TRIGGER releases_no_update BEFORE UPDATE ON releases BEGIN SELECT RAISE(ABORT,'immutable releases'); END;
CREATE TRIGGER releases_no_delete BEFORE DELETE ON releases BEGIN SELECT RAISE(ABORT,'immutable releases'); END;
`

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func digest(b []byte) string { sum := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(sum[:]) }

func (s *Store) SavePlan(ctx context.Context, p plan.Plan, d policy.Desired) (PlanID, error) {
	b, err := p.CanonicalBytes()
	if err != nil {
		return "", ErrInvalid
	}
	desired, err := d.CanonicalBytes()
	if err != nil {
		return "", ErrInvalid
	}
	if len(b) > MaxPlanBytes || len(desired) > MaxPlanBytes || p.SchemaVersion != plan.SchemaVersion || !digestPattern.MatchString(p.Hash) || p.DesiredHash != digest(desired) || p.App != string(d.Name) || p.PolicyHash != d.PolicyHash || p.PolicyVersion != d.PolicyVersion {
		return "", &IntegrityError{}
	}
	// Plan serialization must never accidentally carry literal environment values.
	for _, change := range p.Changes {
		if change.Quadlet != nil && len(change.Quadlet.Desired.Environment) != 0 {
			return "", ErrInvalid
		}
	}
	tx, cancel, err := s.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "INSERT INTO plans VALUES(?,?,?,?,?) ON CONFLICT(id) DO NOTHING", p.Hash, b, digest(b), desired, p.DesiredHash)
	if err != nil {
		return "", err
	}
	var oldB, oldD []byte
	var oldHash, oldDH string
	if err = tx.QueryRowContext(ctx, "SELECT canonical,content_hash,desired,desired_hash FROM plans WHERE id=?", p.Hash).Scan(&oldB, &oldHash, &oldD, &oldDH); err != nil {
		return "", err
	}
	if !bytes.Equal(b, oldB) || !bytes.Equal(desired, oldD) || oldHash != digest(b) || oldDH != p.DesiredHash {
		return "", ErrConflict
	}
	input := p.DecisionInput()
	if len(input) > 0 {
		if len(input) > plan.MaxDecisionInputBytes || digest(input) != p.Hash {
			return "", &IntegrityError{}
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO plan_inputs VALUES(?,?) ON CONFLICT(id) DO NOTHING", p.Hash, input); err != nil {
			return "", err
		}
		var stored []byte
		if err = tx.QueryRowContext(ctx, "SELECT canonical FROM plan_inputs WHERE id=?", p.Hash).Scan(&stored); err != nil {
			return "", err
		}
		if !bytes.Equal(stored, input) {
			return "", ErrConflict
		}
	}
	return p.Hash, tx.Commit()
}
func loadPlan(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id PlanID) (plan.Plan, policy.Desired, error) {
	var p plan.Plan
	var d policy.Desired
	var b, raw, input []byte
	var checksum, dh string
	err := q.QueryRowContext(ctx, "SELECT p.canonical,p.content_hash,p.desired,p.desired_hash,i.canonical FROM plans p LEFT JOIN plan_inputs i ON i.id=p.id WHERE p.id=?", id).Scan(&b, &checksum, &raw, &dh, &input)
	if errors.Is(err, sql.ErrNoRows) {
		return p, d, ErrNotFound
	}
	if err != nil {
		return p, d, err
	}
	if len(b) > MaxPlanBytes || len(raw) > MaxPlanBytes || digest(b) != checksum || digest(raw) != dh || json.Unmarshal(b, &p) != nil || json.Unmarshal(raw, &d) != nil {
		return plan.Plan{}, policy.Desired{}, &IntegrityError{}
	}
	canonical, _ := p.CanonicalBytes()
	normalized, _ := d.CanonicalBytes()
	if !bytes.Equal(b, canonical) || !bytes.Equal(raw, normalized) || p.Hash != id || p.DesiredHash != dh || p.SchemaVersion != plan.SchemaVersion || p.App != string(d.Name) || p.PolicyHash != d.PolicyHash || p.PolicyVersion != d.PolicyVersion {
		return plan.Plan{}, policy.Desired{}, &IntegrityError{}
	}
	if len(input) > 0 {
		p, err = p.WithDecisionInput(input)
		if err != nil {
			return plan.Plan{}, policy.Desired{}, &IntegrityError{}
		}
	}
	return p, d, nil
}
func (s *Store) LoadPlan(ctx context.Context, id PlanID) (plan.Plan, policy.Desired, error) {
	return loadPlan(ctx, s.db, id)
}

func migrateLegacyTransitions(ctx context.Context, tx *sql.Tx) error {
	for from, tos := range ops.Transitions() {
		if err := insertLegacyTransitions(ctx, tx, from, tos); err != nil {
			return err
		}
	}
	return nil
}
func insertLegacyTransitions(ctx context.Context, tx *sql.Tx, from ops.State, tos []ops.State) error {
	for _, to := range tos {
		if _, err := tx.ExecContext(ctx, "INSERT INTO transitions VALUES(?,?)", from, to); err != nil {
			return err
		}
	}
	return nil
}
func migrateOperationTransitions(ctx context.Context, tx *sql.Tx) error {
	for _, kind := range []ops.Kind{ops.CDN, ops.Deploy, ops.SecretSet, ops.NativeMaterialSet, ops.ArchiveMaintenanceApply, ops.ArchiveMaintenanceResolve, ops.Reconcile, ops.Resolve, ops.RestoreTest, ops.CredentialActivation, ops.DataInitApply, ops.NativeCapture, ops.NativeRestoreTest, ops.NativePrepare, ops.NativePrepareAbandon, ops.NativeRecoverySet, ops.NativeBackupActivate, ops.NativeBackupResolve, ops.ModulePublishApply, ops.ModulePublishResolve, ops.NativeLiveRestore, ops.NativeLiveRestoreResolve, ops.NativeRetire, ops.NativeRetireResolve, ops.SQLitePrepare, ops.SQLitePrepareAbandon, ops.SQLiteRetire, ops.SQLiteRetireResolve, ops.SQLiteMigrate, ops.SQLiteChangeResolve} {
		if err := migrateKindTransitions(ctx, tx, kind); err != nil {
			return err
		}
	}
	return nil
}
func migrateKindTransitions(ctx context.Context, tx *sql.Tx, kind ops.Kind) error {
	for from, tos := range ops.TransitionsFor(kind) {
		if err := insertKindTransitions(ctx, tx, kind, from, tos); err != nil {
			return err
		}
	}
	return nil
}
func insertKindTransitions(ctx context.Context, tx *sql.Tx, kind ops.Kind, from ops.State, tos []ops.State) error {
	for _, to := range tos {
		if _, err := tx.ExecContext(ctx, "INSERT INTO transitions VALUES(?,?,?) ON CONFLICT DO NOTHING", kind, from, to); err != nil {
			return err
		}
	}
	return nil
}
