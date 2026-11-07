package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type sqliteChangeCompletionAuthorization struct {
	AttemptOperationID      string               `json:"attempt_operation_id"`
	PolicySHA256            string               `json:"policy_sha256"`
	Retention               sqliteprep.Retention `json:"retention"`
	SourceCredentialID      string               `json:"source_credential_id"`
	SourceCredentialVersion uint64               `json:"source_credential_version"`
	EpochAccessID           string               `json:"epoch_access_id"`
	CompletedAt             time.Time            `json:"completed_at"`
	RecoverUntil            time.Time            `json:"recover_until"`
}

func (j *SQLiteChangeJournal) admitCompletion(ctx context.Context, tx *sql.Tx, state SQLiteChangeState, o SQLiteChangeObservation, next data.ReplicaBinding, accessID string, deadline, now time.Time) (sqliteChangeCompletionAuthorization, error) {
	var auth sqliteChangeCompletionAuthorization
	m := state.Manifest
	prep, err := readSQLitePreparationCore(ctx, tx, state.Attempt.PreparationID)
	if err != nil || prep.point == nil || !prep.point.Stopped.Matches(o.Stopped) {
		return auth, errors.Join(ErrConflict, err)
	}
	c, err := readSQLiteCurrent(ctx, tx, sqliteprep.Input{App: m.Facts.App, DatabaseID: m.Facts.DatabaseID}, now)
	if err != nil {
		return auth, err
	}
	current, _, err := projectSQLiteChangeFacts(ctx, tx, c, prep, now)
	current.Facts.PolicySHA256 = m.Facts.PolicySHA256
	if err != nil || current.Facts != m.Facts || !sqliteSameJSON(current.Safety, m.Safety) {
		return auth, errors.Join(ErrConflict, err)
	}
	retention, err := currentSQLiteChangeAuthority(j.held.policy, m, c, now)
	if err != nil {
		return auth, err
	}
	source, err := readSQLiteCredential(ctx, tx, m.Facts.App, c.permit.Replica, c.scope.CredentialVersion)
	if err != nil || source.Requester != m.Requester.String() || source.TargetHash != "sha256:"+m.Facts.TargetSHA256 || source.PolicyHash != "sha256:"+m.Facts.PolicySHA256 || source.ExpiresAt != nil && !deadline.Before(*source.ExpiresAt) {
		return auth, errors.Join(ErrConflict, err)
	}
	if !now.Before(retention.FreshUntil) || deadline.After(retention.RetainUntil) {
		return auth, ErrConflict
	}
	if sqliteswap.Classify(o.Layout, o.Locations) != sqliteswap.TargetLive || !o.ConstructionAbsent || o.Durability != SQLiteChangeSynced || o.UnitSHA256 != next.UnitSHA256 {
		return auth, ErrConflict
	}
	if err = j.admitEpoch(ctx, tx, state, next, accessID, now); err != nil {
		return auth, err
	}
	auth = sqliteChangeCompletionAuthorization{AttemptOperationID: state.Attempt.OperationID, PolicySHA256: c.scope.PolicySHA256, Retention: retention, SourceCredentialID: source.ID, SourceCredentialVersion: source.Version, EpochAccessID: accessID, CompletedAt: now, RecoverUntil: deadline}
	return auth, nil
}
func insertSQLiteChangeCompletionAuthorization(ctx context.Context, tx *sql.Tx, a sqliteChangeCompletionAuthorization) (string, error) {
	raw, err := json.Marshal(a)
	if err != nil || len(raw) > 8192 {
		return "", ErrInvalid
	}
	sha := sqliteHash(raw)
	_, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_completion_authorizations VALUES(?,?,?)", a.AttemptOperationID, sha, raw)
	return sha, err
}
func checkSQLiteChangeCompletionAuthorization(ctx context.Context, q dataQuerier, state SQLiteChangeState, r sqliteswap.Receipt) error {
	var auth sqliteChangeCompletionAuthorization
	var sha string
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT sha256,canonical FROM data_sqlite_change_completion_authorizations WHERE attempt_operation_id=?", state.Attempt.OperationID).Scan(&sha, &raw)
	if err != nil {
		return err
	}
	if len(raw) > 8192 || json.Unmarshal(raw, &auth) != nil || sqliteHash(raw) != sha || sha != r.AuthorizationSHA256 || auth.AttemptOperationID != state.Attempt.OperationID || !data.ValidCatalogHash(auth.PolicySHA256) || !auth.CompletedAt.Equal(r.CompletedAt) || !auth.RecoverUntil.Equal(r.RecoverUntil) || auth.Retention.Validate() != nil || !auth.CompletedAt.Before(auth.Retention.FreshUntil) || auth.RecoverUntil.After(auth.Retention.RetainUntil) {
		return &IntegrityError{}
	}
	minimum := r.CompletedAt.Add(time.Duration(state.Manifest.Bounds.RecoveryWindowSeconds) * time.Second)
	if r.RecoverUntil.Before(minimum) {
		return &IntegrityError{}
	}
	var delivered []byte
	if err = q.QueryRowContext(ctx, "SELECT canonical FROM data_credential_records WHERE id=? AND kind='receipt'", auth.SourceCredentialID).Scan(&delivered); err != nil {
		return err
	}
	var source CredentialRecord
	if json.Unmarshal(delivered, &source) != nil || source.ID != auth.SourceCredentialID || source.Version != auth.SourceCredentialVersion || source.BindingID != state.Attempt.BindingID || source.EpochID != state.Attempt.SourceEpochID || source.App != state.Manifest.Facts.App || source.Requester != state.Manifest.Requester.String() || source.TargetHash != "sha256:"+state.Manifest.Facts.TargetSHA256 || source.PolicyHash != "sha256:"+state.Manifest.Facts.PolicySHA256 || source.ExpiresAt != nil && !r.RecoverUntil.Before(*source.ExpiresAt) {
		return &IntegrityError{}
	}
	access, record, err := readSQLiteEpochAccess(ctx, q, auth.EpochAccessID)
	if err != nil || access.PlanID != state.Attempt.PlanID || access.EpochID != state.Attempt.NewEpochID || !epochAccessFresh(access, record, r.CompletedAt) {
		return errors.Join(&IntegrityError{}, err)
	}
	return nil
}
