package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/target"
)

func normalizeRelease(r Release) (Release, []byte, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return r, nil, ErrInvalid
	}
	if json.Unmarshal(b, &r) != nil {
		return r, nil, ErrInvalid
	}
	slices.SortFunc(r.Units, func(a, b target.Unit) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(r.Secrets, func(a, b plan.SecretBinding) int { return strings.Compare(a.Environment, b.Environment) })
	b, err = json.Marshal(r)
	if err != nil || len(b) > MaxPlanBytes {
		return r, nil, ErrInvalid
	}
	return r, b, nil
}
func verifyRelease(app string, r Release, p plan.Plan, d policy.Desired) error {
	if r.ID == "" || len(r.ID) > 256 || app != p.App || string(d.Name) != app || r.PlanID != p.Hash || !reflect.DeepEqual(r.Image, p.Image) || r.HostPort != p.HostPort || r.Units == nil || len(r.Units) == 0 || r.Secrets == nil || r.CaddyFile.Name != app+".caddy" || !digestPattern.MatchString(r.CaddyFile.Hash) {
		return ErrInvalid
	}
	if p.Lifecycle == plan.ReviseReplica && (p.ReplicaPrevious == nil || !reflect.DeepEqual(r.Units, p.ReplicaPrevious.Units) || r.CaddyFile != p.ReplicaPrevious.CaddyFile || r.CaddyGeneration != p.ReplicaPrevious.CaddyGeneration) {
		return ErrInvalid
	}
	secrets := slices.Clone(p.Secrets)
	slices.SortFunc(secrets, func(a, b plan.SecretBinding) int { return strings.Compare(a.Environment, b.Environment) })
	if !reflect.DeepEqual(r.Secrets, secrets) {
		return ErrInvalid
	}
	found := false
	for i, u := range r.Units {
		if u.Name == app+".container" {
			found = true
		}
		if u.Name == "" || !digestPattern.MatchString(u.Hash) || (i > 0 && r.Units[i-1].Name == u.Name) {
			return ErrInvalid
		}
	}
	if !found {
		return ErrInvalid
	}
	return nil
}
func readRelease(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, app, id string) (Release, error) {
	var r Release
	var raw []byte
	var sum, planID string
	err := q.QueryRowContext(ctx, "SELECT r.content,r.content_hash,r.plan_id FROM releases r JOIN apps a ON a.id=r.app_id WHERE a.name=? AND r.id=?", app, id).Scan(&raw, &sum, &planID)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if len(raw) > MaxPlanBytes || digest(raw) != sum || json.Unmarshal(raw, &r) != nil || r.ID != id || r.PlanID != planID {
		return Release{}, &IntegrityError{}
	}
	canonical, encoded, err := normalizeRelease(r)
	if err != nil || !bytes.Equal(raw, encoded) {
		return Release{}, &IntegrityError{}
	}
	p, d, err := loadPlan(ctx, q, r.PlanID)
	if err != nil {
		return Release{}, err
	}
	if verifyRelease(app, canonical, p, d) != nil {
		return Release{}, &IntegrityError{}
	}
	return canonical, nil
}
func (s *Store) CurrentRelease(ctx context.Context, app string) (Release, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Release{}, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, "SELECT current_release_id FROM apps WHERE name=? AND retired_at IS NULL AND current_release_id IS NOT NULL", app).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Release{}, ErrNotFound
	}
	if err != nil {
		return Release{}, err
	}
	r, err := readRelease(ctx, tx, app, id)
	if err != nil {
		return Release{}, err
	}
	return r, tx.Commit()
}
func (s *Store) PreviousRelease(ctx context.Context, app string) (Release, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Release{}, err
	}
	defer tx.Rollback()
	var id sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT r.previous_id FROM apps a JOIN releases r ON r.id=a.current_release_id WHERE a.name=? AND a.retired_at IS NULL", app).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !id.Valid {
		return Release{}, ErrNotFound
	}
	if err != nil {
		return Release{}, err
	}
	r, err := readRelease(ctx, tx, app, id.String)
	if err != nil {
		return Release{}, err
	}
	return r, tx.Commit()
}

// CommitRelease records an already health-checked release, not a health claim.
// Callers hold the host lock through external commit and this local transaction.
// Replaying an identical release is a no-op and never rotates the previous head.
func (s *Store) CommitRelease(ctx context.Context, app string, r Release) error {
	r, raw, err := normalizeRelease(r)
	if err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return commitReleaseTx(ctx, tx, app, r, raw)
	})
}

func commitReleaseTx(ctx context.Context, tx *sql.Tx, app string, release Release, raw []byte) error {
	p, d, err := loadPlan(ctx, tx, release.PlanID)
	if err != nil {
		return err
	}
	if err := plan.ValidateUDPExecution(p, d); err != nil {
		return err
	}
	if err := verifyRelease(app, release, p, d); err != nil {
		return err
	}
	var previous []byte
	err = tx.QueryRowContext(ctx, `SELECT r.content FROM releases r JOIN apps a ON a.id=r.app_id
        WHERE r.id=? AND a.name=?`, release.ID, app).Scan(&previous)
	if err == nil {
		if !bytes.Equal(previous, raw) {
			return ErrConflict
		}
		return verifyUDPCommit(ctx, tx, release.ID, p, true)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	incarnation, err := releaseOperationScope(ctx, tx, release, p)
	if err != nil {
		return err
	}
	if err := verifyUDPCommit(ctx, tx, release.ID, p, false); err != nil {
		return err
	}
	if p.UDP != nil {
		if err := settleUDP(ctx, tx, release.ID, p); err != nil {
			return err
		}
	}
	return persistRelease(ctx, tx, incarnation, release, raw)
}

func releaseOperationScope(ctx context.Context, tx *sql.Tx, release Release, p plan.Plan) (data.AppIncarnationID, error) {
	op, err := scanOperation(tx.QueryRowContext(ctx, `SELECT id,COALESCE(plan_id,''),requester,idempotency_key,state,created_at,updated_at,kind,app,secret_ref,recovery_of FROM operations WHERE id=?`, release.ID))
	if err != nil {
		return "", err
	}
	if op.Kind != ops.Deploy && op.Kind != ops.Resolve || op.State != ops.Committing || op.App != p.App || op.PlanID != p.Hash {
		return "", ErrConflict
	}
	id, err := ensureActiveApp(ctx, tx, p.App, data.AppIncarnationID(p.ResolvedIncarnation()))
	if err != nil {
		return "", err
	}
	bound, err := tx.ExecContext(ctx, "UPDATE operations SET app_id=? WHERE id=? AND (app_id IS NULL OR app_id=?)", id, op.ID, id)
	if err != nil {
		return "", err
	}
	n, err := bound.RowsAffected()
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", ErrConflict
	}
	return id, nil
}

func persistRelease(ctx context.Context, tx *sql.Tx, incarnation data.AppIncarnationID, r Release, raw []byte) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO releases(id,app_id,plan_id,operation_id,previous_id,content,content_hash,committed_at)
        VALUES(?,?,?,?,(SELECT current_release_id FROM apps WHERE id=?),?,?,?)`,
		r.ID, incarnation, r.PlanID, r.ID, incarnation, raw, digest(raw), timestamp()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE apps SET current_release_id=?,writer_start_operation_id=NULL WHERE id=?",
		r.ID, incarnation); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE target SET generation=generation+1 WHERE singleton=1")
	return err
}

func (s *Store) LoadBrineState(ctx context.Context, identity target.Identity, generation uint64) (plan.BrineState, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return plan.BrineState{Target: identity, Generation: generation, Releases: []plan.CurrentRelease{}}, err
	}
	defer func() { _ = tx.Rollback() }()
	state, err := loadBrineStateTx(ctx, tx, identity, generation)
	if err != nil {
		return state, err
	}
	return state, tx.Commit()
}

func loadBrineStateTx(ctx context.Context, tx *sql.Tx, identity target.Identity, generation uint64) (plan.BrineState, error) {
	result := plan.BrineState{Target: identity, Generation: generation, Releases: []plan.CurrentRelease{}}
	rows, err := tx.QueryContext(ctx, "SELECT name,current_release_id FROM apps WHERE retired_at IS NULL AND current_release_id IS NOT NULL ORDER BY name")
	if err != nil {
		return result, err
	}
	type head struct{ app, id string }
	heads := []head{}
	for rows.Next() {
		var h head
		if err = rows.Scan(&h.app, &h.id); err != nil {
			_ = rows.Close()
			return result, err
		}
		heads = append(heads, h)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return result, err
	}
	rows, err = tx.QueryContext(ctx, "SELECT a.name,a.id FROM apps a WHERE a.retired_at IS NULL AND EXISTS (SELECT 1 FROM databases WHERE app_id=a.id) ORDER BY a.name")
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var incarnation plan.DataIncarnation
		if err = rows.Scan(&incarnation.App, &incarnation.ID); err != nil {
			return result, errors.Join(err, rows.Close())
		}
		if incarnation.App == "" || !data.ValidID(incarnation.ID) {
			return result, errors.Join(&IntegrityError{}, rows.Close())
		}
		result.DataIncarnations = append(result.DataIncarnations, incarnation)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return result, err
	}
	result.UDP, err = readUDPState(ctx, tx)
	if err != nil {
		return result, err
	}
	for _, h := range heads {
		r, err := readRelease(ctx, tx, h.app, h.id)
		if err != nil {
			return result, err
		}
		p, d, err := loadPlan(ctx, tx, r.PlanID)
		if err != nil {
			return result, err
		}
		if p.Target != identity {
			return result, &IntegrityError{}
		}
		result.Releases = append(result.Releases, plan.CurrentRelease{App: h.app, ID: r.ID, PlanID: r.PlanID, Desired: d, Image: r.Image, HostPort: r.HostPort, Secrets: r.Secrets, Units: r.Units, CaddyFile: r.CaddyFile, CaddyGeneration: r.CaddyGeneration, UDP: releaseUDP(p)})
	}
	return result, nil
}

// ReleaseByID reads immutable history scoped to one app, never another app's ID.
func (s *Store) ReleaseByID(ctx context.Context, app, id string) (Release, error) {
	return readRelease(ctx, s.db, app, id)
}

// Generation advances for committed releases, removals and archive retirements.
// Replaying a commit does not advance it; plans and queued jobs do not affect it.
func (s *Store) Generation(ctx context.Context) (uint64, error) {
	var n uint64
	err := s.db.QueryRowContext(ctx, "SELECT generation FROM target WHERE singleton=1").Scan(&n)
	return n, err
}

func releaseUDP(p plan.Plan) *plan.UDPAllocation {
	if p.UDP == nil {
		return nil
	}
	return p.UDP.Next
}
