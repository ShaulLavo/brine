// Package result defines the machine response and safe domain error contract.
package result

import (
	"context"
	"errors"
	"strings"
)

const SchemaVersion = 1

type Category int

const (
	Operational   Category = 1
	Validation    Category = 2
	Dependency    Category = 3
	Policy        Category = 4
	StateConflict Category = 5
	Recovery      Category = 6
	Interruption  Category = 130
)

type Code string

const (
	RemovalPreparationRequired   Code = "removal_preparation_required"
	UDPReleaseRequired           Code = "udp_withdrawal_required"
	ArchiveMultiEpochUnsupported Code = "archive_multi_epoch_unsupported"
	ContinueUnavailable          Code = "continue_unavailable"
	PlanStale                    Code = "plan_stale"
	HostRecoveryPending          Code = "host_recovery_pending"
	RemovalBoundsRequired        Code = "removal_bounds_required"
	PersistentArchiveRequired    Code = "persistent_archive_required"
	AppNotFound                  Code = "app_not_found"
	ReleaseNotFound              Code = "release_not_found"
	RollbackNoOp                 Code = "rollback_no_op"
	LogsOwnershipRefused         Code = "logs_ownership_refused"
	LogsTruncated                Code = "logs_truncated"
	LogsLimitExceeded            Code = "logs_limit_exceeded"
	LogsInvalidJournal           Code = "logs_invalid_journal"
	LogsInventoryFailed          Code = "logs_inventory_failed"
	LogsInventoryTimeout         Code = "logs_inventory_timeout"
	LogsJournalFailed            Code = "logs_journal_failed"
	LogsJournalTimeout           Code = "logs_journal_timeout"
	LogsJournalUnavailable       Code = "logs_journal_unavailable"
	LogsContainerFailed          Code = "logs_container_failed"
	LogsContainerTimeout         Code = "logs_container_timeout"
	LogsContainerUnavailable     Code = "logs_container_unavailable"
	LogsInvalidContainer         Code = "logs_invalid_container"
	InternalError                Code = "internal_error"
	InvalidUsage                 Code = "invalid_usage"
	SpecInvalid                  Code = "spec_invalid"
	DependencyMissing            Code = "dependency_missing"
	PolicyRefused                Code = "policy_refused"
	PolicyRegistryDenied         Code = "policy_registry_denied"
	RegistryCredentialsRequired  Code = "registry_credentials_required" // #nosec G101 -- An error code name, not credential material.
	Conflict                     Code = "conflict"
	RecoveryRequired             Code = "recovery_required"
	DeployStepFailed             Code = "deploy_step_failed"
	Interrupted                  Code = "interrupted"
	TUIInteractive               Code = "tui_interactive"
	TUITerminalRequired          Code = "tui_terminal_required"
	InputRequired                Code = "input_required"
	OfflineRequired              Code = "offline_required"
	DispatchInvalidRequest       Code = "dispatch_invalid_request"
	DispatchUnsupportedSchema    Code = "dispatch_unsupported_schema"
	DispatchOperationRefused     Code = "dispatch_operation_refused"
	DispatchRootRefused          Code = "dispatch_root_refused"
	TransportInvalidTarget       Code = "transport_invalid_target"
	TransportFailure             Code = "transport_failure"
	TransportInvalidResponse     Code = "transport_invalid_response"
	EnrollmentRefused            Code = "enrollment_refused"
)

const BackupAdmissionRefreshRequired Code = "backup_admission_refresh_required"

type description struct {
	category  Category
	message   string
	retryable bool
}

var descriptions = map[Code]description{
	RemovalPreparationRequired:     {StateConflict, "Removal needs a current SQLite preparation for every written database. Run brine restore prepare, or inspect and resolve the existing preparation, then plan removal again.", false},
	HostRecoveryPending:            {StateConflict, "Another app or a host-wide operation needs recovery, so nothing changed. Run brine reconcile. After it succeeds, retry with a new idempotency key: apply the plan, or a fresh plan if it is stale; for a resolution, resolve the original source operation.", false},
	UDPReleaseRequired:             {StateConflict, "Apply a reviewed release without UDP before preparing or removing this app.", false},
	ArchiveMultiEpochUnsupported:   {Policy, "SQLite removal does not support multiple replica epochs.", false},
	ContinueUnavailable:            {Recovery, "This archive preparation cannot continue. Inspect it and use brine archive sqlite resolve with --abandon when safe.", false},
	PlanStale:                      {StateConflict, "The removal plan expired. Prepare again if needed and review a new removal plan.", false},
	RemovalBoundsRequired:          {Policy, "SQLite removal requires explicit sqlite_archive_removal policy bounds.", false},
	BackupAdmissionRefreshRequired: {Policy, "Backup credential delivery refused: the operator policy changed. An explicit approved admission refresh is required before continuing.", false},
	PersistentArchiveRequired:      {Policy, "Removal refused. The archive workflow requires supported SQLite bindings.", false},
	AppNotFound:                    {Validation, "The app has no committed Brine release.", false},
	ReleaseNotFound:                {Validation, "The rollback release is not known for this app.", false},
	RollbackNoOp:                   {StateConflict, "The rollback target is already current or requires no changes.", false},
	LogsTruncated:                  {Operational, "The log output was truncated; request a smaller tail.", false},
	LogsOwnershipRefused:           {Policy, "Logs are readable only for an observed Brine-owned app unit.", false},
	LogsLimitExceeded:              {Operational, "The log response exceeds its bounded tail or byte limit; request a smaller tail.", false},
	LogsInvalidJournal:             {Operational, "The journal response is malformed.", false},
	LogsInventoryFailed:            {Operational, "Log collection failed while checking app ownership in host inventory.", false},
	LogsInventoryTimeout:           {Operational, "Log collection timed out while checking app ownership in host inventory.", false},
	LogsJournalFailed:              {Operational, "Log collection failed while running journalctl as the enrolled runner; inspect its journal access and command exit.", false},
	LogsJournalTimeout:             {Operational, "Log collection timed out while running journalctl as the enrolled runner.", false},
	LogsJournalUnavailable:         {Dependency, "Unit journal logs require journalctl and readable journals. Use app logs for container output; ask the operator to inspect unit logs without widening deploy credentials.", false},
	LogsContainerFailed:            {Operational, "Log collection failed while inspecting or reading the owned app container with Podman.", false},
	LogsContainerTimeout:           {Operational, "Log collection timed out while inspecting or reading the owned app container with Podman.", false},
	LogsContainerUnavailable:       {Dependency, "App logs require Podman and the managed k8s-file log driver; inspect the app unit and container configuration.", false},
	LogsInvalidContainer:           {Operational, "The container log response is malformed.", false},
	DispatchInvalidRequest:         {Validation, "The dispatcher request is invalid.", false},
	DispatchUnsupportedSchema:      {Dependency, "The dispatcher protocol version is incompatible.", false},
	DispatchOperationRefused:       {Policy, "The dispatcher operation is not allowed.", false},
	DispatchRootRefused:            {Policy, "The host dispatcher cannot run as root.", false},
	TransportInvalidTarget:         {Validation, "The SSH target configuration is invalid.", false},
	TransportFailure:               {Operational, "The SSH transport failed; reconcile before retrying any mutation.", false},
	TransportInvalidResponse:       {Operational, "The SSH dispatcher response is invalid.", false},
	OfflineRequired:                {Validation, "Choose --target NAME for connected planning, or use --offline with --snapshot and --policy.", false},
	InternalError:                  {Operational, "The operation failed.", false},
	InvalidUsage:                   {Validation, "Invalid command or arguments. Use --help for usage.", false},
	SpecInvalid:                    {Validation, "The app spec is invalid; error.details names the field and the problem.", false},
	DependencyMissing:              {Dependency, "A required dependency is missing or incompatible.", false},
	PolicyRefused:                  {Policy, "The operation was refused by policy.", false},
	PolicyRegistryDenied:           {Policy, "The image registry or repository is not allowed by operator policy.", false},
	RegistryCredentialsRequired:    {Dependency, "The image registry refused anonymous access or the stored login. Store a login with brine registry-login, then plan again.", false},
	Conflict:                       {StateConflict, "The plan is stale or another operation holds the lock.", true},
	RecoveryRequired:               {Recovery, "Manual recovery is required before continuing.", false},
	DeployStepFailed:               {Operational, "A preparation or release step ended failed or rolled back. Inspect its operation, fix the cause, then run the same deploy again.", false},
	Interrupted:                    {Interruption, "The client was interrupted.", false},
	TUIInteractive:                 {Validation, "tui is interactive; remove --json, --jsonl and --no-input", false},
	TUITerminalRequired:            {Validation, "tui requires terminal input and output.", false},
	InputRequired:                  {Validation, "Interactive input is required; supply explicit arguments or use an interactive terminal.", false},
	EnrollmentRefused:              {Policy, "Enrollment refused by host inventory; error.details names each refused host fact.", false},
}

// Error keeps the cause for reconciliation without exposing it in presentations.
// Codes select fixed messages; external values never become message text.
type Error struct {
	code       Code
	cause      error
	transport  *TransportDiagnostics
	spec       *SpecDiagnostics
	enrollment *EnrollmentDiagnostics
}

func New(code Code, cause error) *Error {
	if _, ok := descriptions[code]; !ok {
		code = InternalError
	}
	return &Error{code: code, cause: cause}
}

// TransportDiagnostics contains only client-generated metadata and sanitized SSH diagnostics.
type TransportDiagnostics struct {
	Operation     string `json:"operation"`
	Reason        string `json:"reason"`
	SSHStderrTail string `json:"ssh_stderr_tail,omitempty"`
}

func TransportError(cause error, diagnostics TransportDiagnostics) *Error {
	e := New(TransportFailure, cause)
	e.transport = &diagnostics
	return e
}

// SpecDiagnostics names a refused app spec field. The spec parser owns every
// value: field paths, reasons and problems are fixed strings, never TOML input.
type SpecDiagnostics struct {
	Field   string `json:"field"`
	Reason  string `json:"reason"`
	Problem string `json:"problem"`
}

func SpecError(cause error, diagnostics SpecDiagnostics) *Error {
	e := New(SpecInvalid, cause)
	e.spec = &diagnostics
	return e
}

// EnrollmentDiagnostics lists the host facts that refused enrollment. The
// enrollment planner owns every fact name and reason; host output never
// becomes diagnostic text.
type EnrollmentDiagnostics struct {
	Facts []RefusedFact `json:"facts"`
}

// RefusedFact names one host fact and why enrollment refused it: missing,
// unknown (its probe failed or timed out), unsupported, or conflict.
type RefusedFact struct {
	Fact   string `json:"fact"`
	Reason string `json:"reason"`
}

func EnrollmentRefusal(cause error, diagnostics EnrollmentDiagnostics) *Error {
	e := New(EnrollmentRefused, cause)
	e.enrollment = &diagnostics
	return e
}

func (e *Error) Error() string {
	if e.spec != nil {
		return "The app spec is invalid at " + e.spec.Field + ": " + e.spec.Problem + " (" + e.spec.Reason + ")."
	}
	if e.enrollment != nil {
		return "Enrollment refused by host inventory: " + e.enrollment.String() + "."
	}
	return descriptions[e.Code()].message
}

func (d EnrollmentDiagnostics) String() string {
	facts := make([]string, 0, len(d.Facts))
	for _, fact := range d.Facts {
		facts = append(facts, fact.Fact+" "+fact.Reason)
	}
	return strings.Join(facts, ", ")
}

// Details returns the typed error details: *TransportDiagnostics,
// *SpecDiagnostics, *EnrollmentDiagnostics, or nil.
func (e *Error) Details() any {
	if e.transport != nil {
		return e.transport
	}
	if e.spec != nil {
		return e.spec
	}
	if e.enrollment != nil {
		return e.enrollment
	}
	return nil
}

func (e *Error) Unwrap() error      { return e.cause }
func (e *Error) Category() Category { return descriptions[e.Code()].category }
func (e *Error) Code() Code {
	if _, ok := descriptions[e.code]; !ok {
		return InternalError
	}
	return e.code
}

func Classify(err error) *Error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return New(Interrupted, err)
	}
	var domain *Error
	if errors.As(err, &domain) {
		return domain
	}
	return New(InternalError, err)
}

func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	return int(Classify(err).Category())
}

type MachineError struct {
	Code      Code   `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Details   any    `json:"details,omitempty"`
}

type Envelope struct {
	SchemaVersion int           `json:"schema_version"`
	Command       string        `json:"command"`
	OK            bool          `json:"ok"`
	Data          any           `json:"data"`
	Error         *MachineError `json:"error"`
}

func Success(command string, data any) Envelope {
	return Envelope{SchemaVersion: SchemaVersion, Command: command, OK: true, Data: data}
}

func Failure(command string, err error) Envelope {
	domain := Classify(err)
	d := descriptions[domain.Code()]
	return Envelope{SchemaVersion: SchemaVersion, Command: command, Error: &MachineError{Code: domain.Code(), Message: d.message, Retryable: d.retryable, Details: domain.Details()}}
}

// KnownCode reports whether a machine error belongs to this result schema.
func KnownCode(code Code) bool { _, ok := descriptions[code]; return ok }
