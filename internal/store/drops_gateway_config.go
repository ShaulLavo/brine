package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/drop"
)

// DropGatewayConfig retains routing input, not process or installation evidence.
// Only the admitted enable operation may bind it to a revision.
type DropGatewayConfig struct {
	revision, digest, fileHash string
	head                       caddy.GatewayHead
}

func NewDropGatewayConfig(revision string, head caddy.GatewayHead) (DropGatewayConfig, error) {
	if !digestPattern.MatchString(revision) {
		return DropGatewayConfig{}, ErrInvalid
	}
	site, err := caddy.CommittedGatewaySite(head)
	if err != nil {
		return DropGatewayConfig{}, ErrInvalid
	}
	raw, err := caddy.Render(site)
	if err != nil {
		return DropGatewayConfig{}, ErrInvalid
	}
	canonical, err := json.Marshal(head)
	if err != nil {
		return DropGatewayConfig{}, ErrInvalid
	}
	return DropGatewayConfig{revision: revision, digest: digest(canonical), fileHash: digest(raw), head: head}, nil
}

func (c DropGatewayConfig) Revision() string        { return c.revision }
func (c DropGatewayConfig) Digest() string          { return c.digest }
func (c DropGatewayConfig) FileHash() string        { return c.fileHash }
func (c DropGatewayConfig) Head() caddy.GatewayHead { return c.head }

// RecordDropGatewayConfig stores the exact reviewed configuration before effects.
// It cannot acknowledge a process, install a revision or complete a lifecycle.
func (s *Store) RecordDropGatewayConfig(ctx context.Context, operation string, config DropGatewayConfig) error {
	checked, err := NewDropGatewayConfig(config.revision, config.head)
	if err != nil || checked != config {
		return ErrInvalid
	}
	_, err = dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		p, _, e := admittedDropMutation(ctx, tx, operation)
		if e != nil {
			return false, e
		}
		if p.Action != drop.GatewayEnable || p.Payload.Gateway == nil || p.GatewayRevision != config.revision || p.Payload.Gateway.Revision != config.revision || p.Payload.Gateway.ConfigDigest != config.digest {
			return false, ErrConflict
		}
		prior, e := readDropGatewayConfig(ctx, tx, config.revision)
		if e == nil && prior == config {
			return true, nil
		}
		if e == nil {
			return false, ErrConflict
		}
		if !errors.Is(e, ErrNotFound) {
			return false, e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO drop_gateway_configs(revision,config_digest,zone,manage_port,view_port,tls,file_hash,operation_id) VALUES(?,?,?,?,?,?,?,?)`, config.revision, config.digest, config.head.Zone, config.head.ManagePort, config.head.ViewPort, config.head.TLS, config.fileHash, operation)
		return e == nil, e
	})
	return err
}

func (s *Store) ReadDropGatewayConfig(ctx context.Context, revision string) (DropGatewayConfig, error) {
	return readDropGatewayConfig(ctx, s.db, revision)
}

func readDropGatewayConfig(ctx context.Context, q dataQuerier, revision string) (DropGatewayConfig, error) {
	var head caddy.GatewayHead
	var digest, fileHash string
	err := q.QueryRowContext(ctx, `SELECT config_digest,zone,manage_port,view_port,tls,file_hash FROM drop_gateway_configs WHERE revision=?`, revision).Scan(&digest, &head.Zone, &head.ManagePort, &head.ViewPort, &head.TLS, &fileHash)
	if errors.Is(err, sql.ErrNoRows) {
		return DropGatewayConfig{}, ErrNotFound
	}
	if err != nil {
		return DropGatewayConfig{}, err
	}
	config, err := NewDropGatewayConfig(revision, head)
	if err != nil || config.digest != digest || config.fileHash != fileHash {
		return DropGatewayConfig{}, ErrInvalid
	}
	return config, nil
}

const dropsGatewayConfigSchema = `
CREATE TABLE drop_gateway_configs (
 revision TEXT PRIMARY KEY, config_digest TEXT NOT NULL, zone TEXT NOT NULL,
 manage_port INTEGER NOT NULL CHECK(manage_port BETWEEN 1024 AND 65535 AND manage_port<>2019),
 view_port INTEGER NOT NULL CHECK(view_port BETWEEN 1024 AND 65535 AND view_port<>2019 AND view_port<>manage_port),
 tls TEXT NOT NULL CHECK(tls='dns01-cloudflare'), file_hash TEXT NOT NULL,
 operation_id TEXT NOT NULL REFERENCES operations(id));
CREATE TRIGGER drop_gateway_configs_unique BEFORE INSERT ON drop_gateway_configs WHEN EXISTS(SELECT 1 FROM drop_gateway_configs WHERE revision=NEW.revision) BEGIN SELECT RAISE(ABORT,'retained drop gateway revision'); END;
CREATE TRIGGER drop_gateway_configs_identity BEFORE UPDATE ON drop_gateway_configs BEGIN SELECT RAISE(ABORT,'immutable drop gateway configuration'); END;
CREATE TRIGGER drop_gateway_configs_retained BEFORE DELETE ON drop_gateway_configs BEGIN SELECT RAISE(ABORT,'retained drop gateway configuration'); END;
`

// ReadCommittedDropGatewayConfig selects one stable lifecycle/configuration
// snapshot. Enabled is only a routing expectation here, never a process proof.
func (s *Store) ReadCommittedDropGatewayConfig(ctx context.Context) (DropGatewayConfig, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DropGatewayConfig{}, err
	}
	defer func() { _ = tx.Rollback() }()
	head, err := readDropGatewayHead(ctx, tx)
	if err != nil {
		return DropGatewayConfig{}, err
	}
	if head.State == "disabled" {
		return DropGatewayConfig{}, ErrNotFound
	}
	if head.State != "enabled" {
		return DropGatewayConfig{}, ErrConflict
	}
	config, err := readDropGatewayConfig(ctx, tx, head.Revision)
	if errors.Is(err, ErrNotFound) {
		return DropGatewayConfig{}, ErrConflict
	}
	if err != nil {
		return DropGatewayConfig{}, err
	}
	return config, tx.Commit()
}
