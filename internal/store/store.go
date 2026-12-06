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

// SchemaVersion is the control schema this build reads and writes.
const SchemaVersion = 38

// schemaVersion is what the store's checks compare against: the baseline plus
// every migration. Tests that add the probe migration raise it with the step.
var schemaVersion = baselineVersion + len(migrations)

var ErrNotFound = errors.New("control record not found")
var ErrConflict = errors.New("conflicting control record")
var ErrInvalid = errors.New("invalid control record")

// Restore-point selection conflicts carry a specific cause joined with
// ErrConflict so callers can tell selector errors apart from unreadiness.
var (
	ErrDatabaseAmbiguous = errors.New("restore database selector is ambiguous")
	ErrPointOutOfScope   = errors.New("restore point is outside the requested scope")
	ErrPointNotReady     = errors.New("restore point is not ready")
)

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
	removalClock func() time.Time
	db           *sql.DB
	dir          string
	readOnly     bool
	cleanup      func() error
}

func (s *Store) Close() error {
	err := s.db.Close()
	if s.cleanup != nil {
		err = errors.Join(err, s.cleanup())
	}
	return err
}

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
	input := p.DecisionInput()
	if len(input) > plan.MaxDecisionInputBytes || len(input) > 0 && digest(input) != p.Hash {
		return "", &IntegrityError{}
	}
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		return writeReleasePlan(ctx, tx, p, b, desired, input)
	})
	if err != nil {
		return "", err
	}
	return p.Hash, nil
}

func writeReleasePlan(ctx context.Context, tx *sql.Tx, p plan.Plan, body, desired, input []byte) error {
	if err := bindControlTarget(ctx, tx, p.Target.ID, p.Target.HostKeyFingerprint); err != nil {
		return err
	}
	checksum := digest(body)
	_, err := tx.ExecContext(ctx, `INSERT INTO plans
        (id,app,app_id,kind,canonical,content_hash,desired,desired_hash,decision_input)
        VALUES(?,?,(SELECT id FROM apps WHERE name=? AND retired_at IS NULL),?,?,?,?,?,?)
        ON CONFLICT(id) DO NOTHING`, p.Hash, p.App, p.App, p.Kind, body, checksum, desired, p.DesiredHash, input)
	if err != nil {
		return err
	}
	var oldBody, oldDesired, oldInput []byte
	var oldHash, oldDesiredHash, app string
	var kind plan.Kind
	err = tx.QueryRowContext(ctx, `SELECT app,kind,canonical,content_hash,desired,desired_hash,decision_input
        FROM plans WHERE id=?`, p.Hash).Scan(&app, &kind, &oldBody, &oldHash, &oldDesired, &oldDesiredHash, &oldInput)
	if err != nil {
		return err
	}
	if app != p.App || kind != p.Kind || oldHash != checksum || oldDesiredHash != p.DesiredHash || !bytes.Equal(oldBody, body) || !bytes.Equal(oldDesired, desired) || !bytes.Equal(oldInput, input) {
		return ErrConflict
	}
	return nil
}

func bindControlTarget(ctx context.Context, tx *sql.Tx, id, hostKey string) error {
	if id == "" || hostKey == "" {
		return ErrInvalid
	}
	var existingID, existingKey sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT id,host_key_fingerprint FROM target WHERE singleton=1").Scan(&existingID, &existingKey)
	if err != nil {
		return err
	}
	if !existingID.Valid && !existingKey.Valid {
		_, err = tx.ExecContext(ctx, "UPDATE target SET id=?,host_key_fingerprint=? WHERE singleton=1", id, hostKey)
		return err
	}
	if !existingID.Valid || !existingKey.Valid || existingID.String != id || existingKey.String != hostKey {
		return ErrConflict
	}
	return nil
}

func loadPlan(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id PlanID) (plan.Plan, policy.Desired, error) {
	var p plan.Plan
	var d policy.Desired
	var b, raw, input []byte
	var checksum, dh, app string
	var kind plan.Kind
	err := q.QueryRowContext(ctx, `SELECT app,kind,canonical,content_hash,desired,desired_hash,decision_input
        FROM plans WHERE id=? AND desired IS NOT NULL`, id).Scan(&app, &kind, &b, &checksum, &raw, &dh, &input)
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
	if app != p.App || kind != p.Kind || !bytes.Equal(b, canonical) || !bytes.Equal(raw, normalized) || p.Hash != id || p.DesiredHash != dh || p.SchemaVersion != plan.SchemaVersion || p.App != string(d.Name) || p.PolicyHash != d.PolicyHash || p.PolicyVersion != d.PolicyVersion {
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
