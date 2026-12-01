package dispatch

import (
	"fmt"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

func TestRetiredOperationsRefuseBeforeComposition(t *testing.T) {
	for _, op := range []string{
		"cdn_context", "cdn_plan", "cdn_apply", "cdn_next", "cdn_seal",
		"cdn_result", "cdn_inspect", "cdn_proof", "cdn_status",
		"engine_stop", "module_publish_plan", "module_publish_apply",
		"module_publish_inspect", "module_publish_resolve",
		"native_point", "native_backup_inspect", "native_backup_review",
		"native_backup_resolve", "native_backup_status", "native_backup_policy_plan",
		"native_backup_activate", "native_material_plan", "native_material_activate",
		"native_material_set", "native_material_status", "native_recovery_set",
		"native_capture", "native_prepare", "native_prepare_abandon", "native_restore_test",
		"native_retire_plan", "native_retire", "native_retire_inspect", "native_retire_resolve",
		"native_live_restore_review_resolution", "native_live_restore_resolve",
		"native_live_restore_plan", "native_live_restore", "native_live_restore_inspect",
	} {
		t.Run(op, func(t *testing.T) {
			raw := fmt.Appendf(nil, `{"schema_version":1,"op":%q,"request_id":"request","args":{}}`, op)
			_, err := DecodeRequest(raw)
			if result.Classify(err).Code() != result.DispatchOperationRefused {
				t.Fatalf("retired operation returned %v", err)
			}
			if _, known := ClassOf(op); known {
				t.Fatal("retired operation has a dispatch class")
			}
		})
	}
}
