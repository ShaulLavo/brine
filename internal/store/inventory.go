package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/target"
)

// InventoryState reads ownership, history and retirement in one transaction.
// A retained release is not a head, and a retirement intent is not a receipt.
// Any unfinished mutation of an app hides its committed head.
func (s *Store) InventoryState(ctx context.Context) (target.ControlInventory, error) {
	return s.inventoryState(ctx, "", "")
}

// OperationInventoryState reads the same facts as accepted operation id, which
// runs planID. Only that operation's own family stops hiding the committed head
// it was planned against; foreign and global unfinished mutations still do.
func (s *Store) OperationInventoryState(ctx context.Context, id, planID string) (target.ControlInventory, error) {
	if id == "" || planID == "" {
		return target.ControlInventory{}, ErrConflict
	}
	return s.inventoryState(ctx, id, planID)
}

func (s *Store) inventoryState(ctx context.Context, observer, observedPlan string) (target.ControlInventory, error) {
	result := target.ControlInventory{Apps: []target.ControlApp{}}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	own, err := observingFamily(ctx, tx, observer, observedPlan)
	if err != nil {
		return result, err
	}
	if err := readControlInventoryTarget(ctx, tx, &result); err != nil {
		return result, err
	}
	udp, err := readUDPState(ctx, tx)
	if err != nil {
		return result, err
	}
	reserveUDPInventory(udp, &result)
	apps, err := readControlApps(ctx, tx)
	if err != nil {
		return result, err
	}
	if err := markPendingRemovals(ctx, tx, apps, own); err != nil {
		return result, err
	}
	if err := reserveCommittedPorts(ctx, tx, &result, apps, own); err != nil {
		return result, err
	}
	for _, app := range apps {
		if err := retainedUDPInventory(ctx, tx, &app); err != nil {
			return result, err
		}
		result.Apps = append(result.Apps, app)
	}
	sort.Slice(result.Apps, func(i, j int) bool { return result.Apps[i].Name < result.Apps[j].Name })
	return result, tx.Commit()
}

func readControlInventoryTarget(ctx context.Context, tx *sql.Tx, inventory *target.ControlInventory) error {
	var id, key sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT id,host_key_fingerprint,generation FROM target WHERE singleton=1").Scan(&id, &key, &inventory.Generation)
	if err != nil {
		return err
	}
	if id.Valid != key.Valid {
		return &IntegrityError{}
	}
	if id.Valid {
		inventory.Target = &target.Identity{ID: id.String, HostKeyFingerprint: key.String}
	}
	return nil
}

type controlAppRow struct {
	name, releaseID, retirement, archive string
	retired, hasReleases, liveUDP        bool
}

func readControlApps(ctx context.Context, tx *sql.Tx) (map[string]target.ControlApp, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.name,COALESCE(a.current_release_id,''),COALESCE(a.retiring_operation_id,''),
        COALESCE(a.archive_id,''),a.retired_at IS NOT NULL,EXISTS (SELECT 1 FROM releases r WHERE r.app_id=a.id),
        EXISTS (SELECT 1 FROM udp_reservations u WHERE u.incarnation=a.id AND u.state<>'released') FROM apps a
        WHERE a.current_release_id IS NOT NULL OR EXISTS (SELECT 1 FROM releases r WHERE r.app_id=a.id)
           OR EXISTS (SELECT 1 FROM udp_reservations u WHERE u.incarnation=a.id) ORDER BY a.rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var records []controlAppRow
	for rows.Next() {
		var row controlAppRow
		if err := rows.Scan(&row.name, &row.releaseID, &row.retirement, &row.archive, &row.retired, &row.hasReleases, &row.liveUDP); err != nil {
			return nil, err
		}
		records = append(records, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	apps := map[string]target.ControlApp{}
	for _, row := range records {
		app, err := projectControlApp(ctx, tx, apps[row.name], row)
		if err != nil {
			return nil, err
		}
		apps[row.name] = app
	}
	return apps, nil
}

func projectControlApp(ctx context.Context, tx *sql.Tx, app target.ControlApp, row controlAppRow) (target.ControlApp, error) {
	app.Name = row.name
	app.NeverReleased = row.releaseID == "" && !row.hasReleases
	if !row.retired {
		app.Status = target.Unknown
		if row.releaseID != "" {
			app.Status = target.KnownStatus
		} else if !row.hasReleases && !row.liveUDP {
			app.Status = target.Absent
		}
		return app, nil
	}
	if row.retirement == "" {
		return app, &IntegrityError{}
	}
	settled, err := recordedAppRetirement(ctx, tx, row)
	if err != nil {
		return app, err
	}
	app.Status = target.Unknown
	if settled {
		app.Status = target.Absent
	}
	if row.releaseID != "" {
		r, err := readRelease(ctx, tx, row.name, row.releaseID)
		if err != nil {
			return app, err
		}
		app.RetiredPorts = append(app.RetiredPorts, r.HostPort)
	}
	return app, nil
}

func recordedAppRetirement(ctx context.Context, tx *sql.Tx, row controlAppRow) (bool, error) {
	var kind ops.Kind
	var state ops.State
	var planID string
	err := tx.QueryRowContext(ctx, `SELECT kind,state,COALESCE(plan_id,'') FROM operations WHERE id=? AND app=?`,
		row.retirement, row.name).Scan(&kind, &state, &planID)
	if err != nil {
		return false, err
	}
	if row.archive != "" {
		return (kind == ops.SQLiteRetire || kind == ops.SQLiteRetireResolve) && state == ops.Succeeded, nil
	}
	if kind != ops.Deploy && kind != ops.Resolve || planID == "" {
		return false, &IntegrityError{}
	}
	return removalSettled(ctx, tx, row.retirement, row.name, planID)
}

func markPendingRemovals(ctx context.Context, tx *sql.Tx, apps map[string]target.ControlApp, own map[string]bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT o.id,o.app,o.plan_id FROM operations o JOIN plans p ON p.id=o.plan_id WHERE json_extract(CAST(p.canonical AS TEXT),'$.lifecycle')='remove_app' AND json_extract(CAST(p.canonical AS TEXT),'$.kind')='update' AND o.state NOT IN ('succeeded','failed','rolled_back')`)
	if err != nil {
		return err
	}
	type pending struct{ id, app, plan string }
	pendingOps := []pending{}
	for rows.Next() {
		var op pending
		if err = rows.Scan(&op.id, &op.app, &op.plan); err != nil {
			return errors.Join(err, rows.Close())
		}
		pendingOps = append(pendingOps, op)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, op := range pendingOps {
		if own[op.id] {
			continue
		}
		settled, err := removalSettled(ctx, tx, op.id, op.app, op.plan)
		if err != nil {
			return err
		}
		if !settled {
			app := apps[op.app]
			app.Name, app.Status = op.app, target.Unknown
			apps[op.app] = app
		}
	}
	return nil
}

// observingFamily proves the live accepted deploy or resolution chain of one stored
// plan for its own app. An empty observer is the ordinary, unbound read.
func observingFamily(ctx context.Context, tx *sql.Tx, id, planID string) (map[string]bool, error) {
	own := map[string]bool{}
	if id == "" {
		return own, nil
	}
	var state ops.State
	if err := tx.QueryRowContext(ctx, "SELECT state FROM operations WHERE id=?", id).Scan(&state); err != nil {
		return nil, err
	}
	if state.IsTerminal() || !ops.ValidState(state) {
		return nil, ErrConflict
	}
	p, _, err := loadPlan(ctx, tx, planID)
	if err != nil {
		return nil, err
	}
	family, err := udpFamily(ctx, tx, id, planID)
	if err != nil {
		return nil, err
	}
	for _, member := range family {
		var app string
		if err = tx.QueryRowContext(ctx, "SELECT app FROM operations WHERE id=?", member).Scan(&app); err != nil {
			return nil, err
		}
		if p.App == "" || app != p.App {
			return nil, ErrConflict
		}
		own[member] = true
	}
	return own, nil
}

func removalSettled(ctx context.Context, tx *sql.Tx, id, app, planID string) (bool, error) {
	var settled bool
	err := tx.QueryRowContext(ctx, `WITH RECURSIVE family(id,state,depth) AS (
 SELECT id,state,0 FROM operations WHERE id=? AND app=? AND plan_id=? AND kind IN ('deploy','resolve')
 UNION ALL
 SELECT o.id,o.state,f.depth+1 FROM operations o JOIN family f ON o.recovery_of=f.id
 WHERE f.depth<64 AND o.app=? AND o.plan_id=? AND o.kind='resolve'
 ) SELECT EXISTS(SELECT 1 FROM family f WHERE f.state='succeeded'
 AND EXISTS(SELECT 1 FROM events e WHERE e.operation_id=f.id AND e.kind='state' AND e.state='succeeded'))`, id, app, planID, app, planID).Scan(&settled)
	return settled, err
}
