package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
)

type DropAttempt struct {
	IsUpload                                            bool
	OperationID, AttemptOperationID, RecoveryOf, PlanID string
	ResourceClass                                       drop.ResourceClass
	Admitted                                            bool
	MutationVersion                                     uint64
	MutationIncarnation                                 drop.IncarnationID
}

func readDropAttempt(ctx context.Context, q dataQuerier, id string) (DropAttempt, error) {
	var a DropAttempt
	err := q.QueryRowContext(ctx, "SELECT operation_id,attempt_operation_id,recovery_of,plan_id,resource_class,admitted,COALESCE(mutation_version,0),COALESCE(mutation_incarnation,''),is_upload FROM drop_attempts WHERE operation_id=?", id).Scan(&a.OperationID, &a.AttemptOperationID, &a.RecoveryOf, &a.PlanID, &a.ResourceClass, &a.Admitted, &a.MutationVersion, &a.MutationIncarnation, &a.IsUpload)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *Store) ReadDropAttempt(ctx context.Context, id string) (DropAttempt, error) {
	return readDropAttempt(ctx, s.db, id)
}

// AdmitDropPlan performs initial freshness checks once. A resolver rejoins the
// persisted admitted family instead of obtaining fresh authority from an old plan.
func (s *Store) AdmitDropPlan(ctx context.Context, operation string, a DropAdmission) (DropAttempt, error) {
	if !a.valid() {
		return DropAttempt{}, ErrInvalid
	}
	return dropWrite(ctx, s, func(tx *sql.Tx) (DropAttempt, error) { return admitDropPlan(ctx, tx, operation, a) })
}

func admitDropPlan(ctx context.Context, tx *sql.Tx, operation string, a DropAdmission) (DropAttempt, error) {
	op, err := dropOperation(ctx, tx, operation)
	if err != nil {
		return DropAttempt{}, err
	}
	if (op.Kind != ops.DropApply && op.Kind != ops.DropResolve) || op.State != ops.Preflight || op.Requester != a.Requester {
		return DropAttempt{}, ErrConflict
	}
	attempt, err := readDropAttempt(ctx, tx, operation)
	if err != nil {
		return attempt, err
	}
	p, err := loadDropPlan(ctx, tx, op.SecretRef)
	if err != nil {
		return attempt, err
	}
	if attempt.PlanID != p.ID || attempt.ResourceClass != p.ResourceClass {
		return attempt, &IntegrityError{}
	}
	if attempt.Admitted {
		return attempt, nil
	}
	if op.Kind != ops.DropResolve {
		if err = admitInitialDropPlan(ctx, tx, p, a, operation); err != nil {
			return attempt, err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE drop_attempts SET admitted=1 WHERE operation_id=?", operation); err != nil {
		return attempt, err
	}
	attempt.Admitted = true
	return attempt, nil
}

func admitInitialDropPlan(ctx context.Context, tx *sql.Tx, p drop.Plan, a DropAdmission, operation string) error {
	if err := dropPlanAdmission(p, a); err != nil {
		return err
	}
	if p.Action == drop.GatewayEnable {
		return nil
	}
	if p.Action != drop.Delete && p.Action != drop.TTLDispose && p.Action != drop.ReapUpload {
		if err := enabledDropGateway(ctx, tx, p.GatewayRevision); err != nil {
			return err
		}
	}
	if p.Action == drop.GatewayDisable {
		return nil
	}
	if p.Action == drop.ReapUpload {
		upload := string(p.Payload.ReapUpload.UploadID)
		if err := dropOwner(ctx, tx, upload, p.Requester); err != nil {
			return err
		}
		if err := admitDropReap(ctx, tx, upload, a.Now.UnixNano()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO drop_reaps VALUES(?,?)", upload, operation)
		return err
	}
	d, err := readDropIncarnation(ctx, tx, p.Incarnation)
	if err != nil {
		return err
	}
	if d.Name != p.Name || d.StateVersion != p.StateVersion {
		return ErrConflict
	}
	if err = dropOwner(ctx, tx, d.UploadID, p.Requester); err != nil {
		return err
	}
	if err = dropIncarnationAvailable(ctx, tx, p.Incarnation, operation); err != nil {
		return err
	}
	if p.Action == drop.Create {
		// A metadata row is not preparation authority. Join the successful task,
		// protected seal, exact plan and sole consumer in this transaction.
		return claimPreparedDrop(ctx, tx, p, operation)
	}
	if p.Origin == drop.Browser && d.Visibility == drop.Public {
		return ErrConflict
	}
	if p.Action == drop.Delete && d.Lifetime.State == drop.Live {
		return nil
	}
	if p.Action == drop.TTLDispose {
		_, err = d.Lifetime.BeginTTLDisposal(func() time.Time { return a.Now })
		return err
	}
	if !d.Lifetime.Admitted(func() time.Time { return a.Now }) {
		return ErrConflict
	}
	return nil
}

// An admitted family owns the incarnation until one of its tasks succeeds.
// A failed resolver releases execution, not the original family's obligation.
func dropIncarnationAvailable(ctx context.Context, q dataQuerier, incarnation drop.IncarnationID, operation string) error {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM drop_attempts a JOIN drop_plans p ON p.id=a.plan_id
 WHERE a.admitted=1 AND a.is_upload=0 AND a.attempt_operation_id<>?
 AND json_extract(p.canonical,'$.incarnation')=?
 AND NOT EXISTS (SELECT 1 FROM drop_attempts settled JOIN operations o ON o.id=settled.operation_id
 WHERE settled.attempt_operation_id=a.attempt_operation_id AND o.state='succeeded'))`, operation, incarnation).Scan(&pending)
	if err != nil {
		return err
	}
	if pending {
		return ErrConflict
	}
	return nil
}

func admitDropReap(ctx context.Context, tx *sql.Tx, id string, now int64) error {
	u, err := readDropUpload(ctx, tx, id)
	if err != nil {
		return err
	}
	if u.ConsumerOperationID != "" || now < u.PinUntil.UnixNano() || now < u.ExpiresAt.UnixNano() || u.State == "reaped" {
		return ErrConflict
	}
	op, err := dropOperation(ctx, tx, id)
	if err != nil {
		return err
	}
	var active int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM drop_attempts a JOIN operations o ON o.id=a.operation_id WHERE a.attempt_operation_id=? AND o.state NOT IN ('failed','recovery_required','succeeded')", id).Scan(&active); err != nil || active != 0 {
		return ErrConflict
	}
	if !op.State.IsTerminal() {
		return ErrConflict
	}
	return nil
}

func dropOwner(ctx context.Context, q dataQuerier, upload, requester string) error {
	op, err := dropOperation(ctx, q, upload)
	if err != nil {
		return err
	}
	if op.Kind != ops.DropUploadPrepare || op.Requester != requester {
		return ErrConflict
	}
	return nil
}

func matchDropPreparationPlan(ctx context.Context, q dataQuerier, p drop.Plan, u DropUpload) error {
	if u.State != "prepared" || u.Preparation == nil || u.PreparationDigest != p.Payload.Create.PreparationDigest {
		return ErrConflict
	}
	in, err := loadDropUploadInput(ctx, q, u.PlanID)
	if err != nil {
		return err
	}
	prepared := u.Preparation
	c := p.Payload.Create
	if p.Requester != in.Requester || p.TargetHash != in.TargetHash || p.PolicyHash != in.PolicyHash || p.GatewayRevision != in.GatewayRevision || c.Keep != in.Keep || c.SPA != in.SPA || c.TokenSHA256 != in.TokenSHA256 || p.Name != prepared.Name || p.Incarnation != prepared.Incarnation || p.TreeDigest != prepared.TreeDigest || p.StateVersion != 1 || !p.CreatedAt.Before(u.PinUntil) {
		return ErrConflict
	}
	return nil
}

// AppendDropStep joins the closed event to the immutable plan and attempt. It
// records intent/settlement, never manufactures host-effect evidence.
func (s *Store) AppendDropStep(ctx context.Context, operation string, p ops.DropStepPayload) error {
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		op, e := dropOperation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		a, e := readDropAttempt(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		plan, e := loadDropPlan(ctx, tx, a.PlanID)
		if e != nil {
			return false, e
		}
		if !a.Admitted || p.AttemptOperationID != a.AttemptOperationID || p.Action != plan.Action || p.Incarnation != string(plan.Incarnation) {
			return false, ErrConflict
		}
		raw, e := json.Marshal(p)
		if e != nil {
			return false, e
		}
		event := ops.Event{Kind: "drop_step", Payload: raw}
		if e = ops.ValidateOperationEvent(op, event); e != nil {
			return false, e
		}
		_, e = appendEvent(ctx, tx, operation, event)
		return true, e
	})
	return err
}

func registerDropOperation(ctx context.Context, tx *sql.Tx, id string, intent ops.Intent) error {
	// A dead task must first be explicitly reconciled to a terminal state. Only
	// then can a successor own the family's unique active resolver slot.
	if _, err := tx.ExecContext(ctx, "UPDATE drop_attempts SET active=0 WHERE active=1 AND operation_id IN (SELECT id FROM operations WHERE state IN ('failed','recovery_required','succeeded'))"); err != nil {
		return err
	}
	attempt := id
	if intent.Kind == ops.DropResolve {
		a, err := readDropAttempt(ctx, tx, intent.RecoveryOf)
		if err != nil {
			return err
		}
		attempt = a.AttemptOperationID
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO drop_attempts(operation_id,plan_id,attempt_operation_id,recovery_of,resource_class,is_resolver,active,is_upload)
 SELECT ?,id,?,?,resource_class,?,1,kind='upload' FROM drop_plans WHERE id=?`, id, attempt, intent.RecoveryOf, intent.Kind == ops.DropResolve, intent.SecretRef)
	return dropChanged(result, err)
}

func validateStoredDropEvent(ctx context.Context, tx *sql.Tx, op ops.Operation, event ops.Event) error {
	if op.State != ops.Preflight {
		return ErrConflict
	}
	var p ops.DropStepPayload
	if json.Unmarshal(event.Payload, &p) != nil {
		return ErrInvalid
	}
	a, err := readDropAttempt(ctx, tx, op.ID)
	if err != nil {
		return err
	}
	plan, err := loadDropPlan(ctx, tx, op.SecretRef)
	if err != nil {
		return err
	}
	if !a.Admitted || p.AttemptOperationID != a.AttemptOperationID || p.Action != plan.Action || p.Incarnation != string(plan.Incarnation) {
		return ErrConflict
	}
	return nil
}

func validateDropCompletion(ctx context.Context, tx *sql.Tx, op ops.Operation, outcome ops.TaskOutcome) error {
	if op.Kind == ops.DropUploadPrepare || op.Kind == ops.DropResolve && isDropUploadAttempt(ctx, tx, op.ID) {
		return validateDropPreparationCompletion(ctx, tx, op, outcome)
	}
	p, a, err := admittedDropMutation(ctx, tx, op.ID)
	if err != nil {
		return err
	}
	r, err := drop.DecodeReceipt(outcome.Receipt)
	if err != nil || r.Action != p.Action || r.PlanID != p.ID || string(r.OperationID) != op.ID || string(r.AttemptOperationID) != a.AttemptOperationID || string(r.RecoveryOf) != a.RecoveryOf || r.Name != p.Name || r.Incarnation != p.Incarnation {
		return ErrConflict
	}
	if p.Action == drop.ReapUpload {
		return validateDropReapCompletion(ctx, tx, p, a)
	}
	if p.Action == drop.Share {
		grant, err := readDropGrantResult(ctx, tx, a.AttemptOperationID)
		if err != nil || grant != r.GrantID {
			return ErrConflict
		}
	}
	// Disposal, reap, create and gateway tasks need the qualified physical-effect
	// receipts owned by U7/U8. An upload-scoped receipt cannot abandon a name.
	if p.Action != drop.Keep && p.Action != drop.Expire && p.Action != drop.Share && p.Action != drop.RevokeShare && p.Action != drop.Create && p.Action != drop.Delete && p.Action != drop.TTLDispose && p.Action != drop.ReapUpload {
		return ErrConflict
	}
	if p.Action == drop.Create {
		var proof int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM drop_effects WHERE attempt_operation_id=? AND step='content'", a.AttemptOperationID).Scan(&proof); err != nil || proof != 1 {
			return ErrConflict
		}
	}
	var mutation uint64
	var incarnation drop.IncarnationID
	var state drop.State
	var visibility drop.Visibility
	var expires sql.NullInt64
	if err = tx.QueryRowContext(ctx, "SELECT mutation_version,mutation_incarnation,mutation_state,mutation_visibility,mutation_expires_ns FROM drop_attempts WHERE attempt_operation_id=? AND mutation_version IS NOT NULL", a.AttemptOperationID).Scan(&mutation, &incarnation, &state, &visibility, &expires); err != nil {
		return ErrConflict
	}
	expectedVersion := p.StateVersion + 1
	if p.Action == drop.Delete || p.Action == drop.TTLDispose {
		expectedVersion++
	}
	if mutation != expectedVersion || incarnation != p.Incarnation || state != r.State || visibility != r.Visibility {
		return ErrConflict
	}
	d, err := readDropIncarnation(ctx, tx, p.Incarnation)
	if err != nil {
		return err
	}
	if d.StateVersion != expectedVersion || d.Lifetime.State != r.State || d.Visibility != r.Visibility {
		return ErrConflict
	}
	if expires.Valid != (r.ExpiresAt != nil) || expires.Valid && !time.Unix(0, expires.Int64).Equal(*r.ExpiresAt) {
		return ErrConflict
	}
	h, err := readDropGatewayEffectHead(ctx, tx, r.ManifestGeneration)
	if err != nil {
		return err
	}
	if h.Generation != r.ManifestGeneration || h.OperationID != op.ID || h.BootID == "" {
		return ErrConflict
	}
	return nil
}

func recordDropMutation(ctx context.Context, tx *sql.Tx, operation string, id drop.IncarnationID, version uint64) error {
	d, err := readDropIncarnation(ctx, tx, id)
	if err != nil {
		return err
	}
	if d.StateVersion != version {
		return ErrConflict
	}
	var expires sql.NullInt64
	if deadline, has := d.Lifetime.Deadline(); has && d.Lifetime.State != drop.Disposed && d.Lifetime.State != drop.Abandoned {
		if !dropTime(deadline) {
			return ErrInvalid
		}
		expires = sql.NullInt64{Int64: deadline.UnixNano(), Valid: true}
	}
	return dropChanged(tx.ExecContext(ctx, "UPDATE drop_attempts SET mutation_incarnation=?,mutation_version=?,mutation_state=?,mutation_visibility=?,mutation_expires_ns=? WHERE operation_id=? AND admitted=1 AND mutation_version IS NULL", id, version, d.Lifetime.State, d.Visibility, expires, operation))
}
