package store

import (
	"context"
	"database/sql"
)

func migratePersistentExecution(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
ALTER TABLE data_sqlite_root_qualifications ADD COLUMN source_operation_id TEXT REFERENCES operations(id);
DROP TRIGGER data_sqlite_root_qualifications_exact;
CREATE TRIGGER data_sqlite_root_qualifications_exact BEFORE INSERT ON data_sqlite_root_qualifications
WHEN NOT EXISTS(SELECT 1 FROM operations o
 JOIN data_databases d ON d.id=NEW.database_id JOIN data_incarnations i ON i.id=d.incarnation_id
 WHERE o.id=NEW.operation_id AND o.state='preparing' AND o.secret_ref='' AND o.requester<>'' AND o.plan_id=NEW.plan_id AND o.app=i.app
 AND json_extract(NEW.canonical,'$.operation_id')=o.id AND json_extract(NEW.canonical,'$.plan_id')=o.plan_id
 AND json_extract(NEW.canonical,'$.requester')=o.requester AND json_extract(NEW.canonical,'$.app')=o.app
 AND json_extract(NEW.canonical,'$.database_id')=d.id AND json_extract(NEW.canonical,'$.incarnation_id')=d.incarnation_id
 AND json_extract(NEW.canonical,'$.allocation_sha256')=NEW.allocation_sha256
 AND ((o.kind='deploy' AND o.recovery_of='' AND NEW.source_operation_id IS NULL AND json_type(NEW.canonical,'$.source_operation_id') IS NULL)
 OR (o.kind='resolve' AND o.recovery_of<>'' AND NEW.source_operation_id IS NOT NULL
 AND json_extract(NEW.canonical,'$.source_operation_id')=NEW.source_operation_id
 AND json_extract(NEW.canonical,'$.origin')='release_baseline'
 AND EXISTS(SELECT 1 FROM operations source JOIN operations parent ON parent.id=o.recovery_of
 WHERE source.id=NEW.source_operation_id AND source.kind='deploy' AND source.recovery_of='' AND source.state='recovery_required'
 AND source.requester=o.requester AND source.app=o.app AND source.plan_id=o.plan_id AND source.secret_ref=''
 AND parent.state='recovery_required' AND parent.kind IN ('deploy','resolve') AND parent.requester=o.requester
 AND parent.app=o.app AND parent.plan_id=o.plan_id AND parent.secret_ref='')
 AND EXISTS(SELECT 1 FROM events e WHERE e.operation_id=o.id AND e.seq=(SELECT min(seq) FROM events WHERE operation_id=o.id)
 AND e.kind='resolution' AND json_extract(e.payload,'$.operation_id')=o.recovery_of))))
BEGIN SELECT RAISE(ABORT,'SQLite root qualification scope'); END;
UPDATE schema_version SET version=41;`)
	return err
}
