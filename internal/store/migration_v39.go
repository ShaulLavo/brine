package store

import (
	"context"
	"database/sql"
)

func migrateSQLiteRootQualifications(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
CREATE TABLE data_sqlite_root_qualifications (
 operation_id TEXT NOT NULL REFERENCES operations(id),
 database_id TEXT NOT NULL REFERENCES data_allocations(database_id),
 plan_id TEXT NOT NULL REFERENCES plans(id),
 allocation_sha256 TEXT NOT NULL CHECK(length(allocation_sha256)=64),
 sha256 TEXT NOT NULL CHECK(length(sha256)=64),
 canonical BLOB NOT NULL CHECK(length(canonical)<=8192),
 PRIMARY KEY(operation_id,database_id));
CREATE UNIQUE INDEX data_sqlite_root_qualification_allocation ON data_sqlite_root_qualifications(database_id) WHERE json_extract(canonical,'$.origin')='allocation';
CREATE TRIGGER data_sqlite_root_qualifications_no_update BEFORE UPDATE ON data_sqlite_root_qualifications BEGIN SELECT RAISE(ABORT,'immutable SQLite root qualification'); END;
CREATE TRIGGER data_sqlite_root_qualifications_no_delete BEFORE DELETE ON data_sqlite_root_qualifications BEGIN SELECT RAISE(ABORT,'immutable SQLite root qualification'); END;
CREATE TRIGGER data_sqlite_root_qualifications_exact BEFORE INSERT ON data_sqlite_root_qualifications
WHEN NOT EXISTS(SELECT 1 FROM operations o JOIN data_databases d ON d.id=NEW.database_id JOIN data_incarnations i ON i.id=d.incarnation_id
 WHERE o.id=NEW.operation_id AND o.kind='deploy' AND o.state='preparing' AND o.recovery_of='' AND o.plan_id=NEW.plan_id AND o.app=i.app
 AND json_extract(NEW.canonical,'$.operation_id')=o.id AND json_extract(NEW.canonical,'$.plan_id')=o.plan_id
 AND json_extract(NEW.canonical,'$.requester')=o.requester AND json_extract(NEW.canonical,'$.app')=o.app
 AND json_extract(NEW.canonical,'$.database_id')=d.id AND json_extract(NEW.canonical,'$.incarnation_id')=d.incarnation_id
 AND json_extract(NEW.canonical,'$.allocation_sha256')=NEW.allocation_sha256)
BEGIN SELECT RAISE(ABORT,'SQLite root qualification scope'); END;
UPDATE schema_version SET version=39;`)
	return err
}
