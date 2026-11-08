//go:build linux

package store

import (
	"errors"
	"testing"
)

func TestSQLitePreparationIdentityUpgradePreservesHistory(t *testing.T) {
	fx := newPrepFixture(t)
	_, receipt := fx.prepared(prepID("1"))
	var beforePoint, beforeReceipt []byte
	if err := fx.s.db.QueryRowContext(t.Context(), `SELECT canonical FROM data_sqlite_prepared_points WHERE preparation_id=?`, receipt.PreparationID).Scan(&beforePoint); err != nil {
		t.Fatal(err)
	}
	if err := fx.s.db.QueryRowContext(t.Context(), `SELECT canonical FROM operation_outcomes WHERE operation_id=?`, receipt.Task.OperationID).Scan(&beforeReceipt); err != nil {
		t.Fatal(err)
	}
	removePersistentExecutionSchema(t, fx.s)
	if _, err := fx.s.db.ExecContext(t.Context(), `DROP TABLE data_sqlite_preparation_identities; UPDATE schema_version SET version=39`); err != nil {
		t.Fatal(err)
	}
	if err := fx.s.migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := fx.s.db.QueryRowContext(t.Context(), `SELECT version FROM schema_version`).Scan(&version); err != nil || version != SchemaVersion {
		t.Fatal(version, err)
	}
	var afterPoint, afterReceipt []byte
	if err := fx.s.db.QueryRowContext(t.Context(), `SELECT canonical FROM data_sqlite_prepared_points WHERE preparation_id=?`, receipt.PreparationID).Scan(&afterPoint); err != nil {
		t.Fatal(err)
	}
	if err := fx.s.db.QueryRowContext(t.Context(), `SELECT canonical FROM operation_outcomes WHERE operation_id=?`, receipt.Task.OperationID).Scan(&afterReceipt); err != nil {
		t.Fatal(err)
	}
	if string(beforePoint) != string(afterPoint) || string(beforeReceipt) != string(afterReceipt) {
		t.Fatal("upgrade rewrote original point/receipt")
	}
	if _, err := fx.s.ReadSQLitePreparationIdentity(t.Context(), receipt.PreparationID); !errors.Is(err, ErrNotFound) {
		t.Fatal("upgrade backfilled identity", err)
	}
	if _, err := fx.s.ReadSQLiteTaskOutcome(t.Context(), receipt.Task.OperationID); err != nil {
		t.Fatal("ordinary historical completion broken", err)
	}
}
