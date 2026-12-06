//go:build linux

package host

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

type restoreTests struct {
	stateDir string
	// cli, endpoint and allowHTTP are test seams; production uses the pinned
	// CLI and the recorded HTTPS destination.
	cli       restore.CLI
	endpoint  string
	allowHTTP bool
}

// Restore tests open only the control store read-only. No live source path is
// passed to the engine or the fixed transaction observer.
func (o restoreTests) Check(ctx context.Context, a dispatch.RestoreTestArgs, operationID string) (_ restore.SQLiteReceipt, resultErr error) {
	if !a.Valid() {
		return restore.SQLiteReceipt{}, result.New(result.InvalidUsage, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	defer func() { resultErr = timedOutAfter(ctx, resultErr) }()
	state, err := openState(ctx, o.stateDir, stateReadOnly)
	if err != nil {
		if result.HasCode(err, result.HostVersionMismatch) {
			return restore.SQLiteReceipt{}, err
		}
		return restore.SQLiteReceipt{}, sourceFailure("control_store_unavailable", err)
	}
	defer func() { _ = state.Close() }()
	if a.Point != "" {
		selection, err := state.ReadSQLiteRestoreSelection(ctx, a.App, a.Database, a.Point)
		if err != nil {
			return restore.SQLiteReceipt{}, pointLookupFailure(err)
		}
		switch source := selection.(type) {
		case store.SQLitePreparedSource:
			return o.checkPrepared(ctx, source, operationID)
		case store.SQLiteRestoreSource:
			return o.checkOrdinary(ctx, state.Store, source.Scope, source.Writer, a, operationID, &source.Point)
		default:
			return restore.SQLiteReceipt{}, sourceFailure("point_not_found", nil)
		}
	}
	scopes, err := state.ReadCredentialScopes(ctx, a.App)
	if err != nil {
		return restore.SQLiteReceipt{}, lookupFailure("app_not_found", "app_not_found", err)
	}
	scope, err := selectRestoreScope(scopes, a.Database)
	if err != nil {
		return restore.SQLiteReceipt{}, err
	}
	if !scope.Replica.Committed {
		return restore.SQLiteReceipt{}, sourceFailure("replica_not_committed", nil)
	}
	declarations, err := state.ReadWriterSchema(ctx, scope.Database.IncarnationID)
	if err != nil {
		return restore.SQLiteReceipt{}, lookupFailure("writer_schema_unavailable", "writer_schema_unavailable", err)
	}
	return o.checkOrdinary(ctx, state.Store, scope, declarations, a, operationID, nil)
}

func (o restoreTests) checkOrdinary(ctx context.Context, state *store.Store, scope store.CredentialScope, declarations store.WriterSchema, a dispatch.RestoreTestArgs, operationID string, point *data.SQLiteRestorePoint) (restore.SQLiteReceipt, error) {
	request, err := restoreRequest(scope, declarations, a)
	if err != nil {
		return restore.SQLiteReceipt{}, sourceFailure("invalid_request", err)
	}
	if point != nil {
		request = requestAtPoint(request, *point)
	}
	request.OperationID = operationID
	request.Budget = 9 * time.Minute
	files := backupcredentials.Files{Root: filepath.Join(o.stateDir, "credentials")}
	engine := restore.SQLiteEngine{Root: filepath.Join(o.stateDir, "restores"), Observer: restoreSchemaObserver{database: scope.Database.Name, definitions: declarations.Definitions}, Bindings: restore.BindingReaderFunc(func(ctx context.Context, id, epoch string) (restore.Binding, error) {
		permit, err := state.ReadReplicaPermitByBinding(ctx, data.ReplicaBindingID(id))
		if err != nil || !permit.Replica.Committed || permit.Replica != scope.Replica || string(permit.Replica.EpochID) != epoch {
			return restore.Binding{}, data.ErrInvalid
		}
		d := scope.Replica.Destination
		return restore.Binding{ID: id, Epoch: epoch, CredentialRef: d.CredentialRef, Destination: restore.Destination{Endpoint: d.Endpoint, Region: d.Region, Bucket: d.Bucket, Prefix: strings.TrimSuffix(scope.Replica.RemotePrefix, "/"), PathStyle: d.PathStyle}}, nil
	}), Credentials: restore.CredentialReaderFunc(func(_ context.Context, ref string) (restore.Credentials, error) {
		return readRestoreCredentials(files, scope, ref)
	})}
	if err := ensurePrivateChild(o.stateDir, "restores"); err != nil {
		return restore.SQLiteReceipt{}, workspaceFailure(err)
	}
	receipt, err := checkSQLiteRestore(ctx, &engine, request)
	if err != nil {
		return restore.SQLiteReceipt{}, restoreFailure(err)
	}
	return receipt, nil
}

// checkPrepared restores a preparation's exact origin source with its retained
// schema, declared checks, coverage cutoff and exact delivered credential
// version. It never reads the current release, a writer schema or another
// credential version, and it consumes nothing.
func (o restoreTests) checkPrepared(ctx context.Context, p store.SQLitePreparedSource, operationID string) (restore.SQLiteReceipt, error) {
	credentials, err := readDeliveredCredentials(o.stateDir, p.Credential)
	if err != nil {
		return restore.SQLiteReceipt{}, credentialFailure(err)
	}
	defer func() { credentials = restore.Credentials{} }()
	request := sqliteSourceRequest(operationID, p.Point, p.Cutoff, p.Scope.Checks)
	request.Budget = 9 * time.Minute
	engine := pinnedRestoreEngine(filepath.Join(o.stateDir, "restores"), p.Scope.DatabaseName, p.Definitions, withTestEndpoint(restoreBinding(p.Replica), o.endpoint), credentials, data.ErrInvalid)
	engine.CLI, engine.AllowHTTPForTests = o.cli, o.allowHTTP
	if err = ensurePrivateChild(o.stateDir, "restores"); err != nil {
		return restore.SQLiteReceipt{}, workspaceFailure(err)
	}
	receipt, err := checkSQLiteRestore(ctx, &engine, request)
	if err != nil {
		return restore.SQLiteReceipt{}, restoreFailure(err)
	}
	return receipt, nil
}

func restoreBinding(r data.ReplicaBinding) restore.Binding {
	d := r.Destination
	return restore.Binding{ID: string(r.BindingID), Epoch: string(r.EpochID), CredentialRef: d.CredentialRef, Destination: restore.Destination{Endpoint: d.Endpoint, Region: d.Region, Bucket: d.Bucket, Prefix: strings.TrimSuffix(r.RemotePrefix, "/"), PathStyle: d.PathStyle}}
}

type restoreSchemaObserver struct {
	database    data.DatabaseName
	definitions []data.SQLiteSchemaDefinition
}

func (o restoreSchemaObserver) Observe(ctx context.Context, tx *sql.Tx) (restore.SQLiteSchemaObservation, error) {
	observed := data.ObserveSQLiteSchemaTransaction(ctx, tx, o.database, o.definitions)
	if observed.State == data.Unknown {
		return restore.SQLiteSchemaObservation{}, data.ErrInvalid
	}
	return restore.SQLiteSchemaObservation{State: restore.SchemaState(observed.State), Marker: observed.Marker, CatalogSHA256: observed.CatalogSHA256}, nil
}
func restoreRequest(scope store.CredentialScope, declarations store.WriterSchema, a dispatch.RestoreTestArgs) (restore.SQLiteRequest, error) {

	request := restore.SQLiteRequest{Source: restore.SQLiteSource{Kind: restore.LitestreamLTX, LTX: &restore.LTXSource{Recoverability: true, BindingID: string(scope.Replica.BindingID), Epoch: string(scope.Replica.EpochID)}}}
	if a.TXID != "" {
		n, err := strconv.ParseUint(a.TXID, 16, 64)
		if err != nil || n == 0 {
			return restore.SQLiteRequest{}, data.ErrInvalid
		}
		request.Source.LTX.TXID = n
	} else {
		request.Latest = true
	}
	for _, compat := range declarations.Desired.SchemaCompatibility {
		if compat.Database != scope.Database.Name {
			continue
		}
		for _, marker := range compat.Accepts {
			if marker == data.EmptyMarker {
				request.AcceptedSchemas = append(request.AcceptedSchemas, restore.SQLiteSchemaObservation{State: restore.VerifiedEmpty, Marker: marker, CatalogSHA256: data.EmptyCatalogSHA256})
				continue
			}
			for _, definition := range declarations.Definitions {
				if definition.Database == scope.Database.Name && definition.Marker == marker {
					request.AcceptedSchemas = append(request.AcceptedSchemas, restore.SQLiteSchemaObservation{State: restore.VerifiedSchema, Marker: marker, CatalogSHA256: definition.CatalogSHA256})
				}
			}
		}
	}
	if len(request.AcceptedSchemas) == 0 {
		return restore.SQLiteRequest{}, data.ErrInvalid
	}
	for _, check := range declarations.Desired.RestoreInvariants {
		if check.Database == scope.Database.Name {
			request.Invariants = append(request.Invariants, restore.Invariant{Kind: restore.InvariantKind(check.Kind), Table: check.Table, Column: check.Column, Count: check.Count, Minimum: check.Minimum, Maximum: check.Maximum})
		}
	}
	return request, nil
}

func requestAtPoint(request restore.SQLiteRequest, point data.SQLiteRestorePoint) restore.SQLiteRequest {
	request.Latest = false
	request.AcceptedSchemas = nil
	request.ExpectedSchema = restore.SQLiteSchemaObservation{State: restore.SchemaState(point.Schema.State), Marker: point.Schema.Marker, CatalogSHA256: point.Schema.CatalogSHA256}
	request.Source = restore.SQLiteSource{}
	if point.Kind == data.RestorePointSnapshot {
		request.Source.Kind = restore.SQLiteSnapshot
		request.Source.Snapshot = &restore.SnapshotSource{BindingID: string(point.BindingID), Epoch: string(point.EpochID), PointID: point.ID, ObjectKey: point.Snapshot.ObjectKey, SHA256: point.Snapshot.SHA256, Size: point.Snapshot.Size}
	} else {
		request.Source.Kind = restore.LitestreamLTX
		b := point.LTX.Barrier
		request.Source.LTX = &restore.LTXSource{BindingID: string(point.BindingID), Epoch: string(point.EpochID), TXID: point.LTX.TXID, Barrier: &restore.BarrierReceipt{BindingID: string(b.BindingID), Epoch: string(b.EpochID), TXID: b.TXID, ReplicaTXID: b.ReplicaTXID, ObservedAt: b.ObservedAt, Succeeded: true}}
	}
	return request
}

func checkSQLiteRestore(ctx context.Context, engine *restore.SQLiteEngine, request restore.SQLiteRequest) (restore.SQLiteReceipt, error) {
	return restore.VerifySQLite(ctx, engine, request, restore.MetadataOnly)
}

func readRestoreCredentials(files backupcredentials.Files, scope store.CredentialScope, ref string) (restore.Credentials, error) {
	if ref != scope.Replica.Destination.CredentialRef {
		return restore.Credentials{}, data.ErrInvalid
	}
	receipt, err := files.Receipt(ref, scope.Replica.CredentialVersion)
	if err != nil || !receipt.Valid() || receipt.Scope.Binding != string(scope.Replica.BindingID) || receipt.Scope.Epoch != string(scope.Replica.EpochID) {
		return restore.Credentials{}, data.ErrInvalid
	}
	packet, err := files.Read(ref, scope.Replica.CredentialVersion)
	if err != nil {
		return restore.Credentials{}, err
	}
	defer packet.Clear()
	credentials := restore.Credentials{ReceivedAt: receipt.ReceivedAt}
	if receipt.ExpiresAt != nil {
		credentials.ExpiresAt = *receipt.ExpiresAt
	}
	for _, entry := range packet.Environment() {
		name, value, _ := strings.Cut(entry, "=")
		switch name {
		case "AWS_ACCESS_KEY_ID":
			credentials.AccessKey = value
		case "AWS_SECRET_ACCESS_KEY":
			credentials.SecretKey = value
		case "AWS_SESSION_TOKEN":
			credentials.SessionToken = value
		}
	}
	return credentials, nil
}

// selectRestoreScope tells an omitted --database for an app with several
// databases apart from a database the app does not have.
func selectRestoreScope(scopes []store.CredentialScope, database string) (store.CredentialScope, error) {
	if database == "" && len(scopes) > 1 {
		return store.CredentialScope{}, sourceFailure("database_ambiguous", nil)
	}
	scope, err := selectCredentialScope(scopes, database)
	if err != nil {
		return store.CredentialScope{}, sourceFailure("database_not_found", err)
	}
	return scope, nil
}

// sourceFailure reports a restore test that found nothing to restore from.
func sourceFailure(reason string, cause error) error {
	return result.RestoreTestError(cause, result.RestoreTestDiagnostics{Check: result.RestoreCheckSource, Reason: reason})
}

func credentialFailure(cause error) error {
	return result.RestoreTestError(cause, result.RestoreTestDiagnostics{Check: result.RestoreCheckCredentials, Reason: "credentials_unavailable"})
}

// pointLookupFailure keeps out-of-scope point IDs indistinguishable from
// missing ones, reports omitted --database on multi-DB apps as ambiguous, and
// reserves point_not_ready for an in-scope point that is genuinely unready.
func pointLookupFailure(err error) error {
	switch {
	case errors.Is(err, store.ErrDatabaseAmbiguous):
		return sourceFailure("database_ambiguous", err)
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrPointOutOfScope):
		return sourceFailure("point_not_found", err)
	case errors.Is(err, store.ErrPointNotReady), errors.Is(err, store.ErrConflict):
		return sourceFailure("point_not_ready", err)
	default:
		return lookupFailure("point_not_found", "point_not_ready", err)
	}
}

// lookupFailure separates a missing or unready source from a control store
// that could not answer. Neither is a policy denial: the task's requester and
// app were already matched before the test ran.
func lookupFailure(missing, notReady string, err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return sourceFailure(missing, err)
	case errors.Is(err, store.ErrConflict):
		return sourceFailure(notReady, err)
	case errors.Is(err, store.ErrInvalid) || errors.As(err, new(*store.IntegrityError)):
		return sourceFailure("control_record_invalid", err)
	default:
		return sourceFailure("control_store_unavailable", err)
	}
}

func workspaceFailure(cause error) error {
	return result.RestoreTestError(cause, result.RestoreTestDiagnostics{Check: result.RestoreCheckWorkspace, Reason: "restore_root_unavailable"})
}

// restoreFailure names the engine check that failed. The engine owns its
// deadline and reports a late failure as a timeout itself.
func restoreFailure(err error) error {
	return result.RestoreTestError(err, restore.Diagnose(err))
}

// timedOutAfter reports a step that failed once the test's own deadline had
// passed as a timeout, keeping the step as the reason.
func timedOutAfter(ctx context.Context, err error) error {
	var failure *result.Error
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) || !errors.As(err, &failure) {
		return err
	}
	d, ok := failure.Details().(*result.RestoreTestDiagnostics)
	if !ok || d.Check == result.RestoreCheckTimeout {
		return err
	}
	return result.RestoreTestError(failure.Unwrap(), result.RestoreTestDiagnostics{Check: result.RestoreCheckTimeout, Reason: d.Reason})
}
