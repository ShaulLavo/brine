package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

type sqlitePreparationIdentityObserver interface {
	SQLitePreparationIdentity(context.Context) (*sqliteprep.SourceIdentityCapture, error)
}

// lockSQLitePreparationCommit follows the removal, mutation, physical-source
// order also used by release. Store transactions are never inside WithSource.
func lockSQLitePreparationCommit(hold *SQLiteSourceHold) func() {
	g := hold.guard
	if g.removal != nil {
		g.removal.commitMu.Lock()
	}
	g.commitMu.Lock()
	return func() {
		g.commitMu.Unlock()
		if g.removal != nil {
			g.removal.commitMu.Unlock()
		}
	}
}

func (j *SQLitePreparationJournal) completeIdentity(ctx context.Context, tx *sql.Tx, h sqliteprep.History, p sqliteprep.PreparedPoint, r sqliteprep.Receipt, held sqliteprep.StoppedSource) error {
	if !h.Intent.Scope.ReplicaCommitted {
		return nil
	}
	observer, ok := held.(sqlitePreparationIdentityObserver)
	var capture *sqliteprep.SourceIdentityCapture
	var err error
	if ok {
		capture, err = observer.SQLitePreparationIdentity(ctx)
		if err != nil {
			return err
		}
	}
	history, err := j.store.readSQLiteStorageHistory(ctx, tx, h.Intent.Scope.DatabaseID)
	if capture == nil && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrSQLiteStorageUnqualified)) {
		return nil
	}
	if err != nil {
		return err
	}
	if !ok {
		return ErrConflict
	}
	if capture == nil {
		return nil
	}
	if capture.ReleaseID != history.Placement.ReleaseID || capture.ReleaseSHA256 != history.Placement.ReleaseSHA256 || capture.QualificationSHA256 != history.QualificationSHA256 || capture.AllocationSHA256 != history.AllocationSHA256 {
		return ErrConflict
	}
	association, err := sqlitePreparationIdentityRecord(h.Intent, p, r, history, capture.Snapshot)
	if err != nil {
		return err
	}
	raw, err := association.CanonicalBytes()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO data_sqlite_preparation_identities VALUES(?,?,?,?,?,?,?)`, association.PreparationID, association.OperationID, association.DatabaseID, association.ReleaseID, association.QualificationSHA256, sqliteHash(raw), raw)
	return err
}

func sqlitePreparationIdentityRecord(i sqliteprep.Intent, p sqliteprep.PreparedPoint, r sqliteprep.Receipt, history data.SQLiteStorageHistory, snapshot sqliteprep.SourceIdentitySnapshot) (sqliteprep.SourceIdentity, error) {
	var out sqliteprep.SourceIdentity
	b, q, placement := history.Database, history.RootQualification, history.Placement
	scope := i.Scope
	if history.Validate() != nil || !snapshot.Matches(p.Stopped) || !scope.ReplicaCommitted || b.DatabaseID != scope.DatabaseID || b.IncarnationID != scope.IncarnationID || b.ReplicaBindingID != scope.BindingID || b.Name != scope.DatabaseName || placement.EpochID != scope.EpochID || q.App != scope.App || !sqliteIdentityCorresponds(q.Observation.BootID, snapshot.BootID, q.Observation.RootLocation, q.Observation.RootKey, snapshot.Roles[sqliteprep.SourceRoot]) || !sqliteIdentityCorresponds(placement.BootID, snapshot.BootID, placement.Directory, placement.Key, snapshot.Roles[sqliteprep.SourceDirectory]) || snapshot.CapturedAt.After(r.CompletedAt) {
		return out, ErrConflict
	}
	pointHash, err := sqliteprep.Fingerprint(p)
	if err != nil {
		return out, err
	}
	stoppedHash, err := sqliteprep.Fingerprint(p.Stopped)
	if err != nil {
		return out, err
	}
	receiptHash, err := sqliteprep.Fingerprint(r)
	if err != nil {
		return out, err
	}
	if r.Task != i.Task || r.PreparationID != p.PreparationID || r.PreparedSHA256 != pointHash || r.Fence != i.Fence || r.Outcome != sqliteprep.PreparedOutcome || r.SourcePointID != p.Source.Point.ID {
		return out, ErrConflict
	}
	out = sqliteprep.SourceIdentity{PreparationID: p.PreparationID, OperationID: i.Task.OperationID, App: scope.App, DatabaseID: scope.DatabaseID, IncarnationID: scope.IncarnationID, BindingID: scope.BindingID, EpochID: scope.EpochID, ReleaseID: placement.ReleaseID, ReleaseSHA256: placement.ReleaseSHA256, QualificationSHA256: history.QualificationSHA256, AllocationSHA256: history.AllocationSHA256, PreparedSHA256: pointHash, StoppedSHA256: stoppedHash, ReceiptSHA256: receiptHash, Snapshot: snapshot}
	return out, out.Validate()
}

func sqliteIdentityCorresponds(oldBoot, boot string, l data.SQLiteRootLocation, key data.SQLiteFileIdentity, role sqliteprep.SourceRoleIdentity) bool {
	current := data.SQLiteRootLocation(role.Location)
	return role.Key == key && current.Inode == l.Inode && current.UID == l.UID && current.GID == l.GID && current.Mode == l.Mode && (boot != oldBoot || current == l)
}

// ReadSQLitePreparationIdentity reads exact immutable history, including after
// head/policy/epoch changes. ErrNotFound means no association, not corruption.
// It never opens a source or re-observes identity keys.
func (s *Store) ReadSQLitePreparationIdentity(ctx context.Context, id string) (sqliteprep.SourceIdentity, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return sqliteprep.SourceIdentity{}, err
	}
	defer func() { _ = tx.Rollback() }()
	out, err := readSQLitePreparationIdentity(ctx, tx, id)
	if err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func readSQLitePreparationIdentity(ctx context.Context, tx *sql.Tx, id string) (sqliteprep.SourceIdentity, error) {
	var operation, database, release, qualification, hash string
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT operation_id,database_id,release_id,qualification_sha256,sha256,canonical FROM data_sqlite_preparation_identities WHERE preparation_id=?`, id).Scan(&operation, &database, &release, &qualification, &hash, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sqliteprep.SourceIdentity{}, ErrNotFound
	}
	if err != nil {
		return sqliteprep.SourceIdentity{}, err
	}
	out, err := sqliteprep.DecodeSourceIdentity(raw)
	if err != nil || sqliteHash(raw) != hash || out.PreparationID != id || out.OperationID != operation || string(out.DatabaseID) != database || out.ReleaseID != release || out.QualificationSHA256 != qualification {
		return out, &IntegrityError{}
	}
	if err = validateSQLitePreparationIdentity(ctx, tx, out); err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, &IntegrityError{}
	}
	return out, nil
}

func validateSQLitePreparationIdentity(ctx context.Context, tx *sql.Tx, out sqliteprep.SourceIdentity) error {
	prev, err := readSQLitePreparation(ctx, tx, out.PreparationID)
	if err != nil || prev.point == nil {
		return errors.Join(ErrConflict, err)
	}
	op, _, err := readSQLiteOperation(ctx, tx, prev.intent.Task)
	if err != nil {
		return err
	}
	receipt, err := readSQLiteSuccess(ctx, tx, op, prev.intent.Task)
	if err != nil {
		return err
	}
	history, err := sqlitePreparationIdentityHistory(ctx, tx, out)
	if err != nil {
		return err
	}
	if err = sqlitePreparationIdentityDeclaration(ctx, tx, prev.intent, history); err != nil {
		return err
	}
	expected, err := sqlitePreparationIdentityRecord(prev.intent, *prev.point, receipt, history, out.Snapshot)
	if err != nil || expected != out {
		return errors.Join(ErrConflict, err)
	}
	return nil
}

func sqlitePreparationIdentityHistory(ctx context.Context, q dataQuerier, out sqliteprep.SourceIdentity) (data.SQLiteStorageHistory, error) {
	var h data.SQLiteStorageHistory
	release, err := readRelease(ctx, q, out.App, out.ReleaseID)
	if err != nil {
		return h, err
	}
	qualification, err := readSQLiteRootQualification(ctx, q, out.ReleaseID, out.DatabaseID)
	if err != nil || qualification.App != out.App || qualification.PlanID != release.PlanID {
		return h, errors.Join(ErrConflict, err)
	}
	if err = sqliteReleasedQualification(ctx, q, release, qualification); err != nil {
		return h, err
	}

	binding, err := sqliteRootBinding(ctx, q, out.DatabaseID, out.App)
	if err != nil {
		return h, err
	}
	allocation, err := sqliteRootOriginalAllocation(ctx, q, out.DatabaseID)
	if err != nil || allocation == nil {
		return h, errors.Join(ErrConflict, err)
	}
	_, releaseRaw, err := normalizeRelease(release)
	if err != nil {
		return h, err
	}
	raw, err := qualification.CanonicalBytes()
	if err != nil {
		return h, err
	}
	allocated, err := json.Marshal(allocation)
	if err != nil {
		return h, err
	}
	o := qualification.Observation
	h = data.SQLiteStorageHistory{Database: binding, OriginalAllocation: *allocation, AllocationSHA256: sqliteHash(allocated), RootQualification: qualification, QualificationSHA256: sqliteHash(raw), Placement: data.SQLiteStoragePlacement{BindingID: out.BindingID, EpochID: out.EpochID, ReleaseID: release.ID, ReleaseSHA256: sqliteHash(releaseRaw), Origin: data.SQLiteStorageReleaseBaseline, OriginSHA256: sqliteHash(raw), BasisSHA256: sqliteHash(allocated), Directory: o.Directory, Key: o.DirectoryKey, BootID: o.BootID}}
	return h, h.Validate()
}

func sqlitePreparationIdentityDeclaration(ctx context.Context, q *sql.Tx, i sqliteprep.Intent, h data.SQLiteStorageHistory) error {
	_, desired, err := loadPlan(ctx, q, h.RootQualification.PlanID)
	if err != nil {
		return err
	}
	replica, err := readSQLiteRetainedReplica(ctx, q, i.Scope)
	if err != nil {
		return err
	}
	c := sqliteCurrent{scope: i.Scope, permit: ReplicaPermit{Database: h.Database, Replica: replica}}
	declaration, err := c.declaration(ctx, q, desired)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(declaration)
	if err != nil || sqliteHash(raw) != i.Scope.DeclarationSHA256 {
		return errors.Join(ErrConflict, err)
	}
	return nil
}
