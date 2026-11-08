package store

import (
	"context"
	"database/sql"
)

func migrateSQLitePreparationIdentity(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
CREATE TABLE data_sqlite_preparation_identities (
 preparation_id TEXT PRIMARY KEY REFERENCES data_sqlite_prepared_points(preparation_id),
 operation_id TEXT NOT NULL UNIQUE REFERENCES operations(id),
 database_id TEXT NOT NULL REFERENCES data_databases(id),
 release_id TEXT NOT NULL,
 qualification_sha256 TEXT NOT NULL CHECK(length(qualification_sha256)=64),
 sha256 TEXT NOT NULL CHECK(length(sha256)=64),
 canonical BLOB NOT NULL CHECK(length(canonical)<=6144));
CREATE TRIGGER data_sqlite_preparation_identities_no_update BEFORE UPDATE ON data_sqlite_preparation_identities BEGIN SELECT RAISE(ABORT,'immutable preparation identity'); END;
CREATE TRIGGER data_sqlite_preparation_identities_no_delete BEFORE DELETE ON data_sqlite_preparation_identities BEGIN SELECT RAISE(ABORT,'immutable preparation identity'); END;
CREATE TRIGGER data_sqlite_preparation_identities_exact BEFORE INSERT ON data_sqlite_preparation_identities
WHEN NOT EXISTS(SELECT 1 FROM data_sqlite_preparations p
 JOIN operations o ON o.id=p.operation_id
 JOIN data_sqlite_prepared_points point ON point.preparation_id=p.id
 JOIN data_sqlite_root_qualifications q ON q.operation_id=NEW.release_id AND q.database_id=p.database_id
 WHERE p.id=NEW.preparation_id AND p.operation_id=NEW.operation_id AND p.database_id=NEW.database_id
 AND o.state='preflight' AND o.kind='sqlite_prepare' AND q.sha256=NEW.qualification_sha256
 AND json_extract(NEW.canonical,'$.preparation_id')=p.id
 AND json_extract(NEW.canonical,'$.operation_id')=p.operation_id
 AND json_extract(NEW.canonical,'$.database_id')=p.database_id
 AND json_extract(NEW.canonical,'$.release_id')=NEW.release_id
 AND json_extract(NEW.canonical,'$.qualification_sha256')=q.sha256)
BEGIN SELECT RAISE(ABORT,'SQLite preparation identity scope'); END;
UPDATE schema_version SET version=40;`)
	return err
}
