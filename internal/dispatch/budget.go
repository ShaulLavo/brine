package dispatch

import "time"

// SQLiteBackupStatusTimeout covers listing (15s), dry-run (30s), service/store
// observations, disposal and serialization. Child failures leave time to report.
const SQLiteBackupStatusTimeout = time.Minute

const RequestTimeout = 15 * time.Second
const ReviewWorkTimeout = 9 * time.Minute

// PlanWorkTimeout covers read-only planning, which resolves images and reads
// inventory. A Raspberry Pi measured 12 to 16 seconds for that work.
const PlanWorkTimeout = time.Minute
const ReviewCleanupTimeout = 70 * time.Second
const SSHConnectTimeout = 5 * time.Second
const NativeMaterialPullTimeout = 2 * time.Minute
const NativeMaterialWorkTimeout = NativeMaterialPullTimeout + RequestTimeout
const NativeMaterialCleanupTimeout = 5 * time.Second

func OperationTimeout(operation string) time.Duration {
	switch operation {
	case "sqlite_backup_status":
		return SQLiteBackupStatusTimeout
	case "module_publish_plan", "native_backup_inspect", "native_backup_review":
		return ReviewWorkTimeout
	case "native_material_set":
		return NativeMaterialWorkTimeout
	case "plan", "lifecycle", "rollback", "drop_plan", "drop_upload_plan":
		return PlanWorkTimeout
	default:
		return RequestTimeout
	}
}

func CallTimeout(operation string) time.Duration {
	if operation == "native_material_set" {
		return RequestTimeout + NativeMaterialWorkTimeout + NativeMaterialCleanupTimeout + SSHConnectTimeout
	}
	work := OperationTimeout(operation)
	if work == RequestTimeout {
		return RequestTimeout
	}
	return RequestTimeout + work + ReviewCleanupTimeout + SSHConnectTimeout
}
