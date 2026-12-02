package dispatch

import "time"

// SQLiteBackupStatusTimeout covers listing (15s), dry-run (30s), service/store
// observations, disposal and serialization. Child failures leave time to report.
const SQLiteBackupStatusTimeout = time.Minute

const RequestTimeout = 15 * time.Second

// PlanWorkTimeout covers read-only planning, which resolves images and reads
// inventory. A Raspberry Pi measured 12 to 16 seconds for that work. Deployment
// review, resume checkpoints and data preparation planning do the same work plus
// data observations. The registry resolver's own cap shares this budget.
const PlanWorkTimeout = time.Minute
const ReviewCleanupTimeout = 70 * time.Second
const SSHConnectTimeout = 5 * time.Second

func OperationTimeout(operation string) time.Duration {
	switch operation {
	case "sqlite_backup_status":
		return SQLiteBackupStatusTimeout
	case "plan", "lifecycle", "rollback", "deploy_state", "deploy_checkpoint", "data_prepare_plan":
		return PlanWorkTimeout
	default:
		return RequestTimeout
	}
}

func CallTimeout(operation string) time.Duration {
	work := OperationTimeout(operation)
	if work == RequestTimeout {
		return RequestTimeout
	}
	return RequestTimeout + work + ReviewCleanupTimeout + SSHConnectTimeout
}
