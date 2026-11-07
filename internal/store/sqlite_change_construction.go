package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

// RecordConstruction records only the durable construction.json observed by
// the genuine source. It never authorizes cleanup of an unknown creation gap.
func (j *SQLiteChangeJournal) RecordConstruction(ctx context.Context) (string, error) {
	return j.recordConstruction(ctx, false)
}
func (j *SQLiteChangeJournal) RecordConstructionDisposal(ctx context.Context) (string, error) {
	return j.recordConstruction(ctx, true)
}
func (j *SQLiteChangeJournal) recordConstruction(ctx context.Context, disposed bool) (string, error) {
	g := j.held
	if !g.live(j.store) {
		return "", ErrConflict
	}
	o, err := g.check(ctx, sqliteswap.StageIntent)
	if err != nil || o.Construction == nil {
		return "", errors.Join(ErrConflict, err)
	}
	tx, cancel, err := j.store.beginWrite(ctx)
	defer cancel()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	stage := sqliteswap.StageIntent
	_, input, err := readSQLiteChangeOperation(ctx, tx, g.operation)
	if err != nil {
		return "", err
	}
	if input.Disposition == sqliteswap.Abandon {
		stage = sqliteswap.AbandonIntent
	}
	state, err := j.appendable(ctx, tx, stage)
	if err != nil {
		return "", err
	}
	if err = joinSQLiteConstruction(state, *o.Construction, g.filename); err != nil {
		return "", err
	}
	var id string
	if disposed {
		id, err = insertSQLiteConstructionDisposal(ctx, tx, state, o)
	} else {
		id, err = insertSQLiteConstruction(ctx, tx, state, *o.Construction, g.filename)
	}
	if err != nil {
		return "", err
	}
	commitStage := sqliteswap.StageIntent
	if disposed || state.Events[len(state.Events)-1].Stage() == sqliteswap.AbandonIntent {
		commitStage = sqliteswap.AbandonIntent
	}
	return id, g.commit(ctx, tx, commitStage, o)
}
func joinSQLiteConstruction(state SQLiteChangeState, o sqliteswap.ConstructionObservation, filename data.DatabaseFilename) error {
	if state.Completion != nil || state.Candidate != nil {
		return ErrConflict
	}
	last := state.Events[len(state.Events)-1].Stage()
	if last != sqliteswap.StageIntent && last != sqliteswap.AbandonIntent {
		return ErrConflict
	}
	return joinSQLiteConstructionRecord(state, o, filename)
}
func joinSQLiteConstructionRecord(state SQLiteChangeState, o sqliteswap.ConstructionObservation, filename data.DatabaseFilename) error {
	r := o.Record
	if o.Validate(filename) != nil || r.OperationID != state.Attempt.OperationID || r.DatabaseID != state.Manifest.Facts.DatabaseID || r.BudgetSHA256 != changeBudgetHash(state.Manifest.Budget) || constructionAliasesSource(r, state.Source) {
		return ErrConflict
	}
	for _, e := range state.Events {
		if e.Stage() == sqliteswap.StageIntent && e.SHA256() == r.StageIntentSHA256 && e.Sequence() == r.StageIntentSequence {
			return nil
		}
	}
	return ErrConflict
}
func constructionAliasesSource(r sqliteswap.ConstructionRecord, source sqliteswap.BundleSeal) bool {
	inodes := map[uint64]bool{source.Directory.Inode: true, source.DB.Inode: true, source.WAL.Inode: true, source.SHM.Inode: true, source.Journal.Inode: true, source.Metadata.Inode: true}
	for _, l := range []sqliteprep.Location{r.StagedParent, r.StagedDirectory, r.InputParent, r.InputDirectory} {
		if l.Device != source.Directory.Device || l.MountID != source.Directory.MountID || l.UID != source.Directory.UID || l.GID != source.Directory.GID || inodes[l.Inode] {
			return true
		}
	}
	for _, member := range r.Members {
		if inodes[member.Inode] {
			return true
		}
	}
	return false
}
func insertSQLiteConstruction(ctx context.Context, tx *sql.Tx, state SQLiteChangeState, o sqliteswap.ConstructionObservation, filename data.DatabaseFilename) (string, error) {
	if o.State != sqliteswap.Constructing {
		return "", ErrConflict
	}
	raw, err := sqliteswap.EncodeConstructionRecord(o.Record, filename)
	if err != nil {
		return "", err
	}
	sha := sqliteHash(raw)
	var disposed int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_change_construction_disposals WHERE operation_id=? AND construction_sha256=?", state.Attempt.OperationID, sha).Scan(&disposed); err != nil || disposed != 0 {
		return "", errors.Join(ErrConflict, err)
	}
	var count int
	err = tx.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_change_constructions c WHERE c.operation_id=? AND c.sha256<>?", state.Attempt.OperationID, sha).Scan(&count)
	if err != nil || count != 0 {
		return "", errors.Join(ErrConflict, err)
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_constructions VALUES(?,?,?) ON CONFLICT DO NOTHING", state.Attempt.OperationID, sha, raw)
	return sha, err
}
func insertSQLiteConstructionDisposal(ctx context.Context, tx *sql.Tx, state SQLiteChangeState, o SQLiteChangeObservation) (string, error) {
	if o.Construction.State != sqliteswap.ConstructionDisposed || !sqliteswap.OriginalLiveWithoutStaging(o.Layout, o.Locations) {
		return "", ErrConflict
	}
	var raw []byte
	id := o.Construction.RecordSHA256
	err := tx.QueryRowContext(ctx, "SELECT canonical FROM data_sqlite_change_constructions WHERE operation_id=? AND sha256=?", state.Attempt.OperationID, id).Scan(&raw)
	if err != nil || sqliteHash(raw) != id {
		return "", errors.Join(ErrConflict, err)
	}
	proof := changeProof(o, sqliteswap.StageIntent)
	proof.Layout = sqliteswap.OriginalLive
	encoded, err := json.Marshal(proof)
	if err != nil {
		return "", err
	}
	sha := sqliteHash(encoded)
	if _, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_proofs VALUES(?,?,?) ON CONFLICT DO NOTHING", state.Attempt.OperationID, sha, encoded); err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO data_sqlite_change_construction_disposals VALUES(?,?,?) ON CONFLICT DO NOTHING", state.Attempt.OperationID, id, sha)
	return id, err
}

func readSQLiteConstruction(ctx context.Context, q dataQuerier, state SQLiteChangeState, id string) (sqliteswap.ConstructionRecord, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT canonical FROM data_sqlite_change_constructions WHERE operation_id=? AND sha256=?", state.Attempt.OperationID, id).Scan(&raw)
	if err != nil {
		return sqliteswap.ConstructionRecord{}, err
	}
	r, err := sqliteswap.DecodeConstructionRecord(raw, state.Database.Filename)
	if err != nil || sqliteHash(raw) != id {
		return r, &IntegrityError{}
	}
	return r, nil
}
func checkSQLiteConstructionStored(ctx context.Context, q dataQuerier, state SQLiteChangeState, o sqliteswap.ConstructionObservation, historical bool) error {
	r, err := readSQLiteConstruction(ctx, q, state, o.RecordSHA256)
	if err != nil || !sqliteSameJSON(r, o.Record) {
		return errors.Join(ErrConflict, err)
	}
	if o.State != sqliteswap.ConstructionDisposed {
		var disposed int
		err = q.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_change_construction_disposals WHERE operation_id=? AND construction_sha256=?", state.Attempt.OperationID, o.RecordSHA256).Scan(&disposed)
		if err != nil || !historical && disposed != 0 {
			return errors.Join(ErrConflict, err)
		}
		return nil
	}
	var sha string
	var raw []byte
	err = q.QueryRowContext(ctx, "SELECT p.sha256,p.canonical FROM data_sqlite_change_construction_disposals d JOIN data_sqlite_change_proofs p ON p.operation_id=d.operation_id AND p.sha256=d.proof_sha256 WHERE d.operation_id=? AND d.construction_sha256=?", state.Attempt.OperationID, o.RecordSHA256).Scan(&sha, &raw)
	if err != nil {
		return err
	}
	var p sqliteChangeProof
	if json.Unmarshal(raw, &p) != nil || sqliteHash(raw) != sha || p.Source != state.Source || p.Construction == nil || !sqliteSameJSON(*p.Construction, o) || p.Layout != sqliteswap.OriginalLive {
		return &IntegrityError{}
	}
	return nil
}
func qualifySQLiteConstruction(ctx context.Context, q dataQuerier, state SQLiteChangeState, o SQLiteChangeObservation, stage sqliteswap.Stage, historical bool) error {
	if o.Construction == nil {
		if stage == sqliteswap.Staged {
			return ErrConflict
		}
		return checkSQLiteConstructionAbsent(ctx, q, state, stage)
	}
	if err := joinSQLiteConstructionRecord(state, *o.Construction, state.Database.Filename); err != nil {
		return err
	}
	if err := checkSQLiteConstructionStored(ctx, q, state, *o.Construction, historical); err != nil {
		return err
	}
	if stage == sqliteswap.Staged {
		c := o.Construction
		if state.Candidate != nil || c.State != sqliteswap.ConstructionSealed || c.Child != sqliteswap.ConstructionChildDrained || o.Candidate == nil || o.Candidate.Directory != c.Record.StagedDirectory {
			return ErrConflict
		}
		return checkConstructionCandidate(*c, o.Candidate, state.Database.Filename)
	}
	if stage != sqliteswap.AbandonIntent && stage != sqliteswap.Abandoned {
		return ErrConflict
	}
	if err := joinSQLiteConstruction(state, *o.Construction, state.Database.Filename); err != nil {
		return err
	}
	if o.Construction.Child == sqliteswap.ConstructionChildRunning {
		return ErrConflict
	}
	if stage == sqliteswap.Abandoned && o.Construction.State != sqliteswap.ConstructionDisposed {
		return ErrConflict
	}
	return nil
}
func checkConstructionCandidate(c sqliteswap.ConstructionObservation, seal *sqliteswap.CandidateSeal, filename data.DatabaseFilename) error {
	for _, m := range c.Members {
		if m.Member.Area == sqliteswap.ConstructionStaged && m.Member.Name == string(filename) && m.Presence == sqliteswap.ConstructionPresent && m.Member.Inode == seal.DB.Inode && m.Member.Device == seal.DB.Device {
			return nil
		}
	}
	return ErrConflict
}
func constructionEffectiveLayout(o SQLiteChangeObservation) sqliteswap.LayoutState {
	layout := sqliteswap.Classify(o.Layout, o.Locations)
	if layout == sqliteswap.Conflict && o.Construction != nil && o.Candidate == nil && o.Construction.State != sqliteswap.ConstructionSealed && sqliteswap.OriginalLiveWithoutStaging(o.Layout, o.Locations) {
		return sqliteswap.OriginalLive
	}
	return layout
}

// ReadSQLiteChangeConstruction returns historical evidence, not a cleanup permit.
func (s *Store) ReadSQLiteChangeConstruction(ctx context.Context, operation, id string) (sqliteswap.ConstructionRecord, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return sqliteswap.ConstructionRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()
	state, err := readSQLiteChangeAttempt(ctx, tx, operation)
	if err != nil {
		return sqliteswap.ConstructionRecord{}, err
	}
	r, err := readSQLiteConstruction(ctx, tx, state, id)
	if err != nil {
		return r, err
	}
	return r, tx.Commit()
}

func checkSQLiteConstructionAbsent(ctx context.Context, q dataQuerier, state SQLiteChangeState, stage sqliteswap.Stage) error {
	if stage != sqliteswap.AbandonIntent && stage != sqliteswap.Abandoned || state.Candidate != nil {
		return nil
	}
	var count int
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM data_sqlite_change_constructions WHERE operation_id=?", state.Attempt.OperationID).Scan(&count)
	if err != nil || count != 0 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}
