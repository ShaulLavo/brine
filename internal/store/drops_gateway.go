package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ShaulLavo/brine/internal/drop"
)

type DropGatewayHead struct {
	Generation                                   uint64
	Digest, Revision, OperationID, State, BootID string
}

func readDropGatewayHead(ctx context.Context, q dataQuerier) (DropGatewayHead, error) {
	var h DropGatewayHead
	err := q.QueryRowContext(ctx, "SELECT generation,digest,revision,operation_id,state,COALESCE(ack_boot_id,'') FROM drop_gateway_heads ORDER BY generation DESC LIMIT 1").Scan(&h.Generation, &h.Digest, &h.Revision, &h.OperationID, &h.State, &h.BootID)
	if errors.Is(err, sql.ErrNoRows) {
		return h, ErrNotFound
	}
	return h, err
}

func enabledDropGateway(ctx context.Context, q dataQuerier, revision string) error {
	h, err := readDropGatewayHead(ctx, q)
	if err != nil {
		return err
	}
	if h.State != "enabled" || h.Revision != revision || h.BootID == "" {
		return ErrConflict
	}
	return nil
}

func (s *Store) ReadDropGatewayHead(ctx context.Context) (DropGatewayHead, error) {
	return readDropGatewayHead(ctx, s.db)
}

// RecordDropGatewayHead allocates a monotone desired generation. The digest and
// lifecycle row are metadata, not evidence of installed config or process I/O.
func (s *Store) RecordDropGatewayHead(ctx context.Context, operation, digestValue, state string) (DropGatewayHead, error) {
	if !digestPattern.MatchString(digestValue) {
		return DropGatewayHead{}, ErrInvalid
	}
	return dropWrite(ctx, s, func(tx *sql.Tx) (DropGatewayHead, error) {
		return recordDropGatewayHead(ctx, tx, operation, digestValue, state)
	})
}

func recordDropGatewayHead(ctx context.Context, tx *sql.Tx, operation, digestValue, state string) (DropGatewayHead, error) {
	p, _, err := admittedDropMutation(ctx, tx, operation)
	if err != nil {
		return DropGatewayHead{}, err
	}
	previous, err := readDropGatewayHead(ctx, tx)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return DropGatewayHead{}, err
	}
	if !dropGatewayTransition(previous.State, state) || !dropGatewayAction(p.Action, state) || previous.Generation >= 1<<63-1 {
		return DropGatewayHead{}, ErrConflict
	}
	if p.ResourceClass == drop.DropLocal && (previous.State != "enabled" || previous.Revision != p.GatewayRevision) {
		return DropGatewayHead{}, ErrConflict
	}
	h := DropGatewayHead{Generation: previous.Generation + 1, Digest: digestValue, Revision: p.GatewayRevision, OperationID: operation, State: state}
	_, err = tx.ExecContext(ctx, "INSERT INTO drop_gateway_heads(generation,digest,revision,operation_id,state) VALUES(?,?,?,?,?)", h.Generation, h.Digest, h.Revision, h.OperationID, h.State)
	return h, err
}

func dropGatewayAction(action drop.Action, state string) bool {
	if action == drop.GatewayEnable {
		return state == "enabling" || state == "enabled" || state == "recovery_required"
	}
	if action == drop.GatewayDisable {
		return state == "disabling" || state == "disabled" || state == "recovery_required"
	}
	return state == "enabled"
}

func dropGatewayTransition(from, to string) bool {
	switch from {
	case "":
		return to == "enabling"
	case "disabled":
		return to == "enabling"
	case "enabling":
		return to == "enabled" || to == "recovery_required"
	case "enabled":
		return to == "enabled" || to == "disabling" || to == "recovery_required"
	case "disabling":
		return to == "disabled" || to == "recovery_required"
	case "recovery_required":
		return to == "enabling" || to == "disabling" || to == "enabled" || to == "disabled"
	default:
		return false
	}
}

// AcknowledgeDropGatewayHead only records an exact current process response.
// The caller must prove that process and the drain before recording its ack.
// A replacement process must re-ack; old boot IDs prove nothing about it.
func (s *Store) AcknowledgeDropGatewayHead(ctx context.Context, generation uint64, digestValue, bootID string) error {
	if !dropVersion(generation) || !digestPattern.MatchString(digestValue) {
		return ErrInvalid
	}
	if _, err := drop.ParseOperationID(bootID); err != nil {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		h, e := readDropGatewayHead(ctx, tx)
		if e != nil {
			return false, e
		}
		if h.Generation != generation || h.Digest != digestValue {
			return false, ErrConflict
		}
		return true, dropChanged(tx.ExecContext(ctx, "UPDATE drop_gateway_heads SET ack_boot_id=?,ack_digest=? WHERE generation=? AND digest=?", bootID, digestValue, generation, digestValue))
	})
	return err
}

// Completion joins its retained acknowledged effect, not a later unrelated
// publication. Current serving admission still uses readDropGatewayHead.
func readDropGatewayEffectHead(ctx context.Context, q dataQuerier, generation uint64) (DropGatewayHead, error) {
	var h DropGatewayHead
	err := q.QueryRowContext(ctx, "SELECT generation,digest,revision,operation_id,state,COALESCE(ack_boot_id,'') FROM drop_gateway_heads WHERE generation=?", generation).Scan(&h.Generation, &h.Digest, &h.Revision, &h.OperationID, &h.State, &h.BootID)
	if errors.Is(err, sql.ErrNoRows) {
		return h, ErrNotFound
	}
	return h, err
}
