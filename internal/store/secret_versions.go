package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/ShaulLavo/brine/internal/ops"
)

// LatestSecretVersion includes all retained incarnations because the Podman
// artifact name may still exist after the app's name is reused.
func (s *Store) LatestSecretVersion(ctx context.Context, app, ref string) (uint64, error) {
	if !ops.ValidIntent(ops.Intent{Kind: ops.SecretSet, App: app, SecretRef: ref}) {
		return 0, ErrInvalid
	}
	var latest uint64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(max(s.version),0) FROM secrets s
		JOIN apps a ON a.id=s.app_id WHERE a.name=? AND s.name=? AND s.kind='app_secret'`, app, ref).Scan(&latest)
	return latest, err
}

func recordSecretVersion(ctx context.Context, tx *sql.Tx, op ops.Operation, payload []byte) error {
	var value ops.SecretVersionPayload
	if json.Unmarshal(payload, &value) != nil {
		return ErrInvalid
	}
	if value.Outcome != "intent" {
		return nil
	}
	suffix, ok := strings.CutPrefix(value.Name, "brine."+op.App+"."+op.SecretRef+".v")
	version, err := strconv.ParseUint(suffix, 10, 63)
	if !ok || err != nil || version == 0 {
		return ErrInvalid
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO secrets(app_id,kind,name,version,artifact,producing_operation_id)
		SELECT o.app_id,'app_secret',?,?,?,o.id FROM operations o JOIN apps a ON a.id=o.app_id AND a.retired_at IS NULL
		WHERE o.id=? ON CONFLICT(app_id,name,version) WHERE kind='app_secret' DO NOTHING`,
		op.SecretRef, version, payload, op.ID)
	if err != nil {
		return err
	}
	var recorded []byte
	err = tx.QueryRowContext(ctx, `SELECT s.artifact FROM secrets s JOIN operations o ON o.id=s.producing_operation_id
		WHERE o.id=? AND s.app_id=o.app_id AND s.kind='app_secret' AND s.name=? AND s.version=?`,
		op.ID, op.SecretRef, version).Scan(&recorded)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(recorded, payload) {
		return ErrConflict
	}
	return nil
}
