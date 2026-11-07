package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
)

func readSQLiteChangeCompletionSource(ctx context.Context, q dataQuerier, state SQLiteChangeState, version uint64, policySHA string, deadline, now time.Time) (CredentialRecord, error) {
	source, err := readSQLiteChangeOriginalReplica(ctx, q, state)
	if err != nil {
		return CredentialRecord{}, err
	}
	prefix, err := data.RemotePrefix(source.Destination.BasePrefix, state.Database.IncarnationID, state.Database.DatabaseID, source.EpochID)
	if err != nil || source.RemotePrefix != prefix {
		return CredentialRecord{}, errors.Join(ErrConflict, err)
	}
	r, err := readSQLiteCredential(ctx, q, state.Manifest.Facts.App, source, version)
	if err != nil || r.Requester != state.Manifest.Requester.String() || r.TargetHash != "sha256:"+state.Manifest.Facts.TargetSHA256 || r.PolicyHash != "sha256:"+policySHA || r.RemotePrefix != "" && r.RemotePrefix != prefix || now.Before(r.ReceivedAt) || r.ExpiresAt != nil && !deadline.Before(*r.ExpiresAt) {
		return r, errors.Join(ErrConflict, err)
	}
	if err = checkSQLiteChangeSourceDelivery(ctx, q, r); err != nil {
		return r, err
	}
	var admitted int
	err = q.QueryRowContext(ctx, "SELECT count(*) FROM data_admissions WHERE database_id=? AND policy_hash=?", state.Database.DatabaseID, r.PolicyHash).Scan(&admitted)
	if err != nil || admitted == 0 {
		return r, errors.Join(ErrConflict, err)
	}
	return r, nil
}
func checkSQLiteChangeSourceDelivery(ctx context.Context, q dataQuerier, r CredentialRecord) error {
	if r.ID != changeCredentialID("receipt", r.PlanID) || r.PlanHash != r.PlanID || !backupcredentials.ValidPlanID(r.PlanID) {
		return &IntegrityError{}
	}
	var id, binding, kind string
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT id,binding_id,kind,canonical FROM data_credential_records WHERE id=?", changeCredentialID("plan", r.PlanID)).Scan(&id, &binding, &kind, &raw)
	if err != nil {
		return err
	}
	expected := r
	expected.ID, expected.Kind, expected.ReceivedAt = id, "plan", time.Time{}
	encoded, err := json.Marshal(expected)
	if err != nil || binding != string(r.BindingID) || kind != "plan" || string(raw) != string(encoded) {
		return &IntegrityError{}
	}
	return nil
}

func readSQLiteChangeOriginalReplica(ctx context.Context, q dataQuerier, state SQLiteChangeState) (data.ReplicaBinding, error) {
	var source data.ReplicaBinding
	prep, err := readSQLitePreparationCore(ctx, q, state.Attempt.PreparationID)
	if err != nil || prep.intent.Scope.DatabaseID != state.Database.DatabaseID || prep.intent.Scope.IncarnationID != state.Database.IncarnationID || prep.intent.Scope.BindingID != state.Attempt.BindingID || prep.intent.Scope.EpochID != state.Attempt.SourceEpochID {
		return source, errors.Join(ErrConflict, err)
	}
	const predicate = " FROM data_replica_commits WHERE binding_id=? AND json_extract(canonical,'$.epoch_id')=? AND json_extract(canonical,'$.config_sha256')=? AND json_extract(canonical,'$.credential_version')=?"
	args := []any{state.Attempt.BindingID, state.Attempt.SourceEpochID, prep.intent.Scope.ConfigSHA256, prep.intent.Scope.ActivatedCredentialVersion}
	var count int
	if err = q.QueryRowContext(ctx, "SELECT count(DISTINCT canonical)"+predicate, args...).Scan(&count); err != nil || count != 1 {
		return source, errors.Join(ErrConflict, err)
	}
	var raw []byte
	if err = q.QueryRowContext(ctx, "SELECT DISTINCT canonical"+predicate, args...).Scan(&raw); err != nil {
		return source, err
	}
	if json.Unmarshal(raw, &source) != nil || source.BindingID != state.Attempt.BindingID || source.EpochID != state.Attempt.SourceEpochID || source.DatabaseID != state.Database.DatabaseID {
		return source, &IntegrityError{}
	}
	canonical, err := json.Marshal(source)
	destination, _ := json.Marshal(source.Destination)
	if err != nil || string(canonical) != string(raw) || sqliteHash(destination) != prep.intent.Scope.TargetSHA256 || source.RemotePrefix != prep.intent.Scope.RemotePrefix {
		return source, &IntegrityError{}
	}
	return source, nil
}
