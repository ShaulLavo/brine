package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

func migrateSQLiteChanges(ctx context.Context, tx *sql.Tx) error {
	if err := extendSQLiteChangeOperations(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, sqliteChangeSchema+sqliteChangeExclusionSQL); err != nil {
		return err
	}
	for _, table := range sqliteChangeTables {
		if _, err := tx.ExecContext(ctx, "CREATE TRIGGER "+table+"_no_update BEFORE UPDATE ON "+table+" BEGIN SELECT RAISE(ABORT,'immutable SQLite change record'); END; CREATE TRIGGER "+table+"_no_delete BEFORE DELETE ON "+table+" BEGIN SELECT RAISE(ABORT,'immutable SQLite change record'); END;"); err != nil {
			return err
		}
	}
	if err := appendSQLiteChangeConsumerBranch(ctx, tx, "data_sqlite_point_consumers_identity", sqliteChangeConsumerSQL); err != nil {
		return err
	}
	if err := appendSQLiteChangeConsumerBranch(ctx, tx, "data_sqlite_consumer_completions_exact", sqliteChangeCompletionSQL); err != nil {
		return err
	}
	if err := extendSQLiteChangePreparationEpoch(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE schema_version SET version=38")
	return err
}

func extendSQLiteChangeOperations(ctx context.Context, tx *sql.Tx) error {
	var ddl string
	if err := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name='operations'").Scan(&ddl); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT sql FROM sqlite_master WHERE tbl_name='operations' AND type IN ('trigger','index') AND sql IS NOT NULL ORDER BY name")
	if err != nil {
		return err
	}
	var attached []string
	for rows.Next() {
		var statement string
		if err = rows.Scan(&statement); err != nil {
			return errors.Join(err, rows.Close())
		}
		attached = append(attached, statement)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	old := "'sqlite_retire','sqlite_retire_resolve'"
	if !strings.Contains(ddl, old) {
		return &IntegrityError{}
	}
	at := strings.Index(ddl, "(")
	if at < 0 {
		return &IntegrityError{}
	}
	ddl = "CREATE TABLE operations_v38 " + ddl[at:]
	ddl = strings.ReplaceAll(ddl, old, old+",'sqlite_migrate','sqlite_change_resolve'")
	ddl = strings.ReplaceAll(ddl, "kind='sqlite_retire_resolve'", "kind IN ('sqlite_retire_resolve','sqlite_change_resolve')")
	ddl = strings.ReplaceAll(ddl, "kind<>'sqlite_retire_resolve'", "kind NOT IN ('sqlite_retire_resolve','sqlite_change_resolve')")
	if _, err = tx.ExecContext(ctx, ddl+`; INSERT INTO operations_v38 SELECT * FROM operations; DROP TABLE operations;
 PRAGMA legacy_alter_table=ON; ALTER TABLE operations_v38 RENAME TO operations; PRAGMA legacy_alter_table=OFF;`); err != nil {
		return err
	}
	for _, statement := range attached {

		if _, err = tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// Only the first negative EXISTS predicate is extended. Later exclusion arms
// remain outside it and retain their original meaning.
func appendSQLiteChangeConsumerBranch(ctx context.Context, tx *sql.Tx, name, branch string) error {
	var original string
	if err := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='trigger' AND name=?", name).Scan(&original); err != nil {
		return err
	}
	updated, err := sqliteChangeConsumerDDL(original, branch)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DROP TRIGGER "+name+"; "+updated)
	return err
}
func sqliteChangeConsumerDDL(original, branch string) (string, error) {
	head, predicate, found := strings.Cut(original, "WHEN NOT ")
	if !found || !strings.HasPrefix(predicate, "(") {
		return "", &IntegrityError{}
	}
	for _, separator := range []string{"\n OR EXISTS", "\nBEGIN"} {
		guard, rest, found := strings.Cut(predicate, separator)
		if found {
			return head + "WHEN NOT (" + guard + " OR EXISTS (" + branch + "))" + separator + rest, nil
		}
	}
	return "", &IntegrityError{}
}

func extendSQLiteChangePreparationEpoch(ctx context.Context, tx *sql.Tx) error {
	var ddl string
	if err := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE name='data_sqlite_preparations_fence'").Scan(&ddl); err != nil {
		return err
	}
	old := "b.epoch_id=NEW.epoch_id"
	if strings.Count(ddl, old) != 1 {
		return &IntegrityError{}
	}
	updated := strings.Replace(ddl, old, `COALESCE((SELECT json_extract(c.canonical,'$.epoch_id') FROM data_replica_commits c WHERE c.binding_id=b.id ORDER BY c.version DESC LIMIT 1),b.epoch_id)=NEW.epoch_id`, 1)
	_, err := tx.ExecContext(ctx, "DROP TRIGGER data_sqlite_preparations_fence; "+updated)
	return err
}

const sqliteChangeSchema = `
CREATE TABLE data_sqlite_change_reviews(id TEXT PRIMARY KEY CHECK(length(id)=64), canonical BLOB NOT NULL CHECK(length(canonical)<=8388608));
CREATE TABLE data_sqlite_change_plans(id TEXT PRIMARY KEY, kind TEXT NOT NULL CHECK(kind IN ('migrate_schema','live_restore')), requester TEXT NOT NULL, app TEXT NOT NULL, database_id TEXT NOT NULL REFERENCES data_databases(id), review_id TEXT NOT NULL REFERENCES data_sqlite_change_reviews(id), canonical BLOB NOT NULL CHECK(length(canonical)<=65536));
CREATE TABLE data_sqlite_change_inputs(id TEXT PRIMARY KEY CHECK(length(id)=64), app TEXT NOT NULL, plan_id TEXT NOT NULL REFERENCES data_sqlite_change_plans(id), original_operation_id TEXT NOT NULL, disposition TEXT NOT NULL CHECK(disposition IN ('','continue','abandon')), canonical BLOB NOT NULL CHECK(length(canonical)<=4096), CHECK((original_operation_id='')=(disposition='')));
CREATE TABLE data_sqlite_change_attempts(operation_id TEXT PRIMARY KEY REFERENCES operations(id), plan_id TEXT NOT NULL UNIQUE REFERENCES data_sqlite_change_plans(id), preparation_id TEXT NOT NULL UNIQUE REFERENCES data_sqlite_preparations(id), binding_id TEXT NOT NULL REFERENCES data_replica_bindings(id), source_epoch_id TEXT NOT NULL, new_epoch_id TEXT NOT NULL UNIQUE, canonical BLOB NOT NULL CHECK(length(canonical)<=4096));
CREATE TABLE data_sqlite_epochs(epoch_id TEXT PRIMARY KEY, binding_id TEXT NOT NULL REFERENCES data_replica_bindings(id), predecessor TEXT NOT NULL, operation_id TEXT NOT NULL UNIQUE REFERENCES data_sqlite_change_attempts(operation_id), endpoint TEXT NOT NULL, bucket TEXT NOT NULL, prefix TEXT NOT NULL, UNIQUE(endpoint,bucket,prefix), CHECK(epoch_id<>predecessor));
CREATE TABLE data_sqlite_change_constructions(operation_id TEXT NOT NULL UNIQUE REFERENCES data_sqlite_change_attempts(operation_id),sha256 TEXT NOT NULL CHECK(length(sha256)=64),canonical BLOB NOT NULL CHECK(length(canonical)<=4096),PRIMARY KEY(operation_id,sha256));
CREATE TABLE data_sqlite_change_construction_disposals(operation_id TEXT NOT NULL,construction_sha256 TEXT NOT NULL,proof_sha256 TEXT NOT NULL,PRIMARY KEY(operation_id,construction_sha256),FOREIGN KEY(operation_id,construction_sha256) REFERENCES data_sqlite_change_constructions(operation_id,sha256),FOREIGN KEY(operation_id,proof_sha256) REFERENCES data_sqlite_change_proofs(operation_id,sha256));
CREATE TABLE data_sqlite_change_proofs(operation_id TEXT NOT NULL REFERENCES data_sqlite_change_attempts(operation_id), sha256 TEXT NOT NULL CHECK(length(sha256)=64), canonical BLOB NOT NULL CHECK(length(canonical)<=65536), PRIMARY KEY(operation_id,sha256));
CREATE TABLE data_sqlite_change_capacity_checks(operation_id TEXT NOT NULL,sequence INTEGER NOT NULL,stage TEXT NOT NULL,sha256 TEXT NOT NULL CHECK(length(sha256)=64),canonical BLOB NOT NULL CHECK(length(canonical)<=8192),PRIMARY KEY(operation_id,sequence),UNIQUE(operation_id,sha256),FOREIGN KEY(operation_id,sequence) REFERENCES data_sqlite_change_events(operation_id,sequence));
CREATE TABLE data_sqlite_change_events(operation_id TEXT NOT NULL REFERENCES data_sqlite_change_attempts(operation_id), sequence INTEGER NOT NULL CHECK(sequence BETWEEN 1 AND 32), stage TEXT NOT NULL CHECK(stage IN ('claimed','stage_intent','staged','preserve_intent','preserved','promote_intent','promoted','units_intent','units_installed','completed','abandon_intent','revert_intent','reverted','abandoned')), sha256 TEXT NOT NULL CHECK(length(sha256)=64), previous_sha256 TEXT NOT NULL CHECK(length(previous_sha256)=64), canonical BLOB NOT NULL CHECK(length(canonical)<=4096), PRIMARY KEY(operation_id,sequence));
CREATE TABLE data_sqlite_epoch_access(id TEXT PRIMARY KEY CHECK(length(id)=64), plan_id TEXT NOT NULL REFERENCES data_sqlite_change_plans(id), binding_id TEXT NOT NULL REFERENCES data_replica_bindings(id), epoch_id TEXT NOT NULL, receipt_id TEXT NOT NULL REFERENCES data_credential_records(id), canonical BLOB NOT NULL CHECK(length(canonical)<=8192));
CREATE TABLE data_sqlite_epoch_activations(epoch_id TEXT PRIMARY KEY REFERENCES data_sqlite_epochs(epoch_id), binding_id TEXT NOT NULL REFERENCES data_replica_bindings(id), version INTEGER NOT NULL, access_id TEXT NOT NULL REFERENCES data_sqlite_epoch_access(id), canonical BLOB NOT NULL CHECK(length(canonical)<=65536), FOREIGN KEY(binding_id,version) REFERENCES data_replica_commits(binding_id,version));
CREATE TABLE data_sqlite_change_completion_authorizations(attempt_operation_id TEXT PRIMARY KEY REFERENCES data_sqlite_change_attempts(operation_id), sha256 TEXT NOT NULL CHECK(length(sha256)=64), canonical BLOB NOT NULL CHECK(length(canonical)<=8192));
CREATE TABLE data_sqlite_change_completions(attempt_operation_id TEXT PRIMARY KEY REFERENCES data_sqlite_change_attempts(operation_id), completing_operation_id TEXT NOT NULL UNIQUE REFERENCES operations(id), outcome TEXT NOT NULL CHECK(outcome IN ('completed','abandoned')), canonical BLOB NOT NULL CHECK(length(canonical)<=4096));
CREATE TABLE data_sqlite_change_resolutions(operation_id TEXT PRIMARY KEY REFERENCES operations(id), original_operation_id TEXT NOT NULL REFERENCES data_sqlite_change_attempts(operation_id), disposition TEXT NOT NULL CHECK(disposition IN ('continue','abandon')), input_id TEXT NOT NULL REFERENCES data_sqlite_change_inputs(id));
CREATE TABLE data_sqlite_change_settlements(operation_id TEXT PRIMARY KEY REFERENCES operations(id), code TEXT NOT NULL);
CREATE TRIGGER data_sqlite_change_events_order BEFORE INSERT ON data_sqlite_change_events
WHEN NEW.sequence<>COALESCE((SELECT max(sequence)+1 FROM data_sqlite_change_events WHERE operation_id=NEW.operation_id),1)
 OR (NEW.sequence=1)<>(NEW.stage='claimed')
 OR EXISTS(SELECT 1 FROM data_sqlite_change_events WHERE operation_id=NEW.operation_id AND stage IN ('completed','abandoned'))
 OR (NEW.sequence>1 AND NEW.previous_sha256<>(SELECT sha256 FROM data_sqlite_change_events WHERE operation_id=NEW.operation_id ORDER BY sequence DESC LIMIT 1))
 OR json_extract(NEW.canonical,'$.sequence')<>NEW.sequence OR json_extract(NEW.canonical,'$.stage')<>NEW.stage OR json_extract(NEW.canonical,'$.previous_sha256')<>NEW.previous_sha256
 OR (NEW.stage NOT IN ('claimed','stage_intent','preserve_intent','promote_intent','units_intent','revert_intent') AND NOT EXISTS(SELECT 1 FROM data_sqlite_change_proofs p WHERE p.operation_id=NEW.operation_id AND p.sha256=json_extract(NEW.canonical,'$.proof_sha256')))
BEGIN SELECT RAISE(ABORT,'SQLite change journal order'); END;
CREATE TRIGGER data_sqlite_change_attempts_exact BEFORE INSERT ON data_sqlite_change_attempts
WHEN NOT EXISTS(SELECT 1 FROM operations o JOIN data_sqlite_change_inputs i ON i.id=o.secret_ref JOIN data_sqlite_change_plans plan ON plan.id=i.plan_id JOIN data_sqlite_preparations p ON p.id=NEW.preparation_id JOIN data_sqlite_prepared_points pt ON pt.preparation_id=p.id JOIN operations previous ON previous.id=p.operation_id JOIN data_fences f ON f.id=p.fence_id
 WHERE o.id=NEW.operation_id AND o.kind='sqlite_migrate' AND o.state='preflight' AND i.original_operation_id='' AND i.disposition='' AND i.app=o.app AND plan.id=NEW.plan_id AND plan.app=o.app AND plan.requester=o.requester
 AND previous.state='succeeded' AND o.requester=json_extract(p.canonical,'$.task.requester') AND o.app=json_extract(p.canonical,'$.task.app') AND f.state='held' AND p.binding_id=NEW.binding_id AND p.epoch_id=NEW.source_epoch_id
 AND json_extract(plan.canonical,'$.new_epoch')=NEW.new_epoch_id AND json_extract(plan.canonical,'$.safety.preparation_id')=p.id)
 OR EXISTS(SELECT 1 FROM data_sqlite_point_consumers WHERE preparation_id=NEW.preparation_id)
BEGIN SELECT RAISE(ABORT,'SQLite change claim is not exact'); END;
CREATE TRIGGER data_sqlite_change_completion_order BEFORE INSERT ON data_sqlite_change_completions
WHEN NOT EXISTS(SELECT 1 FROM data_sqlite_change_events e JOIN data_sqlite_change_attempts a ON a.operation_id=e.operation_id JOIN data_sqlite_change_inputs input ON input.plan_id=a.plan_id JOIN operations o ON o.secret_ref=input.id
 WHERE a.operation_id=NEW.attempt_operation_id AND o.id=NEW.completing_operation_id AND o.state='preflight' AND e.stage=NEW.outcome
 AND e.sequence=(SELECT max(sequence) FROM data_sqlite_change_events WHERE operation_id=a.operation_id)
 AND ((o.id=a.operation_id AND o.kind='sqlite_migrate') OR (o.kind='sqlite_change_resolve' AND o.recovery_of=a.operation_id AND input.original_operation_id=a.operation_id AND input.disposition=CASE NEW.outcome WHEN 'completed' THEN 'continue' ELSE 'abandon' END)))
BEGIN SELECT RAISE(ABORT,'SQLite change completion order'); END;
CREATE TRIGGER data_sqlite_change_consumer_completion_order BEFORE INSERT ON data_sqlite_consumer_completions
WHEN EXISTS(SELECT 1 FROM data_sqlite_change_attempts a WHERE a.preparation_id=NEW.preparation_id)
 AND NOT EXISTS(SELECT 1 FROM data_sqlite_change_attempts a JOIN data_sqlite_change_completions c ON c.attempt_operation_id=a.operation_id WHERE a.preparation_id=NEW.preparation_id AND NEW.operation_id=a.operation_id)
BEGIN SELECT RAISE(ABORT,'SQLite change consumer completion missing'); END;
CREATE TRIGGER data_sqlite_epochs_exact BEFORE INSERT ON data_sqlite_epochs
WHEN NOT EXISTS(SELECT 1 FROM data_sqlite_change_attempts a JOIN data_replica_bindings b ON b.id=a.binding_id JOIN data_sqlite_change_plans p ON p.id=a.plan_id WHERE a.operation_id=NEW.operation_id AND a.new_epoch_id=NEW.epoch_id AND a.binding_id=NEW.binding_id AND a.source_epoch_id=NEW.predecessor AND b.endpoint=NEW.endpoint AND b.bucket=NEW.bucket AND json_extract(p.canonical,'$.new_prefix')=NEW.prefix)
BEGIN SELECT RAISE(ABORT,'SQLite epoch reservation is not exact'); END;
`

const sqliteChangeConsumerSQL = `SELECT 1 FROM data_sqlite_change_attempts a JOIN operations o ON o.id=a.operation_id JOIN data_sqlite_change_inputs i ON i.id=o.secret_ref JOIN data_sqlite_change_plans plan ON plan.id=a.plan_id JOIN data_sqlite_preparations p ON p.id=a.preparation_id
 WHERE a.preparation_id=NEW.preparation_id AND a.operation_id=NEW.operation_id AND o.kind='sqlite_migrate' AND o.state='preflight' AND NEW.kind='reviewed_mutation' AND NEW.successor_id IS NULL AND i.plan_id=a.plan_id AND i.app=o.app AND plan.app=o.app AND plan.requester=o.requester
 AND json_extract(NEW.canonical,'$.preparation_id')=a.preparation_id AND json_extract(NEW.canonical,'$.operation_id')=o.id AND json_extract(NEW.canonical,'$.kind')=NEW.kind AND json_extract(NEW.canonical,'$.app')=o.app AND json_extract(NEW.canonical,'$.requester')=o.requester AND json_extract(NEW.canonical,'$.input_sha256')=o.secret_ref
 AND json_extract(NEW.canonical,'$.prepared_sha256')=json_extract(a.canonical,'$.prepared_sha256') AND json_extract(NEW.canonical,'$.reviewed_plan_sha256')=substr(a.plan_id,8) AND json_extract(NEW.canonical,'$.policy_sha256')=json_extract(plan.canonical,'$.facts.policy_sha256') AND json_extract(NEW.canonical,'$.retention_sha256')=json_extract(plan.canonical,'$.retention_sha256')`
const sqliteChangeCompletionSQL = `SELECT 1 FROM data_sqlite_change_attempts a JOIN data_sqlite_change_completions done ON done.attempt_operation_id=a.operation_id JOIN data_sqlite_preparations p ON p.id=a.preparation_id JOIN data_sqlite_point_consumers c ON c.preparation_id=p.id JOIN operations o ON o.id=done.completing_operation_id JOIN operation_outcomes result ON result.operation_id=o.id
 WHERE a.preparation_id=NEW.preparation_id AND NEW.operation_id=a.operation_id AND p.fence_id=NEW.fence_id AND c.operation_id=a.operation_id AND c.kind='reviewed_mutation' AND o.state='succeeded' AND json_extract(result.canonical,'$.receipt.attempt_operation_id')=a.operation_id AND json_extract(result.canonical,'$.receipt.operation_id')=o.id AND json_extract(result.canonical,'$.receipt.outcome')=done.outcome`

var sqliteChangeTables = []string{"data_sqlite_change_reviews", "data_sqlite_change_plans", "data_sqlite_change_inputs", "data_sqlite_change_attempts", "data_sqlite_epochs", "data_sqlite_change_proofs", "data_sqlite_change_events", "data_sqlite_epoch_access", "data_sqlite_epoch_activations", "data_sqlite_change_completions", "data_sqlite_change_resolutions", "data_sqlite_change_settlements", "data_sqlite_change_completion_authorizations", "data_sqlite_change_constructions", "data_sqlite_change_construction_disposals", "data_sqlite_change_capacity_checks"}

const sqliteChangeExclusionSQL = `
CREATE UNIQUE INDEX data_sqlite_change_unresolved_source ON operations(recovery_of) WHERE kind='sqlite_change_resolve' AND state NOT IN ('failed','recovery_required','succeeded');
CREATE UNIQUE INDEX data_sqlite_change_acceptance ON operations(secret_ref) WHERE kind='sqlite_migrate' AND state<>'failed';
CREATE TRIGGER data_sqlite_change_revision_exclusion BEFORE INSERT ON data_replica_revisions
WHEN EXISTS(SELECT 1 FROM data_sqlite_change_attempts a WHERE a.binding_id=NEW.binding_id AND NOT EXISTS(SELECT 1 FROM data_sqlite_change_completions c WHERE c.attempt_operation_id=a.operation_id))
BEGIN SELECT RAISE(ABORT,'SQLite change excludes replica revision'); END;
CREATE TRIGGER data_sqlite_change_rotation_exclusion BEFORE INSERT ON data_credential_rotations
WHEN EXISTS(SELECT 1 FROM data_sqlite_change_attempts a WHERE a.binding_id=NEW.binding_id AND NOT EXISTS(SELECT 1 FROM data_sqlite_change_completions c WHERE c.attempt_operation_id=a.operation_id))
BEGIN SELECT RAISE(ABORT,'SQLite change excludes credential rotation'); END;
CREATE TRIGGER data_sqlite_change_activation_exclusion BEFORE INSERT ON operations
WHEN NEW.kind='credential_activation' AND EXISTS(SELECT 1 FROM data_credential_records r JOIN data_sqlite_change_attempts a ON a.binding_id=r.binding_id WHERE (r.id=NEW.secret_ref OR json_extract(r.canonical,'$.plan_id')=NEW.secret_ref) AND NOT EXISTS(SELECT 1 FROM data_sqlite_change_completions c WHERE c.attempt_operation_id=a.operation_id))
BEGIN SELECT RAISE(ABORT,'SQLite change excludes credential activation'); END;
CREATE TRIGGER data_sqlite_change_claim_pending BEFORE INSERT ON data_sqlite_change_attempts
WHEN EXISTS(SELECT 1 FROM data_replica_revisions WHERE binding_id=NEW.binding_id AND stage NOT IN ('active','cancelled'))
 OR EXISTS(SELECT 1 FROM data_credential_rotations WHERE binding_id=NEW.binding_id AND stage NOT IN ('active','verified','superseded'))
 OR EXISTS(SELECT 1 FROM operations o JOIN data_credential_records r ON r.id=o.secret_ref OR json_extract(r.canonical,'$.plan_id')=o.secret_ref WHERE o.kind='credential_activation' AND o.state NOT IN ('succeeded','failed','recovery_required') AND r.binding_id=NEW.binding_id)
 OR EXISTS(SELECT 1 FROM data_sqlite_change_attempts a WHERE a.binding_id=NEW.binding_id AND NOT EXISTS(SELECT 1 FROM data_sqlite_change_completions c WHERE c.attempt_operation_id=a.operation_id))
BEGIN SELECT RAISE(ABORT,'pending SQLite replica change'); END;
CREATE TRIGGER data_sqlite_epoch_activation_exact BEFORE INSERT ON data_sqlite_epoch_activations
WHEN NOT EXISTS(SELECT 1 FROM data_sqlite_epochs e JOIN data_sqlite_change_attempts a ON a.operation_id=e.operation_id JOIN data_sqlite_change_completions c ON c.attempt_operation_id=a.operation_id AND c.outcome='completed' JOIN data_sqlite_epoch_access access ON access.id=NEW.access_id JOIN data_replica_commits head ON head.binding_id=e.binding_id AND head.version=NEW.version
 WHERE e.epoch_id=NEW.epoch_id AND e.binding_id=NEW.binding_id AND access.epoch_id=e.epoch_id AND access.binding_id=e.binding_id AND access.plan_id=a.plan_id
 AND json_extract(head.canonical,'$.epoch_id')=e.epoch_id AND json_extract(head.canonical,'$.remote_prefix')=e.prefix
 AND NEW.version=(SELECT max(version) FROM data_replica_commits WHERE binding_id=e.binding_id)
 AND e.predecessor=(SELECT json_extract(previous.canonical,'$.epoch_id') FROM data_replica_commits previous WHERE previous.binding_id=e.binding_id AND previous.version=NEW.version-1))
BEGIN SELECT RAISE(ABORT,'SQLite epoch activation is not exact'); END;
`
