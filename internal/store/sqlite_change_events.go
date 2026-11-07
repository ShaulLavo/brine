package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type sqliteChangeProof struct {
	Construction       *sqliteswap.ConstructionObservation `json:"construction,omitempty"`
	Budget             *SQLiteChangeBudgetObservation      `json:"budget,omitempty"`
	NewPrefix          *SQLiteChangePrefixObservation      `json:"new_prefix,omitempty"`
	LiveParent         sqliteswap.Parent                   `json:"live_parent"`
	StagedParent       sqliteswap.Parent                   `json:"staged_parent"`
	PreservedParent    sqliteswap.Parent                   `json:"preserved_parent"`
	Stage              sqliteswap.Stage                    `json:"stage"`
	Layout             sqliteswap.LayoutState              `json:"layout"`
	Source             sqliteswap.BundleSeal               `json:"source"`
	Candidate          *sqliteswap.CandidateSeal           `json:"candidate"`
	Schema             data.SQLiteSchemaObservation        `json:"schema"`
	Durability         SQLiteChangeDurability              `json:"durability"`
	ConstructionAbsent bool                                `json:"construction_absent"`
	UnitSHA256         string                              `json:"unit_sha256"`
	ObservedAt         time.Time                           `json:"observed_at"`
}

func changeProof(o SQLiteChangeObservation, stage sqliteswap.Stage) sqliteChangeProof {
	return sqliteChangeProof{Construction: o.Construction, Budget: o.Budget, NewPrefix: o.NewPrefix, LiveParent: o.Layout.LiveParent, StagedParent: o.Layout.StagedParent, PreservedParent: o.Layout.PreservedParent, Stage: stage, Layout: sqliteswap.Classify(o.Layout, o.Locations), Source: o.Source, Candidate: o.Candidate, Schema: o.CandidateSchema, Durability: o.Durability, ConstructionAbsent: o.ConstructionAbsent, UnitSHA256: o.UnitSHA256, ObservedAt: o.ObservedAt}
}
func (j *SQLiteChangeJournal) Intent(ctx context.Context, intent sqliteswap.Stage) (sqliteswap.Event, error) {
	return j.append(ctx, intent, true)
}
func (j *SQLiteChangeJournal) Settle(ctx context.Context, stage sqliteswap.Stage) (sqliteswap.Event, error) {
	if stage == sqliteswap.Completed || stage == sqliteswap.Abandoned {
		return sqliteswap.Event{}, ErrConflict
	}
	return j.append(ctx, stage, false)
}
func (j *SQLiteChangeJournal) append(ctx context.Context, stage sqliteswap.Stage, intent bool) (sqliteswap.Event, error) {
	if !j.held.live(j.store) {
		return sqliteswap.Event{}, ErrConflict
	}
	o, err := j.held.check(ctx, stage)
	if err != nil {
		return sqliteswap.Event{}, err
	}
	tx, cancel, err := j.store.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return sqliteswap.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()
	state, err := j.appendable(ctx, tx, stage)
	if err != nil {
		return sqliteswap.Event{}, err
	}
	if stage != sqliteswap.AbandonIntent && stage != sqliteswap.RevertIntent {
		if err = j.checkForward(ctx, tx, state, o, stage); err != nil {
			return sqliteswap.Event{}, err
		}
	}
	last := state.Events[len(state.Events)-1]
	var e sqliteswap.Event
	if intent && stage != sqliteswap.AbandonIntent {
		if err = validateSQLiteChangeIntent(state, o, stage); err != nil {
			return e, err
		}
		e, err = sqliteswap.RecordIntent(state.Attempt, last, stage, j.store.changeNow())
	} else {
		e, err = settleSQLiteChangeEvent(ctx, tx, state, o, stage, j.store.changeNow())
	}
	if err != nil {
		return e, err
	}
	if err = insertSQLiteChangeEvent(ctx, tx, state.Attempt, e); err != nil {
		return e, err
	}
	return e, j.held.commit(ctx, tx, stage, o)
}
func (j *SQLiteChangeJournal) appendable(ctx context.Context, q dataQuerier, stage sqliteswap.Stage) (SQLiteChangeState, error) {
	state, err := readSQLiteChangeAttempt(ctx, q, j.held.attempt)
	if err != nil || state.Completion != nil {
		return state, errors.Join(ErrConflict, err)
	}
	op, in, err := readSQLiteChangeOperation(ctx, q, j.held.operation)
	if err != nil || op.State != ops.Preflight || in.PlanID != state.Attempt.PlanID {
		return state, errors.Join(ErrConflict, err)
	}
	if op.ID != state.Attempt.OperationID {
		if (in.Disposition == sqliteswap.Abandon) != sqliteChangeAbandonStage(stage) {
			return state, ErrConflict
		}
		if err = checkSQLiteChangeResolver(ctx, q, op, in, state.Attempt.OperationID); err != nil {
			return state, err
		}
	}
	f := state.Manifest.Safety
	if err = checkSQLiteFence(ctx, q, data.QuiescenceFence{ID: f.FenceID, DatabaseID: state.Manifest.Facts.DatabaseID, IncarnationID: state.Manifest.Facts.IncarnationID, OperationID: f.FenceOwnerOpID}, data.FenceHeld); err != nil {
		return state, err
	}
	return state, nil
}
func settleSQLiteChangeEvent(ctx context.Context, tx *sql.Tx, state SQLiteChangeState, o SQLiteChangeObservation, stage sqliteswap.Stage, now time.Time) (sqliteswap.Event, error) {
	if stage == sqliteswap.Staged && (o.Candidate == nil || !o.Locations.Staged.IsCandidate(o.Layout.StagedParent, *o.Candidate)) {
		return sqliteswap.Event{}, ErrConflict
	}
	if err := qualifySQLiteConstruction(ctx, tx, state, o, stage, false); err != nil {
		return sqliteswap.Event{}, err
	}
	proof := changeProof(o, stage)
	proof.Layout = constructionEffectiveLayout(o)
	if err := validateSQLiteChangeProof(state, proof); err != nil {
		return sqliteswap.Event{}, err
	}
	raw, err := json.Marshal(proof)
	if err != nil || len(raw) > 65536 {
		return sqliteswap.Event{}, ErrInvalid
	}
	sha := sqliteHash(raw)
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_proofs VALUES(?,?,?)", state.Attempt.OperationID, sha, raw); err != nil {
		return sqliteswap.Event{}, err
	}
	last := state.Events[len(state.Events)-1]
	if stage == sqliteswap.AbandonIntent {
		return sqliteswap.RecordAbandon(state.Attempt, last, proof.Layout, sha, now)
	}
	return sqliteswap.Settle(state.Attempt, last, stage, sha, proof.Layout, now)
}
func validateSQLiteChangeProof(state SQLiteChangeState, p sqliteChangeProof) error {
	if p.Source != state.Source || p.Layout == sqliteswap.Conflict || p.Source.Validate() != nil || p.ObservedAt.IsZero() {
		return ErrConflict
	}
	if state.Candidate != nil && p.Candidate != nil && *state.Candidate != *p.Candidate {
		return ErrConflict
	}
	if p.Stage == sqliteswap.AbandonIntent {
		return nil
	}
	if p.Durability != SQLiteChangeSynced {
		return ErrConflict
	}
	if p.Stage == sqliteswap.Abandoned || p.Stage == sqliteswap.Reverted {
		return nil
	}
	if p.Candidate == nil || p.Candidate.Validate() != nil || p.Schema.State != data.VerifiedSchema || p.Schema.DatabaseID != state.Manifest.Facts.DatabaseID || p.Schema.Marker != state.Manifest.Destination.Marker || p.Schema.CatalogSHA256 != state.Manifest.Destination.CatalogSHA256 {
		return ErrConflict
	}
	if state.Candidate != nil && *state.Candidate != *p.Candidate {
		return ErrConflict
	}
	if p.Stage == sqliteswap.UnitsInstalled || p.Stage == sqliteswap.Completed {
		if !data.ValidCatalogHash(p.UnitSHA256) || !p.ConstructionAbsent {
			return ErrConflict
		}
	}
	return nil
}
func readSQLiteChangeProofs(ctx context.Context, q dataQuerier, state *SQLiteChangeState) error {
	for _, e := range state.Events {
		if e.Stage() == sqliteswap.Claimed || e.ProofSHA256() == "" {
			continue
		}
		if err := readSQLiteChangeEventProof(ctx, q, state, e); err != nil {
			return err
		}
	}
	return nil
}
func readSQLiteChangeEventProof(ctx context.Context, q dataQuerier, state *SQLiteChangeState, e sqliteswap.Event) error {
	var raw []byte
	if err := q.QueryRowContext(ctx, "SELECT canonical FROM data_sqlite_change_proofs WHERE operation_id=? AND sha256=?", state.Attempt.OperationID, e.ProofSHA256()).Scan(&raw); err != nil {
		return err
	}
	var proof sqliteChangeProof
	if len(raw) > 65536 || json.Unmarshal(raw, &proof) != nil || sqliteHash(raw) != e.ProofSHA256() || proof.Stage != e.Stage() || proof.Layout != e.Layout() || validateSQLiteChangeProof(*state, proof) != nil {
		return &IntegrityError{}
	}
	canonical, err := json.Marshal(proof)
	if err != nil || string(canonical) != string(raw) {
		return &IntegrityError{}
	}
	if proof.Construction != nil {
		view := *state
		view.Events = state.Events[:int(e.Sequence())-1]
		observed := SQLiteChangeObservation{Construction: proof.Construction, Candidate: proof.Candidate}
		if err = qualifySQLiteConstruction(ctx, q, view, observed, e.Stage(), true); err != nil {
			return err
		}
	}
	if proof.Stage == sqliteswap.Staged {
		state.Candidate = proof.Candidate
	}
	return nil
}

func (j *SQLiteChangeJournal) checkForward(ctx context.Context, tx *sql.Tx, state SQLiteChangeState, o SQLiteChangeObservation, stage sqliteswap.Stage) error {
	now := j.store.changeNow()
	prep, err := readSQLitePreparationCore(ctx, tx, state.Attempt.PreparationID)
	if err != nil || prep.point == nil || !prep.point.Stopped.Matches(o.Stopped) {
		return errors.Join(ErrConflict, err)
	}
	c, err := readSQLiteCurrent(ctx, tx, sqliteprep.Input{App: state.Manifest.Facts.App, DatabaseID: state.Manifest.Facts.DatabaseID}, now)
	if err != nil {
		return err
	}
	facts, _, err := projectSQLiteChangeFacts(ctx, tx, c, prep, now)
	facts.Facts.PolicySHA256 = state.Manifest.Facts.PolicySHA256
	if err != nil || facts.Facts != state.Manifest.Facts {
		return errors.Join(ErrConflict, err)
	}
	if _, err = currentSQLiteChangeAuthority(j.held.policy, state.Manifest, c, now); err != nil {
		return err
	}
	if err = admitSQLiteChangeBudget(state.Manifest, o, stage); err != nil {
		return err
	}
	if stage == sqliteswap.PreserveIntent {
		return checkSQLiteChangePrefix(ctx, tx, state.Manifest, o.NewPrefix, now)
	}
	return nil
}

func sqliteChangeAbandonStage(stage sqliteswap.Stage) bool {
	return stage == sqliteswap.AbandonIntent || stage == sqliteswap.RevertIntent || stage == sqliteswap.Reverted || stage == sqliteswap.Abandoned
}

func validateSQLiteChangeIntent(state SQLiteChangeState, o SQLiteChangeObservation, stage sqliteswap.Stage) error {
	layout := sqliteswap.Classify(o.Layout, o.Locations)
	if o.Source != state.Source || state.Candidate != nil && !sameChangeCandidate(state.Candidate, o.Candidate) {
		return ErrConflict
	}
	switch stage {
	case sqliteswap.StageIntent:
		if layout != sqliteswap.OriginalLive || o.Candidate != nil {
			return ErrConflict
		}
	case sqliteswap.PreserveIntent:
		if layout != sqliteswap.OriginalLive || o.Candidate == nil || !o.Locations.Staged.IsCandidate(o.Layout.StagedParent, *o.Candidate) {
			return ErrConflict
		}
	case sqliteswap.PromoteIntent, sqliteswap.RevertIntent:
		if layout != sqliteswap.OriginalPreserved {
			return ErrConflict
		}
	case sqliteswap.UnitsIntent:
		if layout != sqliteswap.TargetLive {
			return ErrConflict
		}
	default:
		return ErrConflict
	}
	return nil
}
