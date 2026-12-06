package ops

import (
	"encoding/json"
	"regexp"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

var initializationPlanID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var initializationReceiptID = regexp.MustCompile(`^[a-f0-9]{32}$`)

const MaxTaskOutcomeBytes = 65536

// TaskOutcome carries either a closed, typed receipt or a fixed safe error code.
// A failed restore test adds its bounded diagnostics. Subprocess output and
// credential packets have no representation here.
type TaskOutcome struct {
	Receipt json.RawMessage                `json:"receipt,omitempty"`
	Error   result.Code                    `json:"error,omitempty"`
	Details *result.RestoreTestDiagnostics `json:"details,omitempty"`
}

// FailedTaskOutcome records err's code, and a restore test's diagnostics.
func FailedTaskOutcome(kind Kind, err error) TaskOutcome {
	domain := result.Classify(err)
	outcome := TaskOutcome{Error: domain.Code()}
	if details, ok := domain.Details().(*result.RestoreTestDiagnostics); ok && kind == RestoreTest {
		outcome.Details = details
	}
	return outcome
}

// Err rebuilds the failure a terminal outcome records.
func (o TaskOutcome) Err() error {
	if o.Details != nil {
		return result.RestoreTestError(nil, *o.Details)
	}
	return result.New(o.Error, nil)
}

// DecodeTaskReceipt checks a receipt against the stored operation it
// completed, requester included.
func DecodeTaskReceipt(op Operation, raw json.RawMessage) (any, error) {
	return decodeTaskReceipt(op, raw, false)
}

// DecodeWireTaskReceipt checks a receipt against an operation read over the
// wire. That form never carries a requester; the host compared it before
// answering, so every other task field must still match.
func DecodeWireTaskReceipt(op Operation, raw json.RawMessage) (any, error) {
	return decodeTaskReceipt(op, raw, true)
}

func decodeTaskReceipt(op Operation, raw json.RawMessage, wire bool) (any, error) {
	switch op.Kind {
	case SQLiteRetire, SQLiteRetireResolve:
		receipt, err := archive.DecodeRemovalReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || op.Kind == SQLiteRetire && receipt.AttemptOperationID != op.ID || op.Kind == SQLiteRetireResolve && receipt.AttemptOperationID != op.RecoveryOf {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case SQLitePrepare, SQLitePrepareAbandon:
		receipt, err := sqliteprep.DecodeReceipt(raw)
		task := sqliteprep.Task{OperationID: op.ID, Kind: sqliteprep.TaskKind(op.Kind), Requester: op.Requester, App: op.App, InputSHA256: op.SecretRef}
		if wire && op.Requester == "" {
			task.Requester = receipt.Task.Requester
		}
		if err != nil || receipt.Task != task {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case DataInitApply:
		if _, err := strictjson.Object(raw, "id", "plan_id", "state", "fence_id"); err != nil {
			return nil, strictjson.ErrObject
		}
		var receipt datainit.Operation
		if json.Unmarshal(raw, &receipt) != nil || receipt.ID != op.ID || !initializationReceiptID.MatchString(string(receipt.Fence)) || receipt.PlanID != op.SecretRef || !initializationPlanID.MatchString(receipt.PlanID) || receipt.State != "succeeded" {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case RestoreTest:
		receipt, err := restore.DecodeReceipt(raw)
		if err != nil || receipt.OperationID != op.ID {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case CredentialActivation:
		receipt, err := backupcredentials.DecodeReceipt(raw)
		if err != nil || receipt.Scope.App != op.App || receipt.PlanID != op.SecretRef {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	default:
		return nil, strictjson.ErrObject
	}
}

// Valid checks an outcome against the stored operation it completed.
func (o TaskOutcome) Valid(op Operation) bool { return o.valid(op, false) }

// ValidOnWire checks an outcome against an operation read over the wire.
func (o TaskOutcome) ValidOnWire(op Operation) bool { return o.valid(op, true) }

func (o TaskOutcome) valid(op Operation, wire bool) bool {
	if !op.Kind.IsTask() || !op.State.IsTerminal() {
		return false
	}
	if o.Details != nil && (op.Kind != RestoreTest || o.Error != result.RestoreTestFailed || !o.Details.Valid()) {
		return false
	}
	if o.Error != "" {
		return len(o.Receipt) == 0 && op.State != Succeeded && result.KnownCode(o.Error)
	}
	if op.State != Succeeded {
		return false
	}
	if wire {
		_, err := DecodeWireTaskReceipt(op, o.Receipt)
		return err == nil
	}
	_, err := DecodeTaskReceipt(op, o.Receipt)
	return err == nil
}

// DecodeTaskOutcome decodes an outcome for the stored operation it completed.
func DecodeTaskOutcome(op Operation, raw []byte) (TaskOutcome, error) {
	return decodeTaskOutcome(op, raw, false)
}

// DecodeWireTaskOutcome decodes an outcome for an operation read over the wire.
func DecodeWireTaskOutcome(op Operation, raw []byte) (TaskOutcome, error) {
	return decodeTaskOutcome(op, raw, true)
}

func decodeTaskOutcome(op Operation, raw []byte, wire bool) (TaskOutcome, error) {
	if len(raw) == 0 || len(raw) > MaxTaskOutcomeBytes {
		return TaskOutcome{}, strictjson.ErrObject
	}
	var o TaskOutcome
	if json.Unmarshal(raw, &o) != nil {
		return TaskOutcome{}, strictjson.ErrObject
	}
	fields := []string{"receipt"}
	if o.Error != "" {
		fields = []string{"error"}
	}
	if o.Details != nil {
		fields = append(fields, "details")
	}
	if _, err := strictjson.Object(raw, fields...); err != nil || !o.valid(op, wire) {
		return TaskOutcome{}, strictjson.ErrObject
	}
	return o, nil
}
