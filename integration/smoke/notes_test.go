//go:build linux && smoke

package smoke

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The notes app is the fixture image with a SQLite database that Brine
// initializes from this schema and replicates to the object store.
const notesSchema = "CREATE TABLE notes (\n    id INTEGER PRIMARY KEY,\n    body TEXT NOT NULL\n);\n"

const notesMarker = "notes-v1"

const policyPath = "/etc/ssh/brine/operator-policy.toml"

// installDataPolicy does as root what an operator does once per host: create
// the runner-owned data root and add the backup destination to the policy.
func installDataPolicy(t *testing.T, guest *vm, store objectStore) {
	policy := store.dataPolicy(t, guest.mustRoot(t, "cat "+policyPath))
	guest.mustRootInput(t, "install the data policy", `set -eu
install -d -o brine -g brine -m 0700 `+dataRoot+`
cat > `+policyPath+`.smoke
chown root:root `+policyPath+`.smoke
chmod 0644 `+policyPath+`.smoke
mv -f `+policyPath+`.smoke `+policyPath, policy)
}

// deployNotes runs the one-command persistent deploy: storage preparation,
// credential delivery, reviewed initialization and the release.
func deployNotes(t *testing.T, c client, e env, specs string) {
	writeFile(t, filepath.Join(specs, "db", "notes.sql"), []byte(notesSchema), 0o600)
	spec := filepath.Join(specs, "notes.toml")
	writeFile(t, spec, notesSpec(e.v1), 0o600)
	packet := filepath.Join(specs, "backup-credentials.json")
	writeFile(t, packet, e.store.credentialsPacket(t), 0o600)
	c.json(t, 10*time.Minute, "deploy", spec, "--yes", "--backup-credentials", packet)
	probeNotes(t, c.guest, 0)
}

func writeNotes(t *testing.T, guest *vm) {
	for range notesWrites {
		guest.mustRoot(t, "curl -fsS --max-time 10 -X POST --resolve "+notesDomain+":443:127.0.0.1 https://"+notesDomain+"/")
	}
	probeNotes(t, guest, notesWrites)
}

// restoreNotes runs Brine's isolated restore test until the replica has
// uploaded every write. The declared row_count invariant fails until then.
// Every attempt shares the phase's budget.
func restoreNotes(t *testing.T, c client) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	var receipt map[string]any
	attempts := 0
	err := within(ctx, 10*time.Second, func(ctx context.Context) error {
		attempts++
		data, failure := c.try(ctx, "restore", "test", "notes", "--database", "main")
		if failure != nil {
			return errors.New(failure.report)
		}
		receipt = data
		return nil
	})
	if err != nil {
		t.Fatalf("restore test never passed:\n%v\n%s", err, c.diagnose(t, err.Error()))
	}
	t.Logf("restore test passed on attempt %d: %v", attempts, receipt)
	checkRestoreReceipt(t, receipt)
}

func checkRestoreReceipt(t *testing.T, receipt map[string]any) {
	t.Helper()
	for path, want := range map[string]string{"integrity_check": "passed", "invariant_check": "passed", "schema.marker": notesMarker} {
		if got := field(t, receipt, strings.Split(path, ".")...); got != want {
			t.Errorf("restore receipt %s = %q, want %q", path, got, want)
		}
	}
}

// notesSurvived checks that the fixture's releases left the notes app, its
// rows and its replica running.
func notesSurvived(t *testing.T, guest *vm) {
	probeNotes(t, guest, notesWrites)
	if units := activeReplicas(t, guest); len(units) != 1 || !strings.HasPrefix(units[0], "brine-litestream-") {
		t.Fatalf("want one active replica unit, got %q", units)
	}
}

// quiesceNotes stops the notes app and its replica through a fenced
// preparation, so no replica upload can race the deletion that follows.
// It returns the preparation, the restore point later tests name.
func quiesceNotes(t *testing.T, c client) string {
	receipt := c.json(t, 10*time.Minute, "restore", "prepare", "notes", "--database", "main")
	if units := activeReplicas(t, c.guest); len(units) != 0 {
		t.Fatalf("replica units still active after preparation: %q", units)
	}
	return field(t, receipt, "preparation_id")
}

// restoreDetectsLoss is the restore test's positive control. The restore
// test of the prepared point passes, then every backup object goes, and the
// same test must then report that it found no restore point.
func restoreDetectsLoss(t *testing.T, c client, store objectStore, point string) {
	test := []string{"restore", "test", "notes", "--database", "main", "--point", point}
	checkRestoreReceipt(t, c.json(t, 3*time.Minute, test...))
	removed := store.destroyBackups(t)
	if removed == 0 {
		t.Fatal("the destination held no backup objects to remove")
	}
	if left := store.backups(t); len(left) != 0 {
		t.Fatalf("%d backup objects remain after deletion: %q", len(left), left)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	_, failure := c.try(ctx, test...)
	if failure == nil {
		t.Fatal("restore test passed with every backup object deleted")
	}
	if failure.code != "restore_test_failed" || failure.details["check"] != "restore_point" {
		t.Fatalf("want a restore_point failure, got %q %v:\n%s\n%s", failure.code, failure.details, failure.report, c.operationReport(failure.report))
	}
	t.Logf("with %d backup objects deleted, the restore test reported %v", removed, failure.details)
}

func activeReplicas(t *testing.T, guest *vm) []string {
	t.Helper()
	return strings.Fields(guest.mustRoot(t, "systemctl --machine=brine@.host --user list-units --state=active --no-legend --plain 'brine-litestream-*' | cut -d' ' -f1"))
}

type notesReply struct {
	Version string `json:"version"`
	Notes   *int64 `json:"notes"`
}

func probeNotes(t *testing.T, guest *vm, want int64) {
	t.Helper()
	out := guest.mustRoot(t, "curl -fsS --max-time 10 --resolve "+notesDomain+":443:127.0.0.1 https://"+notesDomain+"/")
	var got notesReply
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Notes == nil || *got.Notes != want {
		t.Fatalf("notes app answered %q, want %d notes", out, want)
	}
}

func notesSpec(image string) []byte {
	return fmt.Appendf(nil, `schema_version = 1
name = "notes"
image = %q
container_port = 8080
domains = [%q]

[health]
path = "/healthz"
expected_status = 200
startup_deadline_seconds = 120
timeout_seconds = 3

[resources]
memory_mb = 128
pids_limit = 64

[runtime]
uid = 65532
gid = 65532

[environment]
FIXTURE_MESSAGE = "notes"

[[databases]]
name = "main"
persistent_root = %q
mount_path = "/data"
filename = "notes.db"
backup_destination = "primary"
sync_interval = "10s"
schema = "db/notes.sql"
marker = %q

[[restore_invariants]]
kind = "row_count"
database = "main"
table = "notes"
count = %s
`, image, notesDomain, dataRoot, notesMarker, strconv.Itoa(notesWrites))
}
