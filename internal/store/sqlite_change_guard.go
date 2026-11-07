package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

// SQLiteChangeCheck names the genuine executing task and original attempt.
// Physical implementations recheck held handles only, without Store reentry.
type SQLiteChangeCheck struct {
	OperationID        string
	AttemptOperationID string
	PlanID             string
	Stage              sqliteswap.Stage
}

type SQLiteChangeDurability string

const (
	SQLiteChangeUnsynced SQLiteChangeDurability = "unsynced"
	SQLiteChangeSynced   SQLiteChangeDurability = "synced"
)

type SQLiteChangePrefixObservation struct {
	EpochID  data.ReplicaEpochID
	Endpoint string
	Bucket   string
	Prefix   string
	AccessID string
	Probe    restore.RemoteProbe
}

type SQLiteChangeObservation struct {
	NewPrefix          *SQLiteChangePrefixObservation
	Check              SQLiteChangeCheck
	ObservedAt         time.Time
	Stopped            sqliteprep.StoppedBundle
	Source             sqliteswap.BundleSeal
	Candidate          *sqliteswap.CandidateSeal
	Layout             sqliteswap.Layout
	Locations          sqliteswap.LayoutObservation
	Host               sqliteprep.Observation
	Durability         SQLiteChangeDurability
	ConstructionAbsent bool
	UnitSHA256         string
	CandidateSchema    data.SQLiteSchemaObservation
}

// SQLiteChangeSource retains pinned no-follow source/parent handles. Recheck
// must continue to observe the original at preserved after a move. It never
// follows a path to a replacement inode and must fail after its handles close.
type SQLiteChangeSource interface {
	SQLiteSourceHold() *SQLiteSourceHold
	RecheckSQLiteChange(context.Context, SQLiteChangeCheck) (SQLiteChangeObservation, error)
	Close() error
}

type SQLiteChangeGuard struct {
	mu        sync.Mutex
	store     *Store
	guard     *SQLiteMutationGuard
	hold      *SQLiteSourceHold
	source    SQLiteChangeSource
	operation string
	attempt   string
	planID    string
	policy    policy.Policy
	target    string
	closed    atomic.Bool
}

// BindSQLiteChangeSource does not claim anything. The supplied child must be
// the live lifetime hold of this exact Store-minted host guard.
func (s *Store) BindSQLiteChangeSource(ctx context.Context, operation string, guard *SQLiteMutationGuard, source SQLiteChangeSource, pol policy.Policy, target string) (*SQLiteChangeGuard, error) {
	if !guard.live(s, guardDatabase(guard)) || guard.removal != nil || source == nil {
		return nil, ErrConflict
	}
	hold := source.SQLiteSourceHold()
	if !hold.live(s, guard.database) || hold.guard != guard {
		return nil, ErrConflict
	}
	op, in, err := readSQLiteChangeOperation(ctx, s.db, operation)
	if err != nil || op.State != "preflight" {
		return nil, errors.Join(ErrConflict, err)
	}
	m, err := readSQLiteChangePlan(ctx, s.db, in.PlanID)
	if err != nil || m.Facts.DatabaseID != guard.database || m.Facts.BindingID != guard.binding {
		return nil, errors.Join(ErrConflict, err)
	}
	if validateSQLiteChangePolicy(pol, m) != nil || target != m.Facts.TargetSHA256 {
		return nil, ErrConflict
	}
	attempt := operation
	if in.OriginalOperationID != "" {
		attempt = in.OriginalOperationID
	}
	return &SQLiteChangeGuard{store: s, guard: guard, hold: hold, source: source, operation: operation, attempt: attempt, planID: in.PlanID, policy: pol, target: target}, nil
}
func guardDatabase(g *SQLiteMutationGuard) data.DatabaseID {
	if g == nil {
		return ""
	}
	return g.database
}
func (g *SQLiteChangeGuard) live(s *Store) bool {
	return g != nil && !g.closed.Load() && g.guard != nil && g.hold != nil && g.store == s && g.guard.live(s, g.guard.database) && g.hold.live(s, g.guard.database) && g.hold.guard == g.guard
}
func (g *SQLiteChangeGuard) check(ctx context.Context, stage sqliteswap.Stage) (SQLiteChangeObservation, error) {
	if g == nil {
		return SQLiteChangeObservation{}, ErrConflict
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.live(g.store) {
		return SQLiteChangeObservation{}, ErrConflict
	}
	check := SQLiteChangeCheck{OperationID: g.operation, AttemptOperationID: g.attempt, PlanID: g.planID, Stage: stage}
	observed, err := g.source.RecheckSQLiteChange(ctx, check)
	if err != nil || observed.Check != check || observed.Source.Validate() != nil || observed.Stopped.Validate() != nil || observed.Layout.OperationID != g.attempt || observed.Layout.DatabaseID != g.guard.database || observed.Layout.Source != observed.Source || observed.Layout.Validate() != nil || !observed.Host.Owned || !observed.Host.JobsAbsent || !observed.Host.WritersStopped || observed.Host.Replica != sqliteprep.Stopped || !g.live(g.store) {
		return observed, errors.Join(ErrConflict, err)
	}
	now := sqliteNow()
	if observed.ObservedAt.IsZero() || observed.ObservedAt.Location() != time.UTC || observed.ObservedAt.After(now) || now.Sub(observed.ObservedAt) > time.Minute || sqliteswap.Classify(observed.Layout, observed.Locations) == sqliteswap.Conflict {
		return observed, ErrConflict
	}
	if !sameChangeCandidate(observed.Candidate, observed.Layout.Candidate) || !changeSourceMatches(observed.Source, observed.Stopped) {
		return observed, ErrConflict
	}
	return observed, nil
}
func changeSourceMatches(s sqliteswap.BundleSeal, b sqliteprep.StoppedBundle) bool {
	if s.Directory != b.Location {
		return false
	}
	return changeMemberMatches(s.DB, b.DB) && changeMemberMatches(s.WAL, b.WAL) && changeMemberMatches(s.SHM, b.SHM) && changeMemberMatches(s.Journal, b.Journal)
}
func changeMemberMatches(s sqliteswap.MemberSeal, m sqliteprep.Member) bool {
	if m.Presence == sqliteprep.Absent {
		return s == (sqliteswap.MemberSeal{Kind: sqliteswap.Absent})
	}
	return s.Kind == sqliteswap.Regular && s.Device == m.Device && s.Inode == m.Inode && s.UID == m.UID && s.GID == m.GID && s.Mode == m.Mode && s.Links == m.Links && s.Size == m.Size && s.MtimeNS == m.MtimeNS
}
func (g *SQLiteChangeGuard) commit(ctx context.Context, tx *sql.Tx, stage sqliteswap.Stage, expected SQLiteChangeObservation) error {
	observed, err := g.check(ctx, stage)
	if err != nil {
		return err
	}
	before, after := changeProof(expected, stage), changeProof(observed, stage)
	after.ObservedAt = before.ObservedAt
	after.Schema.ObservedAt = before.Schema.ObservedAt
	if !sqliteSameJSON(before, after) || !expected.Stopped.Matches(observed.Stopped) {
		return ErrConflict
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.guard.commitMu.Lock()
	defer g.guard.commitMu.Unlock()
	if !g.live(g.store) {
		return ErrConflict
	}
	return tx.Commit()
}
func (g *SQLiteChangeGuard) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.closed.Load() {
		g.mu.Unlock()
		return nil
	}
	g.closed.Store(true)
	g.mu.Unlock()
	return g.source.Close()
}

func validateSQLiteChangePolicy(p policy.Policy, m sqliteswap.Manifest) error {
	if p.Hash() != "sha256:"+m.Facts.PolicySHA256 {
		return ErrConflict
	}
	raw, err := p.CanonicalBytes()
	if err != nil || "sha256:"+sqliteHash(raw) != p.Hash() {
		return ErrConflict
	}
	bounds, ok := p.SQLiteChangeBounds()
	if !ok || bounds != m.Bounds {
		return &sqliteswap.Refusal{Code: "migration_bounds_required"}
	}
	return nil
}

func sameChangeCandidate(a, b *sqliteswap.CandidateSeal) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
