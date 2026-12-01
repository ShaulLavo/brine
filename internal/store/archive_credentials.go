package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
)

const archiveCredentialsPlanKind = "archive_credentials" // #nosec G101 -- Plan kind identifier, not credential material.

func retiredArchive(ctx context.Context, q dataQuerier, id data.ArchiveID) (archive.Plan, archive.Disposition, error) {
	p, err := loadArchivePlanByArchive(ctx, q, id)
	if err != nil {
		return p, archive.Disposition{}, err
	}
	var retiredAt, expiresAt string
	var receiptRaw []byte
	var appID data.AppIncarnationID
	err = q.QueryRowContext(ctx, `SELECT id,COALESCE(retired_at,''),COALESCE(archive_expires_at,''),archive_receipt
		FROM apps WHERE archive_id=?`, id).Scan(&appID, &retiredAt, &expiresAt, &receiptRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return p, archive.Disposition{}, ErrConflict
	}
	if err != nil {
		return p, archive.Disposition{}, err
	}
	d, exists, err := readArchiveDisposition(ctx, q, id)
	if err != nil || !exists || d.Stage != archive.Retired || !d.RetainUntil.Equal(d.CommittedAt.Add(30*24*time.Hour)) {
		return p, d, ErrConflict
	}
	var stored archive.Disposition
	if appID != p.Candidate.Incarnation || retiredAt == "" || json.Unmarshal(receiptRaw, &stored) != nil || !reflect.DeepEqual(stored, d) || expiresAt != d.RetainUntil.UTC().Format(time.RFC3339Nano) {
		return p, d, &IntegrityError{}
	}
	return p, d, nil
}

func validateArchiveCredentialScope(ctx context.Context, q dataQuerier, scope backupcredentials.ArchiveScope, requester string) (archive.Plan, data.DatabaseID, error) {
	if !scope.Valid() {
		return archive.Plan{}, "", ErrInvalid
	}
	p, d, err := retiredArchive(ctx, q, data.ArchiveID(scope.ArchiveID))
	if err != nil || p.Requester != requester || p.TargetHash != scope.TargetHash || !scope.RetainUntil.Equal(d.RetainUntil) {
		return archive.Plan{}, "", ErrConflict
	}
	manifest, err := readArchiveManifest(ctx, q, p.ArchiveID)
	if err != nil {
		return archive.Plan{}, "", err
	}
	attempt, err := readArchiveAttemptByArchive(ctx, q, p.ArchiveID)
	if err != nil || attempt.OperationID != manifest.OperationID {
		return archive.Plan{}, "", errors.Join(ErrConflict, err)
	}
	for _, database := range p.Candidate.Databases {
		dbID := database.Reference().DatabaseID
		for _, epoch := range database.ArchiveBindings() {
			if string(epoch.BindingID) != scope.Binding || string(epoch.EpochID) != scope.Epoch {
				continue
			}
			if string(epoch.Destination.Reference) != scope.Destination || epoch.Destination.CredentialRef != scope.CredentialRef {
				return archive.Plan{}, "", ErrConflict
			}
			if err := verifyArchiveHeldFence(ctx, q, attempt, dbID); err != nil {
				return archive.Plan{}, "", err
			}
			return p, dbID, nil
		}
	}
	return archive.Plan{}, "", ErrConflict
}

func verifyArchiveHeldFence(ctx context.Context, q dataQuerier, attempt archiveAttempt, dbID data.DatabaseID) error {
	for _, f := range attempt.Fences {
		if f.DatabaseID != dbID {
			continue
		}
		var held int
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM databases WHERE id=? AND fence_id=? AND fence_owner=?", dbID, f.ID, f.OperationID).Scan(&held); err != nil {
			return err
		}
		if held != 1 {
			return ErrConflict
		}
		return nil
	}
	return ErrConflict
}

func loadArchiveCredentialPlan(ctx context.Context, q dataQuerier, id string) (out backupcredentials.ArchivePlan, err error) {
	if !digestPattern.MatchString(id) {
		return out, ErrInvalid
	}
	var raw []byte
	var hash string
	if err = q.QueryRowContext(ctx, "SELECT canonical,content_hash FROM plans WHERE id=? AND kind=?", id, archiveCredentialsPlanKind).Scan(&raw, &hash); err != nil {
		return out, err
	}
	if len(raw) > 8192 || digest(raw) != hash || json.Unmarshal(raw, &out) != nil || !out.Valid() || out.ID != id {
		return out, &IntegrityError{}
	}
	canonical, err := json.Marshal(out)
	if err != nil || !bytes.Equal(canonical, raw) {
		return out, &IntegrityError{}
	}
	if _, _, err := validateArchiveCredentialScope(ctx, q, out.Scope, out.Requester); err != nil {
		return out, &IntegrityError{}
	}
	return out, nil
}

func (s *Store) LoadArchiveCredentialPlan(ctx context.Context, id string) (backupcredentials.ArchivePlan, error) {
	return loadArchiveCredentialPlan(ctx, s.db, id)
}

func (s *Store) RecordArchiveCredentialPlan(ctx context.Context, p backupcredentials.ArchivePlan) error {
	if !p.Valid() || !time.Now().Before(p.Scope.RetainUntil) {
		return ErrInvalid
	}
	raw, err := json.Marshal(p)
	if err != nil || len(raw) > 8192 {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		archivePlan, dbID, err := validateArchiveCredentialScope(ctx, tx, p.Scope, p.Requester)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
			p.ID, archivePlan.Candidate.App, archivePlan.Candidate.Incarnation, dbID, archiveCredentialsPlanKind, raw, digest(raw)); err != nil {
			return err
		}
		stored, err := loadArchiveCredentialPlan(ctx, tx, p.ID)
		if err != nil || !reflect.DeepEqual(stored, p) {
			return ErrConflict
		}
		return nil
	})
}

func (s *Store) RecordArchiveCredentialReceipt(ctx context.Context, r backupcredentials.ArchiveReceipt) error {
	if !r.Valid() || r.ReceivedAt.After(time.Now().UTC()) || r.Admit(time.Now().UTC(), 0) != nil {
		return ErrInvalid
	}
	raw, err := json.Marshal(r)
	if err != nil || len(raw) > 8192 {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		p, err := loadArchiveCredentialPlan(ctx, tx, r.Plan.ID)
		if err != nil || !reflect.DeepEqual(p, r.Plan) {
			return ErrConflict
		}
		archivePlan, dbID, err := validateArchiveCredentialScope(ctx, tx, p.Scope, p.Requester)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO secrets(id,app_id,database_id,kind,name,version,artifact)
			VALUES(?,?,?,'archive_credential',?,?,?) ON CONFLICT DO NOTHING`,
			p.ID, archivePlan.Candidate.Incarnation, dbID, p.Scope.CredentialRef, p.Version, raw); err != nil {
			return err
		}
		var stored []byte
		if err = tx.QueryRowContext(ctx, "SELECT artifact FROM secrets WHERE id=? AND kind='archive_credential'", p.ID).Scan(&stored); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConflict
			}
			return err
		}
		if !bytes.Equal(raw, stored) {
			return ErrConflict
		}
		return nil
	})
}

// ReadArchiveCredentialReceipt selects only the original archive/binding/epoch;
// no current app name, current epoch, or ordinary credential ref is consulted.
func (s *Store) ReadArchiveCredentialReceipt(ctx context.Context, id data.ArchiveID, binding data.ReplicaBindingID, epoch data.ReplicaEpochID) (out backupcredentials.ArchiveReceipt, err error) {
	return readArchiveCredentialReceipt(ctx, s.db, id, binding, epoch)
}

func readArchiveCredentialReceipt(ctx context.Context, q dataQuerier, id data.ArchiveID, binding data.ReplicaBindingID, epoch data.ReplicaEpochID) (out backupcredentials.ArchiveReceipt, err error) {
	if !data.ValidID(string(id)) || !data.ValidID(string(binding)) || !data.ValidID(string(epoch)) {
		return out, ErrInvalid
	}
	var raw []byte
	var planID string
	var version uint64
	err = q.QueryRowContext(ctx, `SELECT s.id,s.version,s.artifact
		FROM secrets s
		JOIN databases d ON d.id=s.database_id AND d.app_id=s.app_id
		JOIN apps a ON a.id=d.app_id
		WHERE s.kind='archive_credential' AND a.archive_id=? AND d.binding_id=? AND d.epoch_id=?
		ORDER BY s.version DESC LIMIT 1`, id, binding, epoch).Scan(&planID, &version, &raw)
	if err != nil {
		return out, err
	}
	if len(raw) > 8192 || json.Unmarshal(raw, &out) != nil || !out.Valid() || out.Plan.ID != planID || out.Plan.Version != version || out.Plan.Scope.ArchiveID != string(id) || out.Plan.Scope.Binding != string(binding) || out.Plan.Scope.Epoch != string(epoch) {
		return out, &IntegrityError{}
	}
	p, err := loadArchiveCredentialPlan(ctx, q, planID)
	if err != nil || !reflect.DeepEqual(p, out.Plan) {
		return out, &IntegrityError{}
	}
	canonical, err := json.Marshal(out)
	if err != nil || !bytes.Equal(canonical, raw) {
		return out, &IntegrityError{}
	}
	return out, nil
}

var _ backupcredentials.ArchiveJournal = (*Store)(nil)
