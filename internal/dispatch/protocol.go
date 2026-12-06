// Package dispatch implements the restricted, single-request host protocol.
package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"

	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/logs"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/strictjson"
	"github.com/ShaulLavo/brine/internal/target"
)

const SchemaVersion = 1
const RequestLimit = 2 << 20
const ResponseLimit = 4 << 20

// Request is one dispatcher request. Source is the sending client's source
// identity. Every request except ping carries it, and the host runs the
// request only when it equals the host's own source. The ping request never
// carries it, so it stays the same for every host version.
type Request struct {
	SchemaVersion int             `json:"schema_version"`
	Op            string          `json:"op"`
	RequestID     string          `json:"request_id"`
	Args          json.RawMessage `json:"args"`
	Source        string          `json:"source,omitempty"`
}

// maxSourceBytes bounds a request's source: a version, "+" and a revision.
const maxSourceBytes = 256

type Class string

const (
	ReadOnly Class = "read_only"
	Mutating Class = "mutating"
)

type Capability string

const (
	CapabilityPure           Capability = "pure"
	CapabilityReadOnly       Capability = "read_only"
	CapabilityMetadataPlan   Capability = "metadata_plan"
	CapabilityMetadataSubmit Capability = "metadata_submit"
	CapabilityHostMutating   Capability = "host_mutating"
)

func (c Capability) Class() Class {
	if c == CapabilityPure || c == CapabilityReadOnly {
		return ReadOnly
	}
	return Mutating
}

func (c Capability) RequiresAuthorization() bool {
	return c.Class() != ReadOnly
}

type PingArgs struct{}
type InventoryArgs struct{}

// Inventory supplies the shared snapshot contract without transport dependencies.
type Inventory interface {
	Collect(context.Context) (target.Snapshot, error)
}

type operation struct {
	capability Capability
	decode     func(json.RawMessage) (any, error)
}

var operations = map[string]operation{
	"ping":                     {CapabilityPure, func(raw json.RawMessage) (any, error) { _, err := strictjson.Object(raw); return PingArgs{}, err }},
	"inventory":                {CapabilityReadOnly, func(raw json.RawMessage) (any, error) { _, err := strictjson.Object(raw); return InventoryArgs{}, err }},
	"readiness":                {CapabilityReadOnly, decodeReadiness},
	"status":                   {CapabilityReadOnly, decodeAppStatus},
	"logs":                     {CapabilityReadOnly, func(raw json.RawMessage) (any, error) { return logs.DecodeRequest(raw) }},
	"diagnose":                 {CapabilityReadOnly, func(raw json.RawMessage) (any, error) { return diagnose.DecodeRequest(raw) }},
	"operation":                {CapabilityReadOnly, decodeOperation},
	"deploy_operation":         {CapabilityReadOnly, decodeDeploymentOperationQuery},
	"deploy_state":             {CapabilityReadOnly, decodeDeployment},
	"deploy_checkpoint":        {CapabilityReadOnly, decodeDeploymentCheckpointArgs},
	"sqlite_backup_status":     {CapabilityReadOnly, decodeSQLiteBackupStatus},
	"archive_status":           {CapabilityReadOnly, decodeArchiveMaintenanceStatus},
	"sqlite_retire_inspect":    {CapabilityReadOnly, decodeSQLiteRetireInspect},
	"plan":                     {CapabilityMetadataPlan, decodePlan},
	"config_set":               {CapabilityMetadataPlan, decodeConfig},
	"lifecycle":                {CapabilityMetadataPlan, decodeLifecycle},
	"rollback":                 {CapabilityMetadataPlan, decodeRollback},
	"data_prepare_plan":        {CapabilityMetadataPlan, decodePreparation},
	"data_init_plan":           {CapabilityMetadataPlan, decodeDataInitPlan},
	"backup_credentials_plan":  {CapabilityMetadataPlan, decodeBackupCredentialPlan},
	"archive_credentials_plan": {CapabilityMetadataPlan, decodeArchiveCredentialPlan},
	"apply":                    {CapabilityMetadataSubmit, decodeApply},
	"reconcile":                {CapabilityMetadataSubmit, decodeReconcile},
	"resolve":                  {CapabilityMetadataSubmit, decodeResolve},
	"restore_test":             {CapabilityMetadataSubmit, decodeRestoreTest},
	"data_init_apply":          {CapabilityMetadataSubmit, decodeDataInitApply},
	"sqlite_prepare":           {CapabilityMetadataSubmit, decodeSQLitePrepare},
	"sqlite_prepare_abandon":   {CapabilityMetadataSubmit, decodeSQLiteAbandon},
	"sqlite_retire_resolve":    {CapabilityMetadataSubmit, decodeSQLiteRetireResolve},
	"secret_set":               {CapabilityHostMutating, decodeSecret},
	"backup_credentials_set":   {CapabilityHostMutating, decodeBackupCredentialSet},
	"archive_credentials_set":  {CapabilityHostMutating, decodeArchiveCredentialSet},
}

func ClassOf(op string) (Class, bool) {
	entry, ok := operations[op]
	if !ok {
		return "", false
	}
	return entry.capability.Class(), true
}

func ResolveCapability(ctx context.Context, op string) (Capability, bool) {
	entry, ok := operations[op]
	if !ok {
		return "", false
	}
	if op == "reconcile" && IsReconcilePreview(ctx) {
		return CapabilityReadOnly, true
	}
	return entry.capability, true
}

var requestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func DecodeRequest(data []byte) (Request, error) {
	request, decoded, err := decodeRequest(data, nil)
	if err != nil {
		return Request{}, err
	}
	if private, ok := decoded.(interface{ Clear() }); ok {
		private.Clear()
	}
	return request, nil
}

func decodeEnvelope(data []byte) (Request, json.RawMessage, json.RawMessage, error) {
	var request Request
	invalid := func() (Request, json.RawMessage, json.RawMessage, error) {
		return Request{}, nil, nil, result.New(result.DispatchInvalidRequest, nil)
	}
	if len(data) > RequestLimit {
		return invalid()
	}
	fields, err := strictjson.OptionalObject(data, []string{"schema_version", "op", "request_id", "args"}, []string{"source"})
	if err != nil {
		return invalid()
	}
	request.SchemaVersion, err = strictjson.Value[int](fields["schema_version"])
	if err != nil {
		return invalid()
	}
	if request.SchemaVersion != SchemaVersion {
		return Request{}, nil, nil, result.New(result.DispatchUnsupportedSchema, nil)
	}
	request.Op, err = strictjson.Value[string](fields["op"])
	if err != nil {
		return invalid()
	}
	request.RequestID, err = strictjson.Value[string](fields["request_id"])
	if err != nil || !requestID.MatchString(request.RequestID) {
		return invalid()
	}
	return request, fields["args"], fields["source"], nil
}

// decodeRequest parses the outer v1 envelope, checks source binding before
// operation lookup or argument decoding, and then validates the operation's
// arguments. Comparing source first keeps a build mismatch actionable even
// when a newer or older build changed operations or argument shapes.
func decodeRequest(data []byte, binding *Binding) (Request, any, error) {
	invalid := func() (Request, any, error) { return Request{}, nil, result.New(result.DispatchInvalidRequest, nil) }
	request, argsRaw, sourceRaw, err := decodeEnvelope(data)
	if err != nil {
		return Request{}, nil, err
	}
	if request.Op == "ping" && sourceRaw != nil {
		return invalid()
	}
	if request.Op != "ping" && sourceRaw != nil {
		source, ok := decodeSource(request.Op, sourceRaw)
		if !ok {
			return invalid()
		}
		request.Source = source
		if binding.refuses(request) {
			return Request{}, nil, result.New(result.HostVersionMismatch, nil)
		}
	}
	entry, ok := operations[request.Op]
	if !ok {
		return Request{}, nil, result.New(result.DispatchOperationRefused, nil)
	}
	if request.Op != "ping" && sourceRaw == nil {
		return invalid()
	}
	decoded, err := entry.decode(argsRaw)
	if err != nil {
		return invalid()
	}
	request.Args = append(json.RawMessage(nil), argsRaw...)
	return request, decoded, nil
}

// decodeSource requires a bounded printable source on every request but ping,
// and none on ping.
func decodeSource(op string, raw json.RawMessage) (string, bool) {
	if op == "ping" {
		return "", raw == nil
	}
	if raw == nil {
		return "", false
	}
	source, err := strictjson.Value[string](raw)
	if err != nil || source == "" || len(source) > maxSourceBytes {
		return "", false
	}
	for _, r := range source {
		if r <= ' ' || r == 0x7f {
			return "", false
		}
	}
	return source, true
}

func EncodeRequest(request Request) ([]byte, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return nil, result.New(result.DispatchInvalidRequest, err)
	}
	if len(data)+1 > RequestLimit {
		return nil, result.New(result.DispatchInvalidRequest, nil)
	}
	checked, err := DecodeRequest(data)
	if err != nil {
		clear(data)
		return nil, err
	}
	clear(checked.Args)
	return append(data, '\n'), nil
}

type LogReader interface {
	Read(context.Context, logs.Request) ([]logs.Line, error)
}

type DiagnosticReader interface {
	Read(context.Context, diagnose.Request) (diagnose.Report, error)
}

// previewRequestKey is set only after strict request/argument validation.
type previewRequestKey struct{}

func IsReconcilePreview(ctx context.Context) bool {
	dry, _ := ctx.Value(previewRequestKey{}).(bool)
	return dry
}

type Factory func(context.Context, string) (*Server, error)

type Server struct {
	Readiness          ReadinessReader
	SQLiteBackupStatus SQLiteBackupStatusReader
	SQLitePreparation  SQLitePreparationOperations
	DataInitialization DataInitializationOperations
	BackupCredentials  BackupCredentialOperations
	Config             ConfigurationOperations
	Secrets            SecretOperations
	Reconciler         ReconcileOperations
	Factory            Factory
	Planner            Planner
	Diagnose           DiagnosticReader
	Apps               AppOperations
	Logs               LogReader
	Identity           PingIdentity
	// Binding, when set, refuses every request but ping whose source differs
	// from this binary's, before the runtime factory takes any lease or opens
	// the store. The production dispatcher always sets it.
	Binding            *Binding
	version            string
	inventory          Inventory
	jobs               JobOperations
	authorize          Authorization
	RestoreTests       RestoreTestOperations
	SQLiteRetire       SQLiteRetireOperations
	ArchiveMaintenance ArchiveMaintenanceOperations
}

// Binding is the source this dispatcher binds requests to; nil Source is a
// binary that claims none and runs no request but ping.
type Binding struct{ Source *string }

func (b *Binding) refuses(request Request) bool {
	return b != nil && request.Op != "ping" && (b.Source == nil || *b.Source != request.Source)
}

func NewServer(version string, inventory Inventory) *Server {
	return &Server{version: version, inventory: inventory, Logs: logs.Reader{Inventory: inventory, Executor: localexec.ExecRunner{}}}
}

func (s *Server) Handle(ctx context.Context, stdin io.Reader) (result.Envelope, error) {
	started := time.Now()
	command := "brine host serve"
	fail := func(err error) (result.Envelope, error) { return result.Failure(command, err), err }
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	data, err := readRequest(ctx, stdin)
	defer clear(data)
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fail(err)
		}
		return fail(result.New(result.DispatchInvalidRequest, err))
	}
	request, args, err := decodeRequest(data, s.Binding)
	if err != nil {
		return fail(err)
	}
	defer clear(request.Args)
	if private, ok := args.(interface{ Clear() }); ok {
		defer private.Clear()
	}
	command = "brine host " + request.Op
	deadline := started.Add(RequestTimeout)
	if OperationTimeout(request.Op) != RequestTimeout {
		deadline = time.Now().Add(OperationTimeout(request.Op))
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if preview, ok := args.(ReconcileArgs); ok && preview.DryRun {
		ctx = context.WithValue(ctx, previewRequestKey{}, true)
	}
	capability, ok := ResolveCapability(ctx, request.Op)
	if !ok {
		return fail(result.New(result.DispatchOperationRefused, nil))
	}
	if s.Factory != nil {
		configured, err := s.Factory(ctx, request.Op)
		if err != nil {
			return fail(result.Classify(err))
		}
		if configured != nil {
			s = configured
		}
	}
	class := capability.Class()
	if s.authorize == nil {
		if capability.RequiresAuthorization() {
			return fail(result.New(result.DispatchOperationRefused, nil))
		}
	} else if err := s.authorize(ctx, class); err != nil {
		return fail(result.Classify(err))
	}
	var value any
	switch args := args.(type) {
	case ArchiveMaintenanceStatusArgs, ArchiveCredentialPlanArgs, ArchiveCredentialSetArgs:
		checked, err := s.archiveMaintenance(ctx, args)
		if err != nil {
			return fail(archiveMaintenanceError(err))
		}
		value = checked
	case SQLiteBackupStatusArgs:
		if s.SQLiteBackupStatus == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		value, err = s.SQLiteBackupStatus.SQLiteBackupStatus(ctx, args)
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		if err != nil {
			return fail(result.Classify(err))
		}
	case SQLiteRetireInspectArgs, SQLiteRetireResolveArgs:
		value, err = s.sqliteRetire(ctx, args)
		if err != nil {
			return fail(result.Classify(err))
		}
	case SQLitePrepareArgs, SQLiteAbandonArgs:
		accepted, err := s.submitSQLitePreparation(ctx, args)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = accepted
	case DataInitPlanArgs:
		if s.DataInitialization == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		p, err := s.DataInitialization.Plan(ctx, datainit.Request(args))
		if err != nil {
			return fail(DataInitializationFailure(err))
		}
		value = p
	case DataInitApplyArgs:
		if s.DataInitialization == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		p, err := s.DataInitialization.Apply(ctx, args.App, args.PlanID)
		if err != nil {
			return fail(DataInitializationFailure(err))
		}
		value = p
	case RestoreTestArgs:
		if s.RestoreTests == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		receipt, err := s.RestoreTests.Test(ctx, args)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = receipt
	case BackupCredentialPlanArgs:
		if s.BackupCredentials == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		p, err := s.BackupCredentials.Plan(ctx, args.App, args.Database, args.ExpiresAt)
		if err != nil {
			return fail(credentialFailure(err))
		}
		value = p
	case BackupCredentialSetArgs:
		defer args.Packet.Clear()
		if s.BackupCredentials == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		receipt, err := s.BackupCredentials.Set(ctx, args.App, args.Database, args.PlanID, args.Packet)
		if err != nil {
			return fail(credentialFailure(err))
		}
		value = receipt
	case ConfigArgs:
		if s.Config == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		p, err := s.Config.ConfigSet(ctx, args.App, args.Edits)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = p
	case LifecycleArgs:
		if s.Config == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		p, err := s.Config.Lifecycle(ctx, args.App, args.Action)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = p
	case SecretArgs:
		defer clear(args.Value)
		if s.Secrets == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		stored, err := s.Secrets.Set(ctx, args.App, args.Reference, request.RequestID, args.Value)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = stored

	case ResolveArgs:
		resolver, ok := s.jobs.(ResolutionJobs)
		if !ok {
			return fail(result.New(result.DependencyMissing, nil))
		}
		accepted, err := resolver.Resolve(ctx, args.OperationID, args.IdempotencyKey)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = accepted
	case ReconcileArgs:
		value, err = s.reconcileRequest(ctx, args)
		if err != nil {
			return fail(result.Classify(err))
		}
	case deploymentCheckpointArgs:
		reader, ok := s.Planner.(DeploymentCheckpointReader)
		if !ok {
			return fail(result.New(result.DependencyMissing, nil))
		}
		checked, err := reader.DeploymentCheckpoint(ctx, args.App, args.Request)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = checked
	case DeploymentOperationQuery:
		reader, ok := s.Planner.(DeploymentOperationReader)
		if !ok {
			return fail(result.New(result.DependencyMissing, nil))
		}
		recovered, err := reader.DeploymentOperation(ctx, args)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = recovered
	case deploymentArgs:
		reader, ok := s.Planner.(DeploymentReader)
		if !ok {
			return fail(result.New(result.DependencyMissing, nil))
		}
		state, err := reader.DeploymentState(ctx, args.App)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = state
	case preparationArgs:
		planner, ok := s.Planner.(PreparationPlanner)
		if !ok {
			return fail(result.New(result.DependencyMissing, nil))
		}
		prepared, err := planner.PlanDataPreparation(ctx, args.App)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = prepared
	case spec.App:
		if s.Planner == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		p, err := s.Planner.Plan(ctx, args)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = p
	case ReadinessArgs:
		if s.Readiness == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		report, err := s.Readiness.Read(ctx)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = report
	case diagnose.Request:
		reader := s.Diagnose
		if reader == nil {
			reader = diagnose.Reader{Inventory: s.inventory, Runner: localexec.ExecRunner{}}
		}
		report, err := reader.Read(ctx, args)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = report
	case AppStatusArgs:
		if s.Apps == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		report, err := s.Apps.Status(ctx, args.App)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = report
	case RollbackArgs:
		if s.Apps == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		planned, err := s.Apps.Rollback(ctx, args.App, args.ReleaseID)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = planned
	case logs.Request:
		if s.Logs == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		lines, err := s.Logs.Read(ctx, args)
		if err != nil {
			return fail(result.Classify(err))
		}
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		value = lines
	case PingArgs:
		ping := PingData{ServerVersion: s.version, ProtocolVersions: []int{SchemaVersion}}
		if s.Identity != nil {
			ping.Source, ping.Build = s.Identity()
		}
		value = ping
	case InventoryArgs:
		if s.inventory == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		snapshot, err := s.inventory.Collect(ctx)
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if err != nil {
			return fail(result.Classify(err))
		}
		encoded, err := target.Encode(snapshot)
		if err != nil {
			return fail(result.New(result.InternalError, err))
		}
		value = json.RawMessage(encoded)
	case ApplyArgs:
		if s.jobs == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		accepted, err := s.jobs.Apply(ctx, args.PlanID, args.IdempotencyKey)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = accepted
	case OperationArgs:
		if s.jobs == nil {
			return fail(result.New(result.DependencyMissing, nil))
		}
		status, err := s.jobs.Operation(ctx, args.OperationID, args.AfterCursor)
		if err != nil {
			return fail(result.Classify(err))
		}
		value = status
	default:
		return fail(result.New(result.DispatchOperationRefused, nil))
	}
	response := result.Success(command, value)
	encoded, err := json.Marshal(response)
	if err != nil || len(encoded)+1 > ResponseLimit {
		return fail(result.New(result.InternalError, err))
	}
	return response, nil
}

func readRequest(parent context.Context, stdin io.Reader) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, RequestTimeout)
	defer cancel()
	if closer, ok := stdin.(io.Closer); ok {
		stopClose := context.AfterFunc(ctx, func() { _ = closer.Close() })
		defer stopClose()
	}
	data, err := io.ReadAll(io.LimitReader(stdin, RequestLimit+1))
	if ctx.Err() != nil {
		clear(data)
		return nil, ctx.Err()
	}
	return data, err
}
