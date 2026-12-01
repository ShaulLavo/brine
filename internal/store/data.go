package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"strconv"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
)

type DataReservation struct {
	Proposed    *data.AllocationProposal
	App         string
	PolicyHash  string
	Database    data.SQLiteDatabase
	Destination data.Destination
}
type ReservedDatabase struct {
	Database data.SQLiteDatabaseBinding
	Replica  data.ReplicaBinding
}
type ReplicaPermit struct {
	DBPath               string                     `json:"db_path"`
	SocketPath           string                     `json:"socket_path"`
	ConfigPath           string                     `json:"config_path"`
	CredentialPath       string                     `json:"credential_path"`
	LifetimeLockPath     string                     `json:"lifetime_lock_path"`
	FenceState           string                     `json:"fence_state"`
	DestinationOwnership string                     `json:"destination_ownership"`
	SourceSettled        bool                       `json:"source_settled"`
	Database             data.SQLiteDatabaseBinding `json:"database"`
	Replica              data.ReplicaBinding        `json:"replica"`
	Fences               []data.QuiescenceFence     `json:"fences"`
}

func (p ReplicaPermit) AllowsReplica(binding data.ReplicaBindingID, epoch data.ReplicaEpochID, configSHA256 string) bool {
	if !p.StartupIdentity().Allows(data.EngineSQLite) || !p.Replica.Committed || p.Replica.BindingID != binding || p.Replica.EpochID != epoch || p.Replica.ConfigSHA256 != configSHA256 || !digestPattern.MatchString("sha256:"+configSHA256) || p.Database.DatabaseID != p.Replica.DatabaseID || p.Database.ReplicaBindingID != binding || p.Fences == nil {
		return false
	}
	for _, f := range p.Fences {
		if f.DatabaseID != p.Database.DatabaseID || f.IncarnationID != p.Database.IncarnationID || (f.State != data.FenceHeld && f.State != data.FenceReleased) || f.State == data.FenceHeld {
			return false
		}
	}
	return true
}

func (p ReplicaPermit) StartupIdentity() data.StartupIdentity {
	return data.StartupIdentity{Engine: data.EngineSQLite, IncarnationID: p.Database.IncarnationID, DatabaseID: p.Database.DatabaseID, BindingID: p.Replica.BindingID, EpochID: p.Replica.EpochID, Fence: data.StartupFenceState(p.FenceState), Ownership: data.DestinationOwnership(p.DestinationOwnership), SourceSettled: p.SourceSettled}
}

// ReserveDatabase allocates identities exactly once. The caller holds the host
// mutation lock after rechecking root/filesystem/destination admission against
// the current policy. Policy hashes belong to append-only admission records,
// never immutable incarnation identity. This grants no startup permission.
func (s *Store) ReserveDatabase(ctx context.Context, req DataReservation) (ReservedDatabase, error) {
	if req.App == "" || len(req.App) > 63 || !digestPattern.MatchString(req.PolicyHash) || req.Database.Validate() != nil || req.Destination.Validate() != nil || req.Database.BackupDestination != req.Destination.Reference {
		return ReservedDatabase{}, ErrInvalid
	}
	if req.Proposed != nil && !req.Proposed.Valid(req.Database, req.Destination) {
		return ReservedDatabase{}, ErrInvalid
	}
	var reserved ReservedDatabase
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var err error
		reserved, err = reserveDatabaseTx(ctx, tx, req)
		return err
	})
	if err != nil {
		return ReservedDatabase{}, err
	}
	return reserved, nil
}

func ensureActiveApp(ctx context.Context, tx *sql.Tx, app string, preferred data.AppIncarnationID) (data.AppIncarnationID, error) {
	if !validAppName(app) || preferred != "" && !data.ValidID(string(preferred)) {
		return "", ErrInvalid
	}
	var id data.AppIncarnationID
	err := tx.QueryRowContext(ctx, "SELECT id FROM apps WHERE name=? AND retired_at IS NULL", app).Scan(&id)
	if err == nil {
		if !data.ValidID(string(id)) || preferred != "" && preferred != id {
			return "", ErrConflict
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if preferred == "" {
		generated, err := data.NewID()
		if err != nil {
			return "", err
		}
		preferred = data.AppIncarnationID(generated)
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO apps(id,name) VALUES(?,?)", preferred, app)
	return preferred, err
}

func reserveDatabaseTx(ctx context.Context, tx *sql.Tx, req DataReservation) (ReservedDatabase, error) {
	var preferred data.AppIncarnationID
	if req.Proposed != nil {
		preferred = req.Proposed.Database.IncarnationID
	}
	incarnation, err := ensureActiveApp(ctx, tx, req.App, preferred)
	if err != nil {
		return ReservedDatabase{}, err
	}
	var id data.DatabaseID
	err = tx.QueryRowContext(ctx, "SELECT id FROM databases WHERE app_id=? AND name=?", incarnation, req.Database.Name).Scan(&id)
	if err == nil {
		return reconcileReservation(ctx, tx, id, req)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ReservedDatabase{}, err
	}
	var proposal data.AllocationProposal
	if req.Proposed != nil {
		proposal = *req.Proposed
	} else {
		proposal, err = data.NewAllocationProposal(req.Database, req.Destination, incarnation)
		if err != nil {
			return ReservedDatabase{}, err
		}
	}
	return insertDatabase(ctx, tx, req.PolicyHash, proposal)
}

func reconcileReservation(ctx context.Context, tx *sql.Tx, id data.DatabaseID, req DataReservation) (ReservedDatabase, error) {
	record, err := readSQLiteDatabase(ctx, tx, id)
	if err != nil {
		return ReservedDatabase{}, err
	}
	db, replica := record.database, record.replica
	if db.Root != req.Database.PersistentRoot || db.MountPath != req.Database.MountPath || db.Filename != req.Database.Filename || replica.Destination != req.Destination {
		return ReservedDatabase{}, ErrConflict
	}
	if req.Proposed != nil && (req.Proposed.Database != db || req.Proposed.Replica != replica) {
		return ReservedDatabase{}, ErrConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE databases SET policy_hash=? WHERE id=? AND policy_hash<>?", req.PolicyHash, id, req.PolicyHash); err != nil {
		return ReservedDatabase{}, err
	}
	return ReservedDatabase{Database: db, Replica: replica}, nil
}

func insertDatabase(ctx context.Context, tx *sql.Tx, policyHash string, p data.AllocationProposal) (ReservedDatabase, error) {
	db, replica := p.Database, p.Replica
	destination := replica.Destination
	reserved := ReservedDatabase{Database: db, Replica: replica}
	if err := checkDestinationOwner(ctx, tx, destination.Endpoint, destination.Bucket, replica.RemotePrefix, replica.BindingID); err != nil {
		return ReservedDatabase{}, err
	}
	dbBody, err := json.Marshal(db)
	if err != nil {
		return ReservedDatabase{}, err
	}
	replicaBody, err := json.Marshal(replica)
	if err != nil {
		return ReservedDatabase{}, err
	}
	definitions, err := json.Marshal(map[string]string{data.EmptyMarker: data.EmptyCatalogSHA256})
	if err != nil {
		return ReservedDatabase{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO databases
        (id,app_id,name,policy_hash,binding_id,epoch_id,endpoint,bucket,prefix,binding,replica,definitions)
        VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, db.DatabaseID, db.IncarnationID, db.Name, policyHash, replica.BindingID,
		replica.EpochID, destination.Endpoint, destination.Bucket, replica.RemotePrefix, dbBody, replicaBody, definitions)
	return reserved, err
}

type dataQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkDestinationOwner(ctx context.Context, q dataQuerier, endpoint, bucket, prefix string, owner data.ReplicaBindingID) error {
	var conflict bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM databases
        WHERE endpoint=? AND bucket=? AND binding_id<>?
          AND (substr(?,1,length(prefix))=prefix OR substr(prefix,1,length(?))=?))`,
		endpoint, bucket, owner, prefix, prefix, prefix).Scan(&conflict)
	if err != nil {
		return err
	}
	if conflict {
		return ErrConflict
	}
	return nil
}
func (s *Store) CheckReplicaDestinationOwner(ctx context.Context, endpoint, bucket, prefix string, owner data.ReplicaBindingID) error {
	if !data.ValidID(string(owner)) || prefix == "" {
		return ErrInvalid
	}
	return checkDestinationOwner(ctx, s.db, endpoint, bucket, prefix, owner)
}

type sqliteDatabaseRecord struct {
	app        string
	archive    data.ArchiveID
	retired    bool
	database   data.SQLiteDatabaseBinding
	replica    data.ReplicaBinding
	fence      *data.QuiescenceFence
	policyHash string
}

func readSQLiteDatabase(ctx context.Context, q dataQuerier, id data.DatabaseID) (sqliteDatabaseRecord, error) {
	var record sqliteDatabaseRecord
	var body, replica []byte
	var incarnation data.AppIncarnationID
	var name data.DatabaseName
	var binding data.ReplicaBindingID
	var epoch data.ReplicaEpochID
	var endpoint, bucket, prefix string
	var fenceID, fenceOwner sql.NullString
	err := q.QueryRowContext(ctx, `SELECT a.name,a.id,a.retired_at IS NOT NULL,COALESCE(a.archive_id,''),
        d.name,d.binding_id,d.epoch_id,d.endpoint,d.bucket,d.prefix,
        d.binding,d.replica,d.fence_id,d.fence_owner,d.policy_hash
        FROM databases d JOIN apps a ON a.id=d.app_id WHERE d.id=?`, id).
		Scan(&record.app, &incarnation, &record.retired, &record.archive, &name, &binding, &epoch, &endpoint, &bucket, &prefix,
			&body, &replica, &fenceID, &fenceOwner, &record.policyHash)
	if errors.Is(err, sql.ErrNoRows) {
		return record, ErrNotFound
	}
	if err != nil {
		return record, err
	}
	if !decodePointRecord(body, &record.database) || !decodePointRecord(replica, &record.replica) {
		return record, &IntegrityError{}
	}
	d, r := record.database, record.replica
	if d.DatabaseID != id || d.IncarnationID != incarnation || d.Name != name || d.ReplicaBindingID != binding || r.DatabaseID != id || r.BindingID != binding || r.EpochID != epoch || r.RemotePrefix != prefix || r.Destination.Endpoint != endpoint || r.Destination.Bucket != bucket || !digestPattern.MatchString(record.policyHash) {
		return record, &IntegrityError{}
	}
	relative, err := data.RelativeDirectory(incarnation, id)
	if err != nil || relative != d.RelativeDirectory {
		return record, &IntegrityError{}
	}
	wantPrefix, err := data.RemotePrefix(r.Destination.BasePrefix, incarnation, id, epoch)
	if err != nil || wantPrefix != prefix {
		return record, &IntegrityError{}
	}
	if fenceID.Valid != fenceOwner.Valid || fenceID.Valid && (!data.ValidID(fenceID.String) || fenceOwner.String == "") {
		return record, &IntegrityError{}
	}
	if fenceID.Valid {
		record.fence = &data.QuiescenceFence{ID: data.FenceID(fenceID.String), OperationID: fenceOwner.String,
			DatabaseID: id, IncarnationID: incarnation, State: data.FenceHeld}
	}
	return record, nil
}

func (record sqliteDatabaseRecord) permit() ReplicaPermit {
	d, r := record.database, record.replica
	permit := ReplicaPermit{
		Database: d, Replica: r, DBPath: path.Join(string(d.Root), d.RelativeDirectory, string(d.Filename)),
		SocketPath: r.SocketFile, ConfigPath: r.ConfigFile, CredentialPath: r.CredentialFile, LifetimeLockPath: r.LifetimeLockFile,
		FenceState: "unfenced", Fences: []data.QuiescenceFence{}, DestinationOwnership: "local",
		SourceSettled: r.Committed && !record.retired,
	}
	if record.fence != nil {
		permit.FenceState = "held"
		permit.Fences = append(permit.Fences, *record.fence)
	}
	return permit
}

func readReplicaPermit(ctx context.Context, q dataQuerier, id data.DatabaseID) (ReplicaPermit, error) {
	record, err := readSQLiteDatabase(ctx, q, id)
	if err != nil {
		return ReplicaPermit{}, err
	}
	return record.permit(), nil
}

// ReadReplicaPermit reads one consistent snapshot without taking the host lock.
// Missing, unreadable or uncommitted state is never an affirmative permit.
func (s *Store) ReadReplicaPermit(ctx context.Context, id data.DatabaseID) (ReplicaPermit, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ReplicaPermit{}, err
	}
	defer tx.Rollback()
	p, err := readReplicaPermit(ctx, tx, id)
	if err != nil {
		return p, err
	}
	if err = s.validateReplicaPermit(ctx, tx, p); err != nil {
		return p, err
	}
	return p, tx.Commit()
}

// CommitReplicaBinding appends activation evidence under the host mutation lock.
// Destination, database and epoch identities cannot change through this API.
func (s *Store) CommitReplicaBinding(ctx context.Context, b data.ReplicaBinding) error {
	if !digestPattern.MatchString("sha256:"+b.ConfigSHA256) || !digestPattern.MatchString("sha256:"+b.UnitSHA256) || b.CredentialVersion == 0 || !data.ValidRoot(b.CredentialFile) {
		return ErrInvalid
	}
	sum := sha256.Sum256([]byte(b.ConfigContent))
	if len(b.ConfigContent) == 0 || len(b.ConfigContent) > 65536 || hex.EncodeToString(sum[:]) != b.ConfigSHA256 {
		return ErrInvalid
	}
	expectedDir := path.Join(s.dir, "replication", string(b.BindingID))
	if b.ConfigFile != path.Join(expectedDir, "configs", b.ConfigSHA256+".yml") || b.SocketFile != path.Join(expectedDir, "control.sock") || b.LifetimeLockFile != path.Join(s.dir, "replica-locks", string(b.BindingID)+".lock") || b.CredentialFile != path.Join(s.dir, "credentials", "s3", b.Destination.CredentialRef, "v"+strconv.FormatUint(b.CredentialVersion, 10)+".env") {
		return ErrInvalid
	}
	b.Committed = true
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return commitReplicaBinding(ctx, tx, b)
	})
}

func commitReplicaBinding(ctx context.Context, tx *sql.Tx, binding data.ReplicaBinding) error {
	record, err := readSQLiteDatabase(ctx, tx, binding.DatabaseID)
	if err != nil {
		return err
	}
	original := record.replica
	if record.retired || record.fence != nil || original.BindingID != binding.BindingID || original.EpochID != binding.EpochID || original.RemotePrefix != binding.RemotePrefix || original.Destination != binding.Destination {
		return ErrConflict
	}
	if original == binding {
		return nil
	}
	body, err := json.Marshal(binding)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE databases SET replica=?,credential_version=? WHERE id=?",
		body, binding.CredentialVersion, binding.DatabaseID)
	return err
}

func (s *Store) HoldDataFence(ctx context.Context, id data.DatabaseID, operation string) (data.QuiescenceFence, error) {
	if operation == "" || len(operation) > 128 {
		return data.QuiescenceFence{}, ErrInvalid
	}
	var fence data.QuiescenceFence
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var err error
		fence, err = holdDataFenceTx(ctx, tx, id, operation)
		return err
	})
	if err != nil {
		return data.QuiescenceFence{}, err
	}
	return fence, nil
}

func holdDataFenceTx(ctx context.Context, tx *sql.Tx, id data.DatabaseID, operation string) (data.QuiescenceFence, error) {
	record, err := readSQLiteDatabase(ctx, tx, id)
	if err != nil {
		return data.QuiescenceFence{}, err
	}
	if record.retired {
		return data.QuiescenceFence{}, ErrConflict
	}
	if record.fence != nil {
		if record.fence.OperationID != operation {
			return data.QuiescenceFence{}, ErrConflict
		}
		return *record.fence, nil
	}
	rawID, err := data.NewID()
	if err != nil {
		return data.QuiescenceFence{}, err
	}
	f := data.QuiescenceFence{ID: data.FenceID(rawID), DatabaseID: id, IncarnationID: record.database.IncarnationID, OperationID: operation, State: data.FenceHeld}
	result, err := tx.ExecContext(ctx, `UPDATE databases SET fence_id=?,fence_owner=?
        WHERE id=? AND fence_id IS NULL AND pending_replica_change IS NULL
          AND EXISTS (SELECT 1 FROM operations WHERE id=? AND app_id=? AND state=?)`,
		f.ID, operation, id, operation, f.IncarnationID, ops.Preflight)
	if err != nil {
		return data.QuiescenceFence{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return data.QuiescenceFence{}, err
	}
	if n != 1 {
		return data.QuiescenceFence{}, ErrConflict
	}
	return f, nil
}

func (s *Store) ReleaseDataFence(ctx context.Context, id data.FenceID, operation string) error {
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE databases SET fence_id=NULL,fence_owner=NULL
            WHERE fence_id=? AND fence_owner=? AND EXISTS
              (SELECT 1 FROM operations WHERE id=? AND kind NOT IN (?, ?, ?))`,
			id, operation, operation, ops.SQLitePrepare, ops.SQLiteRetire, ops.SQLiteRetireResolve)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		return nil
	})
}

type CredentialScope struct {
	App        string                     `json:"app"`
	PolicyHash string                     `json:"policy_hash"`
	Database   data.SQLiteDatabaseBinding `json:"database"`
	Replica    data.ReplicaBinding        `json:"replica"`
	FenceHeld  bool                       `json:"fence_held"`
}

// ReadCredentialScopes is read-only. Delivery and activation callers retain the
// host mutation lock while rechecking policy and using this snapshot.
func (s *Store) ReadCredentialScopes(ctx context.Context, app string) ([]CredentialScope, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	scopes, err := readCredentialScopes(ctx, tx, app)
	if err != nil {
		return nil, err
	}
	return scopes, tx.Commit()
}

func readCredentialScopes(ctx context.Context, tx *sql.Tx, app string) ([]CredentialScope, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.id FROM databases d JOIN apps a ON a.id=d.app_id
        WHERE a.name=? AND a.retired_at IS NULL ORDER BY d.name`, app)
	if err != nil {
		return nil, err
	}
	ids, err := scanDatabaseIDs(rows)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, ErrNotFound
	}
	scopes := make([]CredentialScope, 0, len(ids))
	for _, id := range ids {
		record, err := readSQLiteDatabase(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		scopes = append(scopes, CredentialScope{App: app, PolicyHash: record.policyHash, Database: record.database, Replica: record.replica, FenceHeld: record.fence != nil})
	}
	return scopes, nil
}

func scanDatabaseIDs(rows *sql.Rows) ([]data.DatabaseID, error) {
	defer func() { _ = rows.Close() }()
	var ids []data.DatabaseID
	for rows.Next() {
		var id data.DatabaseID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, errors.Join(rows.Err(), rows.Close())
}

// CredentialRecord is deliberately incapable of carrying credential values.
// P04-03 owns delivery and presentation types; this is their durable reference.
type CredentialRecord struct {
	App           string `json:"app"`
	CredentialRef string `json:"credential_ref"`
	// Requester comes only from the authenticated dispatcher identity, never
	// from a request packet or credential delivery payload.
	Requester   string                    `json:"requester"`
	ID          string                    `json:"id"`
	Kind        string                    `json:"kind"`
	PlanID      string                    `json:"plan_id"`
	PlanHash    string                    `json:"plan_hash"`
	TargetHash  string                    `json:"target_hash"`
	PolicyHash  string                    `json:"policy_hash"`
	BindingID   data.ReplicaBindingID     `json:"binding_id"`
	Destination data.BackupDestinationRef `json:"destination"`
	EpochID     data.ReplicaEpochID       `json:"epoch_id"`
	Version     uint64                    `json:"version"`
	ReceivedAt  time.Time                 `json:"received_at"`
	ExpiresAt   *time.Time                `json:"expires_at,omitempty"`
}

func (s *Store) SaveCredentialRecord(ctx context.Context, r CredentialRecord) error {
	if r.Requester == "" || len(r.Requester) > 256 || !data.ValidID(r.ID) || !data.ValidID(string(r.BindingID)) || !data.ValidID(string(r.EpochID)) || (r.Kind != "plan" && r.Kind != "receipt") || r.PlanID == "" || !digestPattern.MatchString(r.PolicyHash) || !digestPattern.MatchString(r.PlanHash) || !digestPattern.MatchString(r.TargetHash) || (r.Kind == "receipt" && (r.Version == 0 || r.ReceivedAt.IsZero())) {
		return ErrInvalid
	}
	body, err := json.Marshal(r)
	if err != nil || len(body) > 8192 {
		return ErrInvalid
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		return saveCredentialRecordTx(ctx, tx, r, body)
	})
}

func saveCredentialRecordTx(ctx context.Context, tx *sql.Tx, record CredentialRecord, body []byte) error {
	var id data.DatabaseID
	if err := tx.QueryRowContext(ctx, "SELECT id FROM databases WHERE binding_id=?", record.BindingID).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	database, err := readSQLiteDatabase(ctx, tx, id)
	if err != nil {
		return err
	}
	replica := database.replica
	if database.retired || record.App != database.app || record.CredentialRef != replica.Destination.CredentialRef || record.EpochID != replica.EpochID || record.Destination != replica.Destination.Reference {
		return ErrConflict
	}
	if record.Kind == "plan" {
		_, err = tx.ExecContext(ctx, `INSERT INTO plans(id,app,app_id,database_id,kind,canonical,content_hash)
            VALUES(?,?,?,?,'active_credentials',?,?) ON CONFLICT(id) DO NOTHING`,
			record.ID, record.App, database.database.IncarnationID, id, body, digest(body))
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO secrets(id,app_id,database_id,kind,name,version,artifact)
            VALUES(?,?,?,'active_credential',?,?,?) ON CONFLICT DO NOTHING`, record.ID, database.database.IncarnationID,
			id, record.CredentialRef, record.Version, body)
	}
	if err != nil {
		return err
	}
	stored, err := readCredentialRecord(ctx, tx, record.ID)
	if errors.Is(err, ErrNotFound) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	storedBody, err := json.Marshal(stored)
	if err != nil || !bytes.Equal(body, storedBody) {
		return ErrConflict
	}
	return nil
}

func (s *Store) LoadCredentialRecord(ctx context.Context, id string) (CredentialRecord, error) {
	return readCredentialRecord(ctx, s.db, id)
}

func readCredentialRecord(ctx context.Context, q catalogQuery, id string) (CredentialRecord, error) {
	var body []byte
	var hash sql.NullString
	err := q.QueryRowContext(ctx, `SELECT canonical,content_hash FROM plans WHERE kind='active_credentials' AND id=?
        UNION ALL SELECT artifact,NULL FROM secrets WHERE kind='active_credential' AND id=? LIMIT 1`, id, id).Scan(&body, &hash)
	var record CredentialRecord
	if errors.Is(err, sql.ErrNoRows) {
		return record, ErrNotFound
	}
	if err != nil {
		return record, err
	}
	if len(body) > 8192 || !decodePointRecord(body, &record) || record.ID != id || hash.Valid && (record.Kind != "plan" || digest(body) != hash.String) || !hash.Valid && record.Kind != "receipt" {
		return record, &IntegrityError{}
	}
	return record, nil
}
func (r ReservedDatabase) Mount() data.Mount {
	return data.Mount{Database: r.Database, HostPath: path.Join(string(r.Database.Root), r.Database.RelativeDirectory), ContainerPath: r.Database.MountPath, BindingID: r.Replica.BindingID}
}

// ReadReplicaPermitByBinding projects the same read-only snapshot for unit gates.
func (s *Store) ReadReplicaPermitByBinding(ctx context.Context, id data.ReplicaBindingID) (ReplicaPermit, error) {
	var database data.DatabaseID
	err := s.db.QueryRowContext(ctx, "SELECT id FROM databases WHERE binding_id=?", id).Scan(&database)
	if errors.Is(err, sql.ErrNoRows) {
		return ReplicaPermit{}, ErrNotFound
	}
	if err != nil {
		return ReplicaPermit{}, err
	}
	return s.ReadReplicaPermit(ctx, database)
}

// ReadWriterPermits returns every database of an incarnation in one snapshot.
// Schema compatibility is deliberately not a cached field in this projection.
func (s *Store) ReadWriterPermits(ctx context.Context, id data.AppIncarnationID) ([]ReplicaPermit, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT id FROM databases WHERE app_id=? ORDER BY name", id)
	if err != nil {
		return nil, err
	}
	ids := []data.DatabaseID{}
	for rows.Next() {
		var database data.DatabaseID
		if err = rows.Scan(&database); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, database)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, ErrNotFound
	}
	permits := make([]ReplicaPermit, 0, len(ids))
	for _, database := range ids {
		p, err := readReplicaPermit(ctx, tx, database)
		if err != nil {
			return nil, err
		}
		if err = s.validateReplicaPermit(ctx, tx, p); err != nil {
			return nil, err
		}
		permits = append(permits, p)
	}
	return permits, tx.Commit()
}

func (s *Store) validateReplicaPermit(ctx context.Context, q dataQuerier, p ReplicaPermit) error {
	d, b := p.Database, p.Replica
	if !data.ValidID(string(d.IncarnationID)) || !data.ValidID(string(d.DatabaseID)) || !data.ValidID(string(b.BindingID)) || !data.ValidID(string(b.EpochID)) {
		return &IntegrityError{}
	}
	declaration := data.SQLiteDatabase{Name: d.Name, PersistentRoot: d.Root, MountPath: d.MountPath, Filename: d.Filename, BackupDestination: b.Destination.Reference}
	if declaration.Validate() != nil || b.Destination.Validate() != nil {
		return &IntegrityError{}
	}
	relative, err := data.RelativeDirectory(d.IncarnationID, d.DatabaseID)
	if err != nil || relative != d.RelativeDirectory {
		return &IntegrityError{}
	}
	prefix, err := data.RemotePrefix(b.Destination.BasePrefix, d.IncarnationID, d.DatabaseID, b.EpochID)
	if err != nil || prefix != b.RemotePrefix {
		return &IntegrityError{}
	}
	if err = checkDestinationOwner(ctx, q, b.Destination.Endpoint, b.Destination.Bucket, b.RemotePrefix, b.BindingID); err != nil {
		return err
	}
	for _, f := range p.Fences {
		if !data.ValidID(string(f.ID)) || f.DatabaseID != d.DatabaseID || f.IncarnationID != d.IncarnationID || f.OperationID == "" || (f.State != data.FenceHeld && f.State != data.FenceReleased) {
			return &IntegrityError{}
		}
	}
	if !b.Committed {
		return nil
	}
	sum := sha256.Sum256([]byte(b.ConfigContent))
	expected := path.Join(s.dir, "replication", string(b.BindingID))
	if len(b.ConfigContent) == 0 || hex.EncodeToString(sum[:]) != b.ConfigSHA256 || !digestPattern.MatchString("sha256:"+b.UnitSHA256) || b.ConfigFile != path.Join(expected, "configs", b.ConfigSHA256+".yml") || b.SocketFile != path.Join(expected, "control.sock") || b.LifetimeLockFile != path.Join(s.dir, "replica-locks", string(b.BindingID)+".lock") || b.CredentialVersion == 0 || b.CredentialFile != path.Join(s.dir, "credentials", "s3", b.Destination.CredentialRef, "v"+strconv.FormatUint(b.CredentialVersion, 10)+".env") {
		return &IntegrityError{}
	}
	return nil
}

// ExistingDatabase reads an approved reservation without allocating identities,
// recording admission, or changing the active incarnation.
func (s *Store) ExistingDatabase(ctx context.Context, req DataReservation) (ReservedDatabase, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ReservedDatabase{}, err
	}
	defer func() { _ = tx.Rollback() }()
	reserved, err := s.existingDatabaseTx(ctx, tx, req)
	if err != nil {
		return ReservedDatabase{}, err
	}
	return reserved, tx.Commit()
}

func (s *Store) existingDatabaseTx(ctx context.Context, q dataQuerier, req DataReservation) (ReservedDatabase, error) {
	if req.App == "" || req.Database.Validate() != nil || req.Destination.Validate() != nil {
		return ReservedDatabase{}, ErrInvalid
	}
	var id data.DatabaseID
	err := q.QueryRowContext(ctx, "SELECT d.id FROM databases d JOIN apps a ON a.id=d.app_id WHERE a.name=? AND a.retired_at IS NULL AND d.name=?", req.App, req.Database.Name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ReservedDatabase{}, ErrNotFound
	}
	if err != nil {
		return ReservedDatabase{}, err
	}
	permit, err := readReplicaPermit(ctx, q, id)
	if err != nil {
		return ReservedDatabase{}, err
	}
	if err := s.validateReplicaPermit(ctx, q, permit); err != nil {
		return ReservedDatabase{}, err
	}
	b := permit.Database
	if b.Root != req.Database.PersistentRoot || b.MountPath != req.Database.MountPath || b.Filename != req.Database.Filename || permit.Replica.Destination != req.Destination {
		return ReservedDatabase{}, ErrConflict
	}
	return ReservedDatabase{Database: b, Replica: permit.Replica}, nil
}
