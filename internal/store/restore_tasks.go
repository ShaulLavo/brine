package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

func (s *Store) CreateRestoreTestOperation(ctx context.Context, requester, key string, input ops.RestoreTaskInput) (Operation, bool, error) {
	if requester == "" || len(requester) > 256 || key == "" || len(key) > 256 || !input.Valid() {
		return Operation{}, false, ErrInvalid
	}
	canonical, err := json.Marshal(input)
	if err != nil || len(canonical) > 4096 {
		return Operation{}, false, ErrInvalid
	}
	intent := ops.Intent{Kind: ops.RestoreTest, App: input.App, SecretRef: restoreTaskFingerprint(requester, canonical)}
	var op Operation
	var replay bool
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		var err error
		op, replay, err = createOperationTx(ctx, tx, intent, requester, key, canonical)
		return err
	})
	if err != nil {
		return Operation{}, false, err
	}
	return op, replay, nil
}

func restoreTaskFingerprint(requester string, input []byte) string {
	return sqliteHash(append([]byte(requester+"\x00"), input...))
}

func (s *Store) LoadRestoreTaskInput(ctx context.Context, operationID, requester string) (ops.RestoreTaskInput, error) {
	var raw []byte
	var hash, reference, opApp, appID, joinedApp string
	var retired bool
	err := s.db.QueryRowContext(ctx, `SELECT o.input,o.input_hash,o.secret_ref,o.app,COALESCE(o.app_id,''),COALESCE(a.name,''),a.retired_at IS NOT NULL
		FROM operations o LEFT JOIN apps a ON a.id=o.app_id
		WHERE o.id=? AND o.requester=? AND o.kind=?`, operationID, requester, ops.RestoreTest).
		Scan(&raw, &hash, &reference, &opApp, &appID, &joinedApp, &retired)
	if errors.Is(err, sql.ErrNoRows) {
		return ops.RestoreTaskInput{}, ErrNotFound
	}
	if err != nil {
		return ops.RestoreTaskInput{}, err
	}
	if appID != "" && (joinedApp != opApp || retired) {
		return ops.RestoreTaskInput{}, ErrConflict
	}
	if digest(raw) != hash {
		return ops.RestoreTaskInput{}, &IntegrityError{}
	}
	return decodeRestoreTaskInput(raw, requester, reference)
}

func decodeRestoreTaskInput(raw []byte, requester, reference string) (ops.RestoreTaskInput, error) {
	var input ops.RestoreTaskInput
	if len(raw) == 0 || len(raw) > 4096 || restoreTaskFingerprint(requester, raw) != reference {
		return input, &IntegrityError{}
	}
	if _, err := strictjson.Object(raw, "app", "database", "txid", "point"); err != nil {
		return input, &IntegrityError{}
	}
	if json.Unmarshal(raw, &input) != nil || !input.Valid() {
		return input, &IntegrityError{}
	}
	canonical, err := json.Marshal(input)
	if err != nil || !bytes.Equal(canonical, raw) {
		return input, &IntegrityError{}
	}
	return input, nil
}
