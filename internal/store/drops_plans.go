package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
)

var dropRequester = regexp.MustCompile(`^deploy:[0-9a-f]{64}$`)

// DropUploadInput is inert, reference-only preparation input. The operation ID
// will be the upload ID. It records no successful execution or filesystem seal.
type DropUploadInput struct {
	FileName        string    `json:"file_name,omitempty"`
	Requester       string    `json:"requester"`
	TargetHash      string    `json:"target_hash"`
	PolicyHash      string    `json:"policy_hash"`
	GatewayRevision string    `json:"gateway_revision"`
	Zone            string    `json:"zone"`
	Name            string    `json:"name"`
	Format          string    `json:"format"`
	InputBytes      int64     `json:"input_bytes"`
	InputSHA256     string    `json:"input_sha256"`
	TokenSHA256     string    `json:"token_sha256"`
	Keep            bool      `json:"keep"`
	SPA             bool      `json:"spa"`
	CreatedAt       time.Time `json:"created_at"`
	ExpiresAt       time.Time `json:"expires_at"`
}

func (in DropUploadInput) valid() bool {
	ns, err := drop.NewNamespace(in.Zone, nil)
	if err != nil || !dropRequester.MatchString(in.Requester) || !digestPattern.MatchString(in.TargetHash) || !digestPattern.MatchString(in.PolicyHash) || !digestPattern.MatchString(in.GatewayRevision) || !digestPattern.MatchString(in.InputSHA256) || !digestPattern.MatchString(in.TokenSHA256) {
		return false
	}
	if in.Name != "" {
		if _, err = ns.Custom(in.Name, func(drop.Name) bool { return false }); err != nil {
			return false
		}
	}
	if in.Format != "file" && in.Format != "tar" && in.Format != "tar+gzip" && in.Format != "zip" {
		return false
	}
	return in.InputBytes > 0 && in.InputBytes <= 64<<20 && dropTime(in.CreatedAt) && dropTime(in.ExpiresAt) && in.ExpiresAt.Equal(in.CreatedAt.Add(drop.PlanTTL))
}

func (s *Store) SaveDropUploadInput(ctx context.Context, in DropUploadInput, limits DropLimits) (string, error) {
	in.CreatedAt, in.ExpiresAt = in.CreatedAt.UTC(), in.ExpiresAt.UTC()
	if !in.valid() || !limits.valid() {
		return "", ErrInvalid
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	id := digest(raw)
	return dropWrite(ctx, s, func(tx *sql.Tx) (string, error) {
		return id, saveDropPlanRow(ctx, tx, id, "upload", in.Requester, "prepare", drop.DropLocal, raw, limits.Plans)
	})
}

func (s *Store) SaveDropPlan(ctx context.Context, p drop.Plan, limits DropLimits) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil || !limits.valid() || !dropTime(p.CreatedAt) || !dropTime(p.ExpiresAt) {
		return "", ErrInvalid
	}
	return dropWrite(ctx, s, func(tx *sql.Tx) (string, error) {
		if err := saveDropPlanRow(ctx, tx, p.ID, "apply", p.Requester, string(p.Action), p.ResourceClass, raw, limits.Plans); err != nil {
			return "", err
		}
		if p.Action == drop.Create {
			return p.ID, pinDropCreatePlan(ctx, tx, p)
		}
		return p.ID, nil
	})
}

func saveDropPlanRow(ctx context.Context, tx *sql.Tx, id, kind, requester, action string, class drop.ResourceClass, raw []byte, maxPlans int64) error {
	var stored []byte
	err := tx.QueryRowContext(ctx, "SELECT canonical FROM drop_plans WHERE id=?", id).Scan(&stored)
	if err == nil {
		if !bytes.Equal(stored, raw) {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var count int64
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM drop_plans").Scan(&count); err != nil {
		return err
	}
	if count >= maxPlans {
		return ErrConflict
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO drop_plans VALUES(?,?,?,?,?,?)", id, kind, requester, action, class, raw)
	return err
}

func loadDropPlan(ctx context.Context, q dataQuerier, id string) (drop.Plan, error) {
	var raw []byte
	var kind, requester, action string
	var class drop.ResourceClass
	err := q.QueryRowContext(ctx, "SELECT kind,requester,action,resource_class,canonical FROM drop_plans WHERE id=?", id).Scan(&kind, &requester, &action, &class, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return drop.Plan{}, ErrNotFound
	}
	if err != nil {
		return drop.Plan{}, err
	}
	p, err := drop.DecodePlan(raw, requester)
	if err != nil || kind != "apply" || p.ID != id || string(p.Action) != action || p.ResourceClass != class {
		return drop.Plan{}, &IntegrityError{}
	}
	return p, nil
}

func (s *Store) LoadDropPlan(ctx context.Context, id string) (drop.Plan, error) {
	return loadDropPlan(ctx, s.db, id)
}

func loadDropUploadInput(ctx context.Context, q dataQuerier, id string) (DropUploadInput, error) {
	var raw []byte
	var kind, requester, action, class string
	err := q.QueryRowContext(ctx, "SELECT kind,requester,action,resource_class,canonical FROM drop_plans WHERE id=?", id).Scan(&kind, &requester, &action, &class, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return DropUploadInput{}, ErrNotFound
	}
	if err != nil {
		return DropUploadInput{}, err
	}
	var in DropUploadInput
	if json.Unmarshal(raw, &in) != nil || !in.valid() || digest(raw) != id || kind != "upload" || requester != in.Requester || action != "prepare" || class != string(drop.DropLocal) {
		return DropUploadInput{}, &IntegrityError{}
	}
	canonical, err := json.Marshal(in)
	if err != nil || !bytes.Equal(canonical, raw) {
		return DropUploadInput{}, &IntegrityError{}
	}
	return in, nil
}

func pinDropCreatePlan(ctx context.Context, tx *sql.Tx, p drop.Plan) error {
	u, err := readDropUpload(ctx, tx, string(p.Payload.Create.UploadID))
	if err != nil {
		return err
	}
	if err = matchDropPreparationPlan(ctx, tx, p, u); err != nil {
		return err
	}
	if u.ConsumerOperationID != "" {
		return ErrConflict
	}
	_, err = tx.ExecContext(ctx, "UPDATE drop_uploads SET pin_until_ns=MAX(pin_until_ns,?),version=version+1 WHERE id=?", p.ExpiresAt.UnixNano(), u.ID)
	return err
}
