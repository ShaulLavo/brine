package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
)

// PersistentPreparationBasis is comparison evidence derived from owned journal
// segments. Only Store constructs it; absence of a result row never selects it.
type PersistentPreparationBasis struct {
	producer    string
	intent      ops.Event
	latest      ops.StepPayload
	attempts    int
	preparation ops.StepPayload
}

func (b PersistentPreparationBasis) Attempted() bool             { return b.producer != "" }
func (b PersistentPreparationBasis) ProducerOperationID() string { return b.producer }
func (b PersistentPreparationBasis) IntentSequence() uint64      { return b.intent.Sequence }

// RequiresCursorContinuation is derived history, never a caller-selected mode.
func (b PersistentPreparationBasis) RequiresCursorContinuation() bool { return b.attempts > 1 }

func (b PersistentPreparationBasis) IntentSHA256() string {
	if !b.Attempted() {
		return ""
	}
	return sqliteHash(b.intent.Payload)
}

// ReadPersistentPreparationBasis authenticates the live caller without locks,
// probes or writes. Historical qualification readers use the immutable join.
func (s *Store) ReadPersistentPreparationBasis(ctx context.Context, execution data.PersistentExecution, p plan.Plan, d policy.Desired) (PersistentPreparationBasis, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PersistentPreparationBasis{}, err
	}
	defer func() { _ = tx.Rollback() }()
	b, err := persistentPreparationBasis(ctx, tx, execution, p, d, true)
	if err != nil {
		return b, err
	}
	return b, tx.Commit()
}

func persistentPreparationBasis(ctx context.Context, q dataQuerier, execution data.PersistentExecution, p plan.Plan, d policy.Desired, live bool) (PersistentPreparationBasis, error) {
	var b PersistentPreparationBasis
	chain, err := persistentExecutionChain(ctx, q, execution, live)
	if err != nil {
		return b, err
	}
	saved, wanted, err := loadPlan(ctx, q, chain[0].PlanID)
	if err != nil {
		return b, err
	}
	supplied, err := p.CanonicalBytes()
	if err != nil {
		return b, err
	}
	canonical, err := saved.CanonicalBytes()
	if err != nil {
		return b, err
	}
	desired, err := d.CanonicalBytes()
	if err != nil {
		return b, err
	}
	expected, err := wanted.CanonicalBytes()
	if err != nil {
		return b, err
	}
	if !bytes.Equal(supplied, canonical) || !bytes.Equal(desired, expected) || chain[0].App != p.App || !sqliteRootProducingPlan(p) || len(p.Conflicts) != 0 || p.Managed != nil || p.Runtime == nil || d.Runtime == nil || *p.Runtime != *d.Runtime {
		return b, ErrConflict
	}
	var parent []ops.Event
	for _, op := range slices.Backward(chain) {
		events, err := persistentOwnedEvents(ctx, q, op, parent)
		if err != nil {
			return b, err
		}
		own := events[len(parent):]
		b, err = persistentPreparationIntent(b, op, own)
		if err != nil {
			return b, err
		}
		parent = events
	}
	return b, nil
}

func persistentExecutionChain(ctx context.Context, q dataQuerier, e data.PersistentExecution, live bool) ([]Operation, error) {
	if !e.Valid() {
		return nil, ErrInvalid
	}
	chain := []Operation{}
	id := e.ExecutingOperationID
	for range 64 {
		if slices.ContainsFunc(chain, func(op Operation) bool { return op.ID == id }) {
			return nil, ErrConflict
		}
		op, err := sqliteRootOperation(ctx, q, id)
		if err != nil {
			return nil, err
		}
		if op.SecretRef != "" || op.Requester == "" || op.Kind != ops.Deploy && op.Kind != ops.Resolve {
			return nil, ErrConflict
		}
		if len(chain) == 0 && live && op.State.IsTerminal() {
			return nil, ErrConflict
		}
		if len(chain) > 0 && (op.State != ops.RecoveryRequired || op.PlanID != chain[0].PlanID || op.App != chain[0].App || op.Requester != chain[0].Requester) {
			return nil, ErrConflict
		}
		chain = append(chain, op)
		if op.Kind == ops.Deploy {
			return persistentExecutionRoot(ctx, q, e, chain, live)
		}
		if op.RecoveryOf == "" {
			return nil, ErrConflict
		}
		id = op.RecoveryOf
	}
	return nil, ErrConflict
}

func persistentExecutionRoot(ctx context.Context, q dataQuerier, e data.PersistentExecution, chain []Operation, live bool) ([]Operation, error) {
	root := chain[len(chain)-1]
	if root.ID != e.SourceOperationID || root.RecoveryOf != "" {
		return nil, ErrConflict
	}
	if !live {
		return chain, nil
	}
	if err := persistentExecutionFamily(ctx, q, root.ID, chain); err != nil {
		return nil, err
	}
	return chain, nil
}

func persistentExecutionFamily(ctx context.Context, q dataQuerier, root string, chain []Operation) error {
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE family(id,state,depth) AS (
 SELECT id,state,0 FROM operations WHERE id=? UNION ALL
 SELECT o.id,o.state,f.depth+1 FROM operations o JOIN family f ON o.recovery_of=f.id WHERE f.depth<64
 ) SELECT id,state,depth FROM family LIMIT 4097`, root)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var id string
		var state ops.State
		var depth int
		if err := rows.Scan(&id, &state, &depth); err != nil {
			return err
		}
		count++
		selected := slices.ContainsFunc(chain, func(op Operation) bool { return op.ID == id })
		if count > 4096 || depth >= 64 || !selected && state != ops.Failed {
			return ErrConflict
		}
	}
	return rows.Err()
}

func persistentOwnedEvents(ctx context.Context, q dataQuerier, op Operation, parent []ops.Event) ([]ops.Event, error) {
	if op.Kind == ops.Resolve {
		if err := persistentResolutionPrefix(ctx, q, op, parent); err != nil {
			return nil, err
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT seq,kind,state,payload,created_at FROM events WHERE operation_id=? AND kind IN ('step','secret_version') ORDER BY seq LIMIT 4097`, op.ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	events := []ops.Event{}
	for rows.Next() {
		var event ops.Event
		var timestamp string
		if err := rows.Scan(&event.Sequence, &event.Kind, &event.State, &event.Payload, &timestamp); err != nil {
			return nil, err
		}
		if err := persistentEventTime(&event, timestamp); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(events) > 4096 || len(events) < len(parent) {
		return nil, ErrConflict
	}
	return events, nil
}

func persistentResolutionPrefix(ctx context.Context, q dataQuerier, op Operation, parent []ops.Event) error {
	rows, err := q.QueryContext(ctx, `SELECT kind,state,payload FROM events WHERE operation_id=? ORDER BY seq LIMIT ?`, op.ID, len(parent)+1)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	index := -1
	for rows.Next() {
		var event ops.Event
		if err := rows.Scan(&event.Kind, &event.State, &event.Payload); err != nil {
			return err
		}
		if err := persistentCopiedEvent(op, event, parent, index); err != nil {
			return err
		}
		index++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if index != len(parent) {
		return ErrConflict
	}
	return nil
}

func persistentCopiedEvent(op Operation, event ops.Event, parent []ops.Event, index int) error {
	if ops.ValidateEvent(event) != nil {
		return ErrConflict
	}
	if index == -1 {
		var receipt ops.ResolutionPayload
		if event.Kind != "resolution" || json.Unmarshal(event.Payload, &receipt) != nil || receipt.OperationID != op.RecoveryOf {
			return ErrConflict
		}
		return nil
	}
	old := parent[index]
	if event.Kind != old.Kind || event.State != old.State || !bytes.Equal(event.Payload, old.Payload) {
		return ErrConflict
	}
	return nil
}

type persistentIntentScan struct {
	basis   PersistentPreparationBasis
	intents int
	last    string
}

func persistentPreparationIntent(b PersistentPreparationBasis, op Operation, own []ops.Event) (PersistentPreparationBasis, error) {
	scan := persistentIntentScan{basis: b}
	for _, event := range own {
		if event.Kind != "step" {
			continue
		}
		var step ops.StepPayload
		if json.Unmarshal(event.Payload, &step) != nil {
			return scan.basis, ErrConflict
		}
		if err := scan.accept(op, event, step); err != nil {
			return scan.basis, err
		}
	}
	return scan.basis, nil
}

func (s *persistentIntentScan) accept(op Operation, event ops.Event, step ops.StepPayload) error {
	if s.basis.producer == op.ID {
		s.basis.latest = step
	}
	if step.Step != "prepare_data" {
		return nil
	}
	if step.Outcome == "intent" && s.basis.preparation.Outcome == "completed" {
		return ErrConflict
	}
	if step.Outcome == "intent" && s.intents > 0 && s.last != "intent" && s.last != "unknown" {
		return ErrConflict
	}
	if step.Outcome == "intent" {
		s.intents++
	}
	if s.intents == 0 {
		return s.settleInherited(op, step)
	}
	s.basis.preparation = step
	s.last = step.Outcome
	if s.basis.Attempted() && s.basis.producer != op.ID {
		return nil
	}
	if step.Outcome == "intent" && event.CreatedAt.Before(op.CreatedAt) {
		return ErrConflict
	}
	if step.Outcome == "intent" && s.intents == 1 {
		s.basis.producer, s.basis.intent = op.ID, event
	}
	if step.Outcome == "intent" {
		s.basis.attempts++
	}
	s.basis.latest = step
	return nil
}

func (s *persistentIntentScan) settleInherited(op Operation, step ops.StepPayload) error {
	previous := s.basis.preparation.Outcome
	if !s.basis.Attempted() || s.basis.producer == op.ID || (previous != "intent" && previous != "unknown") || (step.Outcome != "completed" && step.Outcome != "unknown") {
		return ErrConflict
	}
	s.basis.preparation = step
	return nil
}

func persistentEventTime(event *ops.Event, timestamp string) error {
	at, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil || ops.ValidateEvent(*event) != nil {
		return ErrConflict
	}
	event.CreatedAt = at
	return nil
}
