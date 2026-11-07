package policy

import (
	"bytes"
	"testing"
)

const changeBoundsTable = "\n[sqlite_data_changes]\nmax_backup_age_seconds=300\nmax_restore_test_age_seconds=60\nrecovery_window_seconds=86400\n"

func TestSQLiteChangePolicyExplicitTable(t *testing.T) {
	raw := bytes.Join([][]byte{fixture(t), []byte(changeBoundsTable)}, nil)
	if _, err := Parse(raw); err != nil {
		t.Fatal("approved explicit SQLite change table refused", err)
	}
}

func TestSQLiteChangePolicyAbsentAndImmutable(t *testing.T) {
	base, err := Parse(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := base.CanonicalBytes()
	if _, ok := base.SQLiteChangeBounds(); ok {
		t.Fatal("invented bounds")
	}
	if bytes.Contains(before, []byte("sqlite_data_changes")) {
		t.Fatal("absent table changed canonical bytes")
	}
	raw := bytes.Join([][]byte{fixture(t), []byte(changeBoundsTable)}, nil)
	changed, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	bounds, ok := changed.SQLiteChangeBounds()
	if !ok || bounds.RecoveryWindowSeconds != 86400 || changed.Hash() == base.Hash() {
		t.Fatal("unbound bounds")
	}
	bounds.RecoveryWindowSeconds = 1
	again, _ := changed.SQLiteChangeBounds()
	if again.RecoveryWindowSeconds != 86400 {
		t.Fatal("mutable parsed policy")
	}
	next, source, err := changed.EditPermissions([]PermissionAction{{Kind: AllowDomain, Domain: "another.example"}})
	if err != nil {
		t.Fatal(err)
	}
	reparsed, err := Parse(source)
	if err != nil || reparsed.Hash() != next.Hash() {
		t.Fatal("source round trip", err)
	}
	retained, present := next.SQLiteChangeBounds()
	if !present || retained != again {
		t.Fatal("permission edit lost change bounds")
	}
	after, _ := base.CanonicalBytes()
	if !bytes.Equal(before, after) {
		t.Fatal("permission edit mutated original")
	}
}

func TestSQLiteChangePolicyStrictRefusals(t *testing.T) {
	cases := []string{
		"[sqlite_data_changes]\nmax_backup_age_seconds=0\nmax_restore_test_age_seconds=60\nrecovery_window_seconds=86400\n",
		"[sqlite_data_changes]\nmax_backup_age_seconds=300\nmax_restore_test_age_seconds=301\nrecovery_window_seconds=86400\n",
		"[sqlite_data_changes]\nmax_backup_age_seconds=300\nmax_restore_test_age_seconds=60\n",
		"[sqlite_data_changes]\nmax_backup_age_seconds=300\nmax_restore_test_age_seconds=60\nrecovery_window_seconds=86400\napproved=true\n",
		"[SQLite_Data_Changes]\nmax_backup_age_seconds=300\nmax_restore_test_age_seconds=60\nrecovery_window_seconds=86400\n",
		"[sqlite_data_changes]\nMax_Backup_Age_Seconds=300\nmax_restore_test_age_seconds=60\nrecovery_window_seconds=86400\n",
		"[sqlite_data_changes]\nmax_backup_age_seconds=300\nmax_backup_age_seconds=300\nmax_restore_test_age_seconds=60\nrecovery_window_seconds=86400\n",
		"[sqlite_data_changes]\nmax_backup_age_seconds=300\nmax_restore_test_age_seconds=60\nrecovery_window_seconds=86400\n[sqlite_data_changes]\n",
		"sqlite_data_changes=true\n",
	}
	for _, extra := range cases {
		checkSQLiteChangePolicyRefusal(t, extra)
	}
}
func checkSQLiteChangePolicyRefusal(t *testing.T, extra string) {
	t.Helper()
	raw := bytes.Join([][]byte{fixture(t), []byte("\n" + extra)}, nil)
	if _, err := Parse(raw); err == nil {
		t.Fatal("invalid table accepted", extra)
	}
}
