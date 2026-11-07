package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

// SQLiteEpochAccess retains the original delivery unchanged. An association
// neither activates an epoch nor implies access to any other prefix.
type SQLiteEpochAccess struct {
	PlanID       string                `json:"plan_id"`
	ReviewSHA256 string                `json:"review_sha256"`
	TargetSHA256 string                `json:"target_sha256"`
	Requester    string                `json:"requester"`
	App          string                `json:"app"`
	BindingID    data.ReplicaBindingID `json:"binding_id"`
	EpochID      data.ReplicaEpochID   `json:"epoch_id"`
	Destination  data.Destination      `json:"destination"`
	Prefix       string                `json:"prefix"`
	ReceiptID    string                `json:"receipt_id"`
	Version      uint64                `json:"version"`
	PolicySHA256 string                `json:"policy_sha256"`
}

type SQLiteChangeCredentialJournal struct {
	store  *Store
	guard  *SQLiteMutationGuard
	policy policy.Policy
	target string
	planID string
}

func (s *Store) SQLiteChangeCredentials(guard *SQLiteMutationGuard, pol policy.Policy, target, planID string) *SQLiteChangeCredentialJournal {
	return &SQLiteChangeCredentialJournal{store: s, guard: guard, policy: pol, target: target, planID: planID}
}
func (j *SQLiteChangeCredentialJournal) Scope(ctx context.Context, app string) (backupcredentials.Scope, error) {
	m, err := readSQLiteChangePlan(ctx, j.store.db, j.planID)
	if err != nil || m.Facts.App != app || !j.guard.live(j.store, m.Facts.DatabaseID) || j.guard.removal != nil || j.target != m.Facts.TargetSHA256 || validateSQLiteChangePolicy(j.policy, m) != nil {
		return backupcredentials.Scope{}, errors.Join(ErrConflict, err)
	}
	p, err := readReplicaPermit(ctx, j.store.db, m.Facts.DatabaseID)
	if err != nil || p.Replica.BindingID != m.Facts.BindingID || p.Replica.EpochID != m.Facts.EpochID || !j.store.changeNow().Before(m.ExpiresAt) {
		return backupcredentials.Scope{}, errors.Join(ErrConflict, err)
	}
	return backupcredentials.Scope{ChangeReviewID: j.planID, RemotePrefix: m.NewPrefix, TargetHash: "sha256:" + j.target, App: app, CredentialRef: p.Replica.Destination.CredentialRef, Destination: string(p.Replica.Destination.Reference), Binding: string(m.Facts.BindingID), Epoch: string(m.NewEpoch), PolicyHash: j.policy.Hash()}, nil
}
func (j *SQLiteChangeCredentialJournal) RecordPlan(ctx context.Context, p backupcredentials.Plan) error {
	scope, err := j.Scope(ctx, p.Scope.App)
	if err != nil || !p.Valid() || p.Scope != scope {
		return errors.Join(ErrConflict, err)
	}
	m, err := readSQLiteChangePlan(ctx, j.store.db, j.planID)
	if err != nil || p.Requester != m.Requester.String() {
		return errors.Join(ErrConflict, err)
	}
	r := changeCredentialRecord(p, "plan")
	return j.save(ctx, r, nil)
}
func (j *SQLiteChangeCredentialJournal) LoadPlan(ctx context.Context, id string) (backupcredentials.Plan, error) {
	r, err := j.store.LoadCredentialRecord(ctx, changeCredentialID("plan", id))
	p := backupcredentials.Plan{Requester: r.Requester, Kind: backupcredentials.Kind, ID: r.PlanID, Version: r.Version, ExpiresAt: r.ExpiresAt, Scope: backupcredentials.Scope{ChangeReviewID: r.ChangeReviewID, RemotePrefix: r.RemotePrefix, TargetHash: r.TargetHash, App: r.App, CredentialRef: r.CredentialRef, Destination: string(r.Destination), Binding: string(r.BindingID), Epoch: string(r.EpochID), PolicyHash: r.PolicyHash}}
	if err != nil || !p.Valid() || r.ChangeReviewID != j.planID {
		return p, errors.Join(ErrConflict, err)
	}
	return p, nil
}
func changeCredentialID(kind, id string) string { return sqliteHash([]byte(kind + "\x00" + id))[:32] }
func changeCredentialRecord(p backupcredentials.Plan, kind string) CredentialRecord {
	return CredentialRecord{ChangeReviewID: p.Scope.ChangeReviewID, RemotePrefix: p.Scope.RemotePrefix, App: p.Scope.App, CredentialRef: p.Scope.CredentialRef, Requester: p.Requester, ID: changeCredentialID(kind, p.ID), Kind: kind, PlanID: p.ID, PlanHash: p.ID, TargetHash: p.Scope.TargetHash, PolicyHash: p.Scope.PolicyHash, BindingID: data.ReplicaBindingID(p.Scope.Binding), Destination: data.BackupDestinationRef(p.Scope.Destination), EpochID: data.ReplicaEpochID(p.Scope.Epoch), Version: p.Version, ExpiresAt: p.ExpiresAt}
}
func (j *SQLiteChangeCredentialJournal) RecordReceipt(ctx context.Context, r backupcredentials.Receipt) error {
	p, err := j.LoadPlan(ctx, r.PlanID)
	if err != nil || !r.Valid() || p.Scope != r.Scope || p.Requester != r.Requester || p.Version != r.Version || r.Activated {
		return errors.Join(ErrConflict, err)
	}
	files := backupcredentials.Files{Root: filepath.Join(j.store.dir, "credentials")}
	stored, err := files.Receipt(r.Scope.CredentialRef, r.Version)
	if err != nil || !sqliteSameJSON(stored, r) {
		return errors.Join(ErrConflict, err)
	}
	packet, err := files.Read(r.Scope.CredentialRef, r.Version)
	if err != nil {
		return err
	}
	packet.Clear()
	record := changeCredentialRecord(p, "receipt")
	record.ReceivedAt = r.ReceivedAt
	return j.save(ctx, record, &r)
}
func (j *SQLiteChangeCredentialJournal) save(ctx context.Context, r CredentialRecord, receipt *backupcredentials.Receipt) error {
	tx, cancel, err := j.store.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	m, err := readSQLiteChangePlan(ctx, tx, j.planID)
	if err != nil || !j.guard.live(j.store, m.Facts.DatabaseID) || r.Requester != m.Requester.String() || r.EpochID != m.NewEpoch || r.RemotePrefix != m.NewPrefix || r.PolicyHash != j.policy.Hash() || r.TargetHash != "sha256:"+j.target {
		return errors.Join(ErrConflict, err)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_credential_records VALUES(?,?,?,?) ON CONFLICT(id) DO NOTHING", r.ID, r.BindingID, r.Kind, raw); err != nil {
		return err
	}
	var stored []byte
	if err = tx.QueryRowContext(ctx, "SELECT canonical FROM data_credential_records WHERE id=?", r.ID).Scan(&stored); err != nil || !bytes.Equal(raw, stored) {
		return errors.Join(ErrConflict, err)
	}
	if receipt != nil {
		if err = j.associate(ctx, tx, m, r); err != nil {
			return err
		}
	}
	j.guard.commitMu.Lock()
	defer j.guard.commitMu.Unlock()
	if !j.guard.live(j.store, m.Facts.DatabaseID) {
		return ErrConflict
	}
	return tx.Commit()
}
func (j *SQLiteChangeCredentialJournal) associate(ctx context.Context, tx *sql.Tx, m sqliteswap.Manifest, r CredentialRecord) error {
	p, err := readReplicaPermit(ctx, tx, m.Facts.DatabaseID)
	if err != nil || p.Replica.EpochID != m.Facts.EpochID || p.Replica.BindingID != m.Facts.BindingID {
		return errors.Join(ErrConflict, err)
	}
	a := SQLiteEpochAccess{PlanID: j.planID, ReviewSHA256: m.Review.SHA256, TargetSHA256: j.target, Requester: r.Requester, App: r.App, BindingID: r.BindingID, EpochID: r.EpochID, Destination: p.Replica.Destination, Prefix: m.NewPrefix, ReceiptID: r.ID, Version: r.Version, PolicySHA256: m.Facts.PolicySHA256}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_epoch_access VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING", sqliteHash(raw), a.PlanID, a.BindingID, a.EpochID, a.ReceiptID, raw)
	return err
}
func readSQLiteEpochAccess(ctx context.Context, q dataQuerier, id string) (SQLiteEpochAccess, CredentialRecord, error) {
	var a SQLiteEpochAccess
	var r CredentialRecord
	var plan, receipt string
	var binding data.ReplicaBindingID
	var epoch data.ReplicaEpochID
	var raw, delivery []byte
	err := q.QueryRowContext(ctx, "SELECT plan_id,binding_id,epoch_id,receipt_id,canonical FROM data_sqlite_epoch_access WHERE id=?", id).Scan(&plan, &binding, &epoch, &receipt, &raw)
	if err != nil {
		return a, r, err
	}
	if len(raw) > 8192 || json.Unmarshal(raw, &a) != nil || sqliteHash(raw) != id || a.PlanID != plan || a.BindingID != binding || a.EpochID != epoch || a.ReceiptID != receipt {
		return a, r, &IntegrityError{}
	}
	canonical, err := json.Marshal(a)
	if err != nil || !bytes.Equal(canonical, raw) {
		return a, r, &IntegrityError{}
	}
	m, err := readSQLiteChangePlan(ctx, q, plan)
	if err != nil || m.Review.SHA256 != a.ReviewSHA256 || m.Facts.BindingID != a.BindingID || m.NewEpoch != a.EpochID || m.NewPrefix != a.Prefix || m.Requester.String() != a.Requester || m.Facts.App != a.App || m.Facts.PolicySHA256 != a.PolicySHA256 || m.Facts.TargetSHA256 != a.TargetSHA256 {
		return a, r, errors.Join(&IntegrityError{}, err)
	}
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM data_credential_records WHERE id=? AND kind='receipt'", a.ReceiptID).Scan(&delivery); err != nil {
		return a, r, err
	}
	if json.Unmarshal(delivery, &r) != nil || r.ID != a.ReceiptID || r.Kind != "receipt" || r.ChangeReviewID != a.PlanID || r.RemotePrefix != a.Prefix || r.Requester != a.Requester || r.App != a.App || r.BindingID != a.BindingID || r.EpochID != a.EpochID || r.Version != a.Version || r.CredentialRef != a.Destination.CredentialRef || r.Destination != a.Destination.Reference || r.PolicyHash != "sha256:"+a.PolicySHA256 || strings.TrimPrefix(r.TargetHash, "sha256:") != a.TargetSHA256 {
		return a, r, &IntegrityError{}
	}
	if err = checkSQLiteAccessDelivery(ctx, q, a, r, delivery, m); err != nil {
		return a, r, err
	}
	return a, r, nil
}
func epochAccessFresh(a SQLiteEpochAccess, r CredentialRecord, now time.Time) bool {
	return a.Version != 0 && !r.ReceivedAt.IsZero() && !now.Before(r.ReceivedAt) && (r.ExpiresAt == nil || now.Before(*r.ExpiresAt))
}

func checkSQLiteChangePrefix(ctx context.Context, q dataQuerier, m sqliteswap.Manifest, o *SQLiteChangePrefixObservation, now time.Time) error {
	if o == nil || o.EpochID != m.NewEpoch || o.Prefix != m.NewPrefix || o.Probe.State != restore.RemoteEmpty || o.Probe.ObservedAt.IsZero() || o.Probe.ObservedAt.After(now) || now.Sub(o.Probe.ObservedAt) > time.Minute {
		return &sqliteswap.Refusal{Code: "new_epoch_authorization_required"}
	}
	a, r, err := readSQLiteEpochAccess(ctx, q, o.AccessID)
	if err != nil || a.PlanID != "sha256:"+changeManifestHash(m) || a.EpochID != m.NewEpoch || a.Prefix != o.Prefix || a.Destination.Endpoint != o.Endpoint || a.Destination.Bucket != o.Bucket || !epochAccessFresh(a, r, now) {
		return errors.Join(ErrConflict, err)
	}
	return nil
}
func changeManifestHash(m sqliteswap.Manifest) string {
	raw, err := sqliteswap.EncodeManifest(m)
	if err != nil {
		return ""
	}
	return sqliteHash(raw)
}

func validateSQLiteCredentialAssociation(ctx context.Context, q dataQuerier, r CredentialRecord) error {
	if r.ChangeReviewID == "" && r.RemotePrefix == "" {
		return nil
	}
	if !changePlanID(r.ChangeReviewID) || r.RemotePrefix == "" {
		return &IntegrityError{}
	}
	activation, err := readSQLiteEpochActivation(ctx, q, r.EpochID)
	if err != nil || activation.BindingID != r.BindingID {
		return errors.Join(ErrConflict, err)
	}
	access, delivery, err := readSQLiteEpochAccess(ctx, q, activation.AccessID)
	if err != nil || access.PlanID != r.ChangeReviewID || access.Prefix != r.RemotePrefix || delivery.ID != r.ID {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func checkSQLiteAccessDelivery(ctx context.Context, q dataQuerier, a SQLiteEpochAccess, r CredentialRecord, raw []byte, m sqliteswap.Manifest) error {
	canonical, err := json.Marshal(r)
	if err != nil || !bytes.Equal(canonical, raw) || r.Version == 0 || r.ReceivedAt.IsZero() || r.ReceivedAt.Location() != time.UTC || r.PlanHash != r.PlanID || !backupcredentials.ValidPlanID(r.PlanID) {
		return &IntegrityError{}
	}
	var bound []byte
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM data_replica_bindings WHERE id=? AND database_id=?", a.BindingID, m.Facts.DatabaseID).Scan(&bound); err != nil {
		return err
	}
	var binding data.ReplicaBinding
	if json.Unmarshal(bound, &binding) != nil || binding.Destination != a.Destination || binding.BindingID != a.BindingID || binding.DatabaseID != m.Facts.DatabaseID {
		return &IntegrityError{}
	}
	prefix, err := data.RemotePrefix(binding.Destination.BasePrefix, m.Facts.IncarnationID, m.Facts.DatabaseID, a.EpochID)
	if err != nil || prefix != a.Prefix {
		return &IntegrityError{}
	}
	var planned []byte
	err = q.QueryRowContext(ctx, "SELECT canonical FROM data_credential_records WHERE id=? AND binding_id=? AND kind='plan'", changeCredentialID("plan", r.PlanID), r.BindingID).Scan(&planned)
	if err != nil {
		return err
	}
	var original CredentialRecord
	if json.Unmarshal(planned, &original) != nil {
		return &IntegrityError{}
	}
	expected := r
	expected.ID, expected.Kind, expected.ReceivedAt = original.ID, "plan", time.Time{}
	if !sqliteSameJSON(expected, original) {
		return &IntegrityError{}
	}
	return nil
}
