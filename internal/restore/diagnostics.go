package restore

import (
	"context"
	"errors"

	"github.com/ShaulLavo/brine/internal/result"
)

// reasonChecks assigns every engine reason to the check that refused it.
// TestEveryReasonHasACheck keeps this table complete.
var reasonChecks = map[string]string{
	"invalid_request":            result.RestoreCheckSource,
	"invalid_source":             result.RestoreCheckSource,
	"invalid_barrier":            result.RestoreCheckSource,
	"invalid_coverage":           result.RestoreCheckSource,
	"invalid_latest_source":      result.RestoreCheckSource,
	"invalid_verification":       result.RestoreCheckSource,
	"invalid_invariant":          result.RestoreCheckSource,
	"invalid_sentinel":           result.RestoreCheckSource,
	"invalid_snapshot":           result.RestoreCheckSource,
	"invalid_empty_point":        result.RestoreCheckSource,
	"invalid_empty_proof":        result.RestoreCheckSource,
	"invalid_destination":        result.RestoreCheckSource,
	"destination_requires_https": result.RestoreCheckSource,
	"binding_unavailable":        result.RestoreCheckSource,
	"binding_mismatch":           result.RestoreCheckSource,
	"snapshot_scope_or_size":     result.RestoreCheckSource,
	"engine_mismatch":            result.RestoreCheckSource,

	"credentials_unavailable":          result.RestoreCheckCredentials,
	"invalid_credentials":              result.RestoreCheckCredentials,
	"credential_lifetime_insufficient": result.RestoreCheckCredentials,
	"remote_access_request":            result.RestoreCheckCredentials,
	"remote_access_refused":            result.RestoreCheckCredentials,
	"remote_access_failed":             result.RestoreCheckCredentials,
	"remote_access_response":           result.RestoreCheckCredentials,
	"remote_access_scope":              result.RestoreCheckCredentials,

	"litestream_version":               result.RestoreCheckRestorePoint,
	"litestream_command_failed":        result.RestoreCheckRestorePoint,
	"restore_config":                   result.RestoreCheckRestorePoint,
	"restore_config_cleanup":           result.RestoreCheckRestorePoint,
	"ltx_plan_failed":                  result.RestoreCheckRestorePoint,
	"ltx_point_not_exact":              result.RestoreCheckRestorePoint,
	"ltx_restore_failed":               result.RestoreCheckRestorePoint,
	"ltx_receipt_mismatch":             result.RestoreCheckRestorePoint,
	"empty_snapshot":                   result.RestoreCheckRestorePoint,
	"not_empty":                        result.RestoreCheckRestorePoint,
	"snapshot_request":                 result.RestoreCheckRestorePoint,
	"snapshot_http_status":             result.RestoreCheckRestorePoint,
	"snapshot_download_failed":         result.RestoreCheckRestorePoint,
	"snapshot_size_mismatch":           result.RestoreCheckRestorePoint,
	"snapshot_hash_mismatch":           result.RestoreCheckRestorePoint,
	"snapshot_output":                  result.RestoreCheckRestorePoint,
	"snapshot_sync_failed":             result.RestoreCheckRestorePoint,
	"snapshot_upload_unknown":          result.RestoreCheckRestorePoint,
	"snapshot_create_only_failed":      result.RestoreCheckRestorePoint,
	"snapshot_create_only_unsupported": result.RestoreCheckRestorePoint,

	"invalid_workspace":                         result.RestoreCheckWorkspace,
	"workspace_unavailable":                     result.RestoreCheckWorkspace,
	"workspace_not_private":                     result.RestoreCheckWorkspace,
	"workspace_owner":                           result.RestoreCheckWorkspace,
	"workspace_identity":                        result.RestoreCheckWorkspace,
	"workspace_changed":                         result.RestoreCheckWorkspace,
	"workspace_cleanup":                         result.RestoreCheckWorkspace,
	"workspace_close":                           result.RestoreCheckWorkspace,
	"operation_directory_exists_or_unavailable": result.RestoreCheckWorkspace,
	"invalid_output":                            result.RestoreCheckWorkspace,
	"invalid_output_owner":                      result.RestoreCheckWorkspace,
	"invalid_output_lifetime":                   result.RestoreCheckWorkspace,
	"output_mode":                               result.RestoreCheckWorkspace,
	"unexpected_output_sibling":                 result.RestoreCheckWorkspace,
	"sqlite_open":                               result.RestoreCheckWorkspace,
	"sqlite_close":                              result.RestoreCheckWorkspace,
	"sqlite_read_only":                          result.RestoreCheckWorkspace,
	"sqlite_transaction":                        result.RestoreCheckWorkspace,

	"integrity_check":   result.RestoreCheckIntegrity,
	"foreign_key_check": result.RestoreCheckForeignKeys,

	"schema_unobservable": result.RestoreCheckSchema,
	"schema_mismatch":     result.RestoreCheckSchema,
	"sentinel_check":      result.RestoreCheckSchema,
	"sentinel_missing":    result.RestoreCheckSchema,
	"sentinel_mismatch":   result.RestoreCheckSchema,

	"invariant_table_missing":  result.RestoreCheckInvariant,
	"invariant_column_missing": result.RestoreCheckInvariant,
	"invariant_query_failed":   result.RestoreCheckInvariant,
	"invariant_failed":         result.RestoreCheckInvariant,

	"deadline": result.RestoreCheckTimeout,
}

// timedOut marks a failure that happened after the test's deadline passed.
// The step that failed stays its reason.
type timedOut struct{ err error }

func (t *timedOut) Error() string { return "restore test deadline: " + t.err.Error() }
func (t *timedOut) Unwrap() error { return t.err }

// Diagnose names the check behind a failed restore test. A failure after the
// test's deadline is a timeout that keeps the failed step as its reason. An
// error that carries no engine reason is a timeout when its deadline passed
// and an internal failure otherwise.
func Diagnose(err error) result.RestoreTestDiagnostics {
	var late *timedOut
	if errors.As(err, &late) {
		d := diagnose(late.err)
		if d.Check == result.RestoreCheckInternal {
			d.Reason = "deadline"
		}
		return result.RestoreTestDiagnostics{Check: result.RestoreCheckTimeout, Reason: d.Reason}
	}
	return diagnose(err)
}

func diagnose(err error) result.RestoreTestDiagnostics {
	var refusal *Error
	if errors.As(err, &refusal) {
		if check, ok := reasonChecks[refusal.Code]; ok {
			return result.RestoreTestDiagnostics{Check: check, Reason: refusal.Code, Invariant: refusal.Invariant, Schema: refusal.Schema}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return result.RestoreTestDiagnostics{Check: result.RestoreCheckTimeout, Reason: "deadline"}
	}
	return result.RestoreTestDiagnostics{Check: result.RestoreCheckInternal, Reason: "unclassified"}
}
