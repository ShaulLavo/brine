package ops

import (
	"encoding/json"
	"github.com/ShaulLavo/brine/internal/drop"
	"regexp"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/datapublish"
	"github.com/ShaulLavo/brine/internal/liverestore"
	"github.com/ShaulLavo/brine/internal/nativecapture"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

var initializationPlanID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var initializationReceiptID = regexp.MustCompile(`^[a-f0-9]{32}$`)

const MaxTaskOutcomeBytes = 65536

// TaskOutcome carries either a closed, typed receipt or a fixed safe error code.
// Subprocess output and credential packets have no representation here.
type TaskOutcome struct {
	Receipt json.RawMessage `json:"receipt,omitempty"`
	Error   result.Code     `json:"error,omitempty"`
}

func DecodeTaskReceipt(op Operation, raw json.RawMessage) (any, error) {
	switch op.Kind {
	case DropApply, DropResolve:
		return decodeDropTaskReceipt(op, raw)
	case DropUploadPrepare:
		receipt, err := DecodeDropPreparationReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || receipt.PlanID != op.SecretRef {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case SQLiteRetire, SQLiteRetireResolve:
		receipt, err := archive.DecodeRemovalReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || op.Kind == SQLiteRetire && receipt.AttemptOperationID != op.ID || op.Kind == SQLiteRetireResolve && receipt.AttemptOperationID != op.RecoveryOf {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case SQLitePrepare, SQLitePrepareAbandon:
		receipt, err := sqliteprep.DecodeReceipt(raw)
		task := sqliteprep.Task{OperationID: op.ID, Kind: sqliteprep.TaskKind(op.Kind), Requester: op.Requester, App: op.App, InputSHA256: op.SecretRef}
		if err != nil || receipt.Task != task {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case NativePrepareAbandon:
		receipt, err := nativecapture.DecodeAbandonReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || receipt.InputSHA256 != op.SecretRef {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case ArchiveMaintenanceApply, ArchiveMaintenanceResolve:
		receipt, err := archive.DecodeMaintenanceReceipt(raw)
		if err != nil || receipt.Kind != string(op.Kind) || receipt.OperationID != op.ID || receipt.PlanID != op.SecretRef || receipt.OriginalOperationID != op.RecoveryOf {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case NativeBackupResolve:
		receipt, err := nativecapture.DecodeBackupResolutionReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || receipt.ReviewID != op.SecretRef || receipt.OriginalOperationID != op.RecoveryOf {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case NativeRetire, NativeRetireResolve:
		receipt, err := archive.DecodeTaskReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || receipt.PlanID != op.SecretRef || receipt.OriginalOperationID != op.RecoveryOf {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case NativeRecoverySet:
		receipt, err := nativecapture.DecodeRecoveryReceipt(raw)
		if err != nil || receipt.OperationID != op.ID {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case NativeBackupActivate:
		receipt, err := nativecapture.DecodeBackupPolicyReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || receipt.PlanID != op.SecretRef {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case NativeLiveRestore, NativeLiveRestoreResolve:
		receipt, err := liverestore.DecodeReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || receipt.PlanID != op.SecretRef || receipt.OriginalOperationID != op.RecoveryOf {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case ModulePublishApply, ModulePublishResolve:
		receipt, err := datapublish.DecodeTaskReceipt(raw)
		if err != nil || receipt.Kind != string(op.Kind) || receipt.OperationID != op.ID || receipt.PlanID != op.SecretRef || op.Kind == ModulePublishResolve && receipt.ApplyOperationID != op.RecoveryOf {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case NativeCapture, NativeRestoreTest, NativePrepare:
		receipt, err := nativecapture.DecodeTaskReceipt(raw)
		if err != nil || receipt.OperationID != op.ID || receipt.Kind != string(op.Kind) {
			return nil, strictjson.ErrObject
		}
		return receipt, nil
	case DataInitApply:
		if _, err := strictjson.Object(raw, "id", "plan_id", "state", "fence_id"); err != nil {
			return nil, strictjson.ErrObject
		}
		var receipt datainit.Operation
		if json.Unmarshal(raw, &receipt) != nil || !initializationReceiptID.MatchString(receipt.ID) || !initializationReceiptID.MatchString(string(receipt.Fence)) || receipt.PlanID != op.SecretRef || !initializationPlanID.MatchString(receipt.PlanID) || receipt.State != "succeeded" {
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

func (o TaskOutcome) Valid(op Operation) bool {
	if !op.Kind.IsTask() || !op.State.IsTerminal() {
		return false
	}
	if o.Error != "" {
		return len(o.Receipt) == 0 && op.State != Succeeded && result.KnownCode(o.Error)
	}
	if op.State != Succeeded {
		return false
	}
	_, err := DecodeTaskReceipt(op, o.Receipt)
	return err == nil
}

func DecodeTaskOutcome(op Operation, raw []byte) (TaskOutcome, error) {
	if len(raw) == 0 || len(raw) > MaxTaskOutcomeBytes {
		return TaskOutcome{}, strictjson.ErrObject
	}
	var o TaskOutcome
	if json.Unmarshal(raw, &o) != nil {
		return TaskOutcome{}, strictjson.ErrObject
	}
	field := "receipt"
	if o.Error != "" {
		field = "error"
	}
	if _, err := strictjson.Object(raw, field); err != nil || !o.Valid(op) {
		return TaskOutcome{}, strictjson.ErrObject
	}
	return o, nil
}

func decodeDropTaskReceipt(op Operation, raw json.RawMessage) (any, error) {
	if op.Kind == DropResolve {
		if prepared, err := DecodeDropPreparationReceipt(raw); err == nil && prepared.OperationID == op.ID && prepared.PlanID == op.SecretRef && prepared.RecoveryOf == op.RecoveryOf {
			return prepared, nil
		}
	}
	receipt, err := drop.DecodeReceipt(raw)
	if err != nil || string(receipt.OperationID) != op.ID || receipt.PlanID != op.SecretRef || string(receipt.RecoveryOf) != op.RecoveryOf || op.Kind == DropApply && string(receipt.AttemptOperationID) != op.ID {
		return nil, strictjson.ErrObject
	}
	return receipt, nil
}
